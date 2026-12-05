// Package app is otp-api's application layer: the Send/Verify use cases and the
// outbound ports they depend on. It imports the pure domain and the shared contract,
// never an adapter, driver, or pkg/platform (enforced by the arch test).
package app

import (
	"context"
	"errors"
	"time"

	contracts "github.com/duykhanh/worklane/pkg/contracts/otp"
)

var ErrInvalidAPIKey = errors.New("invalid api key")

// Introspector resolves an opaque API key to a tenant via auth-svc.
type Introspector interface {
	Introspect(ctx context.Context, apiKey string) (tenantID string, err error)
}

// CodeRecord is what the CodeStore keeps in Redis for an active OTP: the salted hash,
// the salt (which equals the request id), and the running verify-attempt count.
type CodeRecord struct {
	Hash     string
	Salt     string
	Attempts int
}

// DeliveryLog is one provider send attempt (written by otp-dispatcher, read by the
// dashboard). Defined here because the read endpoints live in otp-api.
type DeliveryLog struct {
	RequestID     string
	Provider      string
	Status        string
	LatencyMillis int64
	Error         string
	CreatedAt     time.Time
}

// Request is the app-layer view of an otp_requests row, decoupled from the domain
// entity so the persistence shape can evolve independently of business rules.
type Request struct {
	ID        string
	TenantID  string
	Recipient string
	Channel   string
	State     string
	CreatedAt time.Time
}

// Clock abstracts the current time so use cases are deterministic under test.
type Clock interface{ Now() time.Time }

// CodeStore is the hot OTP state (Redis): hash + salt + attempts, TTL-bound.
type CodeStore interface {
	// Save writes a record with a fresh lifetime of ttl. Only issuing a code may do this.
	Save(ctx context.Context, key string, rec CodeRecord, ttl time.Duration) error
	Get(ctx context.Context, key string) (CodeRecord, error)
	// ReserveAttempt atomically counts one attempt and returns the record to compare.
	// It preserves expiry and returns domain.ErrNotFound for a missing record or
	// domain.ErrTooManyAttempts if all slots are taken.
	ReserveAttempt(ctx context.Context, key string, maxAttempts int) (CodeRecord, error)
	// Consume deletes the record only if it still belongs to requestID.
	// A missing or superseded record returns domain.ErrNotFound.
	Consume(ctx context.Context, key, requestID string) error
}

// Counter backs rate limiting and cooldown markers (Redis).
type Counter interface {
	Incr(ctx context.Context, key string, ttl time.Duration) (int64, error)
	Exists(ctx context.Context, key string) (bool, error)
	Set(ctx context.Context, key string, ttl time.Duration) error
}

// LegacyReplay reads idempotency markers written by versions that published inline.
type LegacyReplay interface {
	Lookup(ctx context.Context, key string) (string, error)
}

// QueuedSend is the audit record, event, and optional replay entry committed together.
type QueuedSend struct {
	Request     Request
	Event       contracts.RequestedEvent
	Topic       string
	ReplayKey   string
	ReplayUntil time.Time
}

type SendStore interface {
	Replay(ctx context.Context, key string) (string, error)
	Enqueue(ctx context.Context, send QueuedSend) error
}

type SendQueue interface {
	SendStore
	// WithKey runs work exclusively for key and returns ErrSendInProgress when busy.
	// The scoped store may only be used during work.
	WithKey(ctx context.Context, key string, work func(SendStore) error) error
}

// Repo is the durable audit store (MySQL). Reads are tenant-scoped for the dashboard.
type Repo interface {
	UpdateState(ctx context.Context, id, to string) error
	ListRequests(ctx context.Context, tenantID string, limit int) ([]Request, error)
	ListDeliveryLogs(ctx context.Context, tenantID string, limit int) ([]DeliveryLog, error)
	Stats(ctx context.Context, tenantID string, now time.Time) (Stats, error)
}

// Publisher publishes domain events to Kafka. The topic is passed in (config-driven),
// never hard-coded at the call site.
type Publisher interface {
	Publish(ctx context.Context, topic string, event any) error
}
