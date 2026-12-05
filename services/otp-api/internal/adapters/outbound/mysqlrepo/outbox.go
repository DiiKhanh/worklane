package mysqlrepo

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	contracts "github.com/duykhanh/worklane/pkg/contracts/otp"
	"github.com/duykhanh/worklane/services/otp-api/internal/app"
)

type outboxRow struct {
	RequestID string
	Topic     string
	Payload   []byte
}

func (outboxRow) TableName() string { return "otp_send_outbox" }

func (q *SendQueue) PublishNext(ctx context.Context, pub app.Publisher, retryDelay time.Duration) (bool, error) {
	var publishErr error
	var processed bool
	err := q.db.WithContext(ctx).Transaction(func(db *gorm.DB) error {
		var row outboxRow
		err := db.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("ready_at <= UTC_TIMESTAMP(6)").Order("ready_at, request_id").Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("mysql: read OTP outbox: %w", err)
		}
		processed = true
		publishErr = q.publish(ctx, pub, row)
		if publishErr != nil {
			return db.Exec(`
				UPDATE otp_send_outbox SET ready_at = TIMESTAMPADD(MICROSECOND, ?, UTC_TIMESTAMP(6))
				WHERE request_id = ?`, retryDelay.Microseconds(), row.RequestID).Error
		}
		// If deletion or commit fails after a broker ack, the same request ID is retried.
		return db.Exec("DELETE FROM otp_send_outbox WHERE request_id = ?", row.RequestID).Error
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, fmt.Errorf("mysql: complete OTP outbox attempt: %w", err)
	}
	return processed, publishErr
}

func (q *SendQueue) publish(ctx context.Context, pub app.Publisher, row outboxRow) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := q.cipher.Open(nil, nil, row.Payload, []byte(row.RequestID))
	if err != nil {
		return fmt.Errorf("decrypt OTP event %s: %w", row.RequestID, err)
	}
	var event contracts.RequestedEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return fmt.Errorf("decode OTP event %s: %w", row.RequestID, err)
	}
	if err := pub.Publish(ctx, row.Topic, event); err != nil {
		return fmt.Errorf("publish OTP event %s: %w", row.RequestID, err)
	}
	return nil
}

func (q *SendQueue) PruneReplays(ctx context.Context) error {
	if err := q.db.WithContext(ctx).Exec(
		"DELETE FROM otp_send_replays WHERE expires_at <= UTC_TIMESTAMP(6) ORDER BY expires_at LIMIT 1000",
	).Error; err != nil {
		return fmt.Errorf("mysql: prune OTP replays: %w", err)
	}
	return nil
}
