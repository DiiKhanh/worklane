// Package mysqlrepo is otp-dispatcher's persistence adapter. It implements the
// dispatcher's app.Repo over the shared MySQL schema.
// It is a separate implementation from otp-api's repo: services do not share internal
// code, they only share the database schema and Kafka contracts.
package mysqlrepo

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	contracts "github.com/duykhanh/worklane/pkg/contracts/otp"

	"github.com/duykhanh/worklane/services/otp-dispatcher/internal/app"
)

type Repo struct{ db *gorm.DB }

func New(db *gorm.DB) *Repo { return &Repo{db: db} }

type deliveryLogRow struct {
	ID        int64
	RequestID string
	TenantID  string
	Provider  string
	Status    string
	LatencyMs int64
	Error     string
	CreatedAt time.Time
}

func (deliveryLogRow) TableName() string { return "delivery_logs" }

type receiptRow struct {
	RequestID     string
	DeliveryLogID *int64
	Notified      bool
}

func (receiptRow) TableName() string { return "otp_dispatch_receipts" }

func (r *Repo) RecordDelivery(ctx context.Context, id string, deliver func() app.DeliveryLog) (app.DeliveryLog, error) {
	var outcome app.DeliveryLog
	err := r.db.WithContext(ctx).Transaction(func(db *gorm.DB) error {
		// The upsert holds an exclusive row lock through commit, including for a
		// new receipt. Concurrent copies cannot both call the provider.
		if err := db.Exec(`
			INSERT INTO otp_dispatch_receipts (request_id) VALUES (?)
			ON DUPLICATE KEY UPDATE request_id = request_id`, id).Error; err != nil {
			return err
		}
		var receipt receiptRow
		if err := db.Where("request_id = ?", id).Take(&receipt).Error; err != nil {
			return err
		}
		if receipt.DeliveryLogID != nil {
			var row deliveryLogRow
			if err := db.Take(&row, *receipt.DeliveryLogID).Error; err != nil {
				return err
			}
			outcome = app.DeliveryLog{
				RequestID: row.RequestID, TenantID: row.TenantID, Provider: row.Provider,
				Status: row.Status, LatencyMillis: row.LatencyMs, Error: row.Error,
			}
			return nil
		}

		outcome = deliver()
		row := deliveryLogRow{
			RequestID: id, TenantID: outcome.TenantID, Provider: outcome.Provider,
			Status: outcome.Status, LatencyMs: outcome.LatencyMillis, Error: outcome.Error,
		}
		if err := db.Create(&row).Error; err != nil {
			return err
		}
		if err := db.Table("otp_requests").Where("id = ? AND state = ?", id, contracts.StateRequested).
			Update("state", outcome.Status).Error; err != nil {
			return err
		}
		return db.Model(&receiptRow{}).Where("request_id = ?", id).Update("delivery_log_id", row.ID).Error
	})
	if err != nil {
		return app.DeliveryLog{}, fmt.Errorf("mysql: record OTP delivery: %w", err)
	}
	return outcome, nil
}

func (r *Repo) NotifyDelivery(ctx context.Context, id string, notify func() error) error {
	return r.db.WithContext(ctx).Transaction(func(db *gorm.DB) error {
		var receipt receiptRow
		if err := db.Clauses(clause.Locking{Strength: "UPDATE"}).Where("request_id = ?", id).Take(&receipt).Error; err != nil {
			return fmt.Errorf("mysql: lock OTP delivery receipt: %w", err)
		}
		if receipt.Notified {
			return nil
		}
		if err := notify(); err != nil {
			return err
		}
		if err := db.Model(&receiptRow{}).Where("request_id = ?", id).Update("notified", true).Error; err != nil {
			return fmt.Errorf("mysql: mark OTP delivery notified: %w", err)
		}
		return nil
	})
}
