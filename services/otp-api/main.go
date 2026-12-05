// Command otp-api is the synchronous HTTP service: it validates requests, enforces
// API-key auth and rate limits, issues and verifies OTP codes, and relays queued otp.requested events.
//
// This file is the COMPOSITION ROOT - the one place allowed to know every concrete type.
// It reads config, builds the infrastructure adapters, injects them into the use cases,
// and starts the HTTP server. Nothing else in the service wires dependencies.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/duykhanh/worklane/pkg/platform/config"
	"github.com/duykhanh/worklane/pkg/platform/kafka"
	"github.com/duykhanh/worklane/pkg/platform/mysql"
	redisplatform "github.com/duykhanh/worklane/pkg/platform/redis"
	"github.com/duykhanh/worklane/pkg/security"
	otphttp "github.com/duykhanh/worklane/services/otp-api/internal/adapters/inbound/http"
	"github.com/duykhanh/worklane/services/otp-api/internal/adapters/outbound/identity"
	"github.com/duykhanh/worklane/services/otp-api/internal/adapters/outbound/mysqlrepo"
	"github.com/duykhanh/worklane/services/otp-api/internal/adapters/outbound/mysqltemplates"
	"github.com/duykhanh/worklane/services/otp-api/internal/adapters/outbound/redisstore"
	"github.com/duykhanh/worklane/services/otp-api/internal/app"
)

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// idGen implements app.IDGen with a random 128-bit hex id (fits templates.id CHAR(36)).
type idGen struct{}

func (idGen) New() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func main() {
	dsn := config.Env("MYSQL_DSN", "root:secret@tcp(localhost:3306)/otp?parseTime=true&multiStatements=true")
	redisURL := config.Env("REDIS_URL", "redis://localhost:6379/0")
	brokers := config.EnvList("KAFKA_BROKERS", []string{"localhost:9092"})
	requestedTopic := config.Env("KAFKA_TOPIC_REQUESTED", "otp.requested")
	httpAddr := config.Env("HTTP_ADDR", ":8888")
	migrationsDir := config.Env("MIGRATIONS_DIR", "db/otp/migrations")
	authSvcURL := config.Env("AUTH_SVC_URL", "http://localhost:8889")
	internalToken := config.EnvOrFile("INTERNAL_API_TOKEN", "")
	introspectTTL := config.EnvDuration("INTROSPECT_CACHE_TTL", time.Minute)

	// Schema first, so the service comes up against an up-to-date database.
	if err := mysql.Migrate(dsn, migrationsDir); err != nil {
		log.Fatalf("otp-api: migrate: %v", err)
	}
	db, err := mysql.Open(dsn)
	if err != nil {
		log.Fatalf("otp-api: mysql: %v", err)
	}
	rc, err := redisplatform.Open(redisURL)
	if err != nil {
		log.Fatalf("otp-api: redis: %v", err)
	}
	pollInterval := config.EnvDuration("OTP_OUTBOX_POLL_INTERVAL", 250*time.Millisecond)
	retryDelay := config.EnvDuration("OTP_OUTBOX_RETRY_DELAY", 5*time.Second)
	if pollInterval <= 0 || retryDelay <= 0 {
		log.Fatal("otp-api: outbox poll interval and retry delay must be positive")
	}
	prod, err := kafka.NewRelayProducer(brokers, 2*time.Second)
	if err != nil {
		log.Fatalf("otp-api: kafka: %v", err)
	}

	pub := config.EnvOrFile("AUTH_JWT_PUBLIC_KEY", "")
	if pub == "" {
		log.Fatal("otp-api: AUTH_JWT_PUBLIC_KEY is required")
	}
	verifier, err := security.NewVerifier(pub)
	if err != nil {
		log.Fatalf("otp-api: verifier: %v", err)
	}

	if internalToken == "" {
		log.Fatal("otp-api: INTERNAL_API_TOKEN is required")
	}
	// Machine API keys are resolved by asking auth-svc (introspection), cached in Redis so
	// the hot path is amortized O(1). Human JWTs never touch this - they verify locally.
	introspector := identity.NewCached(identity.NewClient(authSvcURL, internalToken), rc, introspectTTL)

	repo := mysqlrepo.New(db)
	queue, err := mysqlrepo.NewSendQueue(db, config.EnvOrFile("OTP_OUTBOX_KEY", ""))
	if err != nil {
		log.Fatalf("otp-api: %v", err)
	}
	store := redisstore.New(rc)

	svc := app.New(app.Deps{
		Store: store, Counter: store, LegacyReplay: store, Sends: queue, Repo: repo, Clock: realClock{},
	}, app.Config{
		CodeLength:        config.EnvInt("OTP_CODE_LENGTH", 6),
		TTL:               config.EnvDuration("OTP_TTL", 5*time.Minute),
		MaxVerifyAttempts: config.EnvInt("OTP_MAX_ATTEMPTS", 3),
		RequestedTopic:    requestedTopic,
		Limits: app.LimitConfig{
			PerRecipientMax:    config.EnvInt("OTP_LIMIT_RECIPIENT", 5),
			PerRecipientWindow: config.EnvDuration("OTP_WINDOW_RECIPIENT", time.Hour),
			PerTenantMax:       config.EnvInt("OTP_LIMIT_TENANT", 100),
			PerTenantWindow:    config.EnvDuration("OTP_WINDOW_TENANT", time.Hour),
			ResendCooldown:     config.EnvDuration("OTP_RESEND_COOLDOWN", time.Minute),
		},
	})

	// Template Studio: CRUD + preview over the versioned templates tables. Publish
	// invalidates the dispatcher's Redis cache-aside key so a change goes live next send.
	tsvc := app.NewTemplateService(mysqltemplates.New(db), redisstore.NewTemplateCache(rc), realClock{}, idGen{})

	srv := &http.Server{
		Addr:              httpAddr,
		Handler:           otphttp.NewRouter(svc, repo, tsvc, verifier, introspector),
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	relay := app.Relay{Outbox: queue, Publisher: prod, PollInterval: pollInterval, RetryDelay: retryDelay}
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		defer func() { _ = prod.Close() }()
		relay.Run(ctx, func(err error) { log.Printf("otp-api: outbox: %v", err) })
	}()

	// Start the server, then block until an interrupt for a graceful shutdown.
	go func() {
		log.Printf("otp-api: listening on %s", httpAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("otp-api: serve: %v", err)
		}
	}()

	<-ctx.Done()
	stop()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("otp-api: shutdown: %v", err)
	}
	select {
	case <-relayDone:
	case <-shutdownCtx.Done():
		log.Print("otp-api: timed out waiting for outbox relay")
	}
	log.Println("otp-api: stopped")
}
