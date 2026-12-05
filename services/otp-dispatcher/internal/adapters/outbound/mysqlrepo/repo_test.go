//go:build integration

package mysqlrepo_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	tcmysql "github.com/testcontainers/testcontainers-go/modules/mysql"
	"gorm.io/gorm"

	"github.com/duykhanh/worklane/pkg/platform/mysql"
	"github.com/duykhanh/worklane/services/otp-dispatcher/internal/adapters/outbound/mysqlrepo"
	"github.com/duykhanh/worklane/services/otp-dispatcher/internal/app"
)

var _ app.Repo = (*mysqlrepo.Repo)(nil)

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, _ := os.Getwd()
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

func newRepo(t *testing.T) (*mysqlrepo.Repo, *gorm.DB) {
	t.Helper()
	ctx := context.Background()
	ctr, err := tcmysql.Run(ctx, "mysql:8.0",
		tcmysql.WithDatabase("otp"), tcmysql.WithUsername("root"), tcmysql.WithPassword("secret"))
	if err != nil {
		t.Fatalf("start mysql: %v", err)
	}
	t.Cleanup(func() { _ = ctr.Terminate(ctx) })
	dsn, err := ctr.ConnectionString(ctx, "parseTime=true", "multiStatements=true")
	if err != nil {
		t.Fatalf("dsn: %v", err)
	}
	if err := mysql.Migrate(dsn, filepath.Join(repoRoot(t), "db", "otp", "migrations")); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	db, err := mysql.Open(dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return mysqlrepo.New(db), db
}

func TestRepo_DispatchReceiptSurvivesConcurrentDuplicatesAndNotifyFailure(t *testing.T) {
	repo, db := newRepo(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.Exec(
		"INSERT INTO otp_requests (id, tenant_id, recipient_masked, channel, state) VALUES ('r1','t1','d***@x.co','email','verified')",
	).Error; err != nil {
		t.Fatalf("seed request: %v", err)
	}

	var sends atomic.Int32
	deliver := func() app.DeliveryLog {
		sends.Add(1)
		return app.DeliveryLog{RequestID: "r1", TenantID: "t1", Provider: "smtp", Status: "sent"}
	}
	completed := make(chan error, 2)
	for range 2 {
		go func() {
			got, err := repo.RecordDelivery(ctx, "r1", deliver)
			if err == nil && (got.RequestID != "r1" || got.Status != "sent" || got.Provider != "smtp") {
				err = errors.New("incorrect stored delivery outcome")
			}
			completed <- err
		}()
	}
	for range 2 {
		if err := <-completed; err != nil {
			t.Fatal(err)
		}
	}
	if got := sends.Load(); got != 1 {
		t.Fatalf("provider invoked %d times", got)
	}
	unavailable := errors.New("broker unavailable")
	if err := repo.NotifyDelivery(ctx, "r1", func() error { return unavailable }); !errors.Is(err, unavailable) {
		t.Fatalf("notification failure: %v", err)
	}
	restarted := mysqlrepo.New(db)
	if err := restarted.NotifyDelivery(ctx, "r1", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := restarted.NotifyDelivery(ctx, "r1", func() error { return errors.New("duplicate notification") }); err != nil {
		t.Fatal(err)
	}

	var state string
	if err := db.Raw("SELECT state FROM otp_requests WHERE id='r1'").Row().Scan(&state); err != nil || state != "verified" {
		t.Fatalf("state after delivery: %q, error = %v", state, err)
	}
	var count int64
	if err := db.Raw("SELECT COUNT(*) FROM delivery_logs WHERE request_id='r1' AND status='sent'").Row().Scan(&count); err != nil || count != 1 {
		t.Fatalf("delivery logs = %d, error = %v", count, err)
	}
}
