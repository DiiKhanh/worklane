package mysqlrepo

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/duykhanh/worklane/services/otp-api/internal/app"
	"github.com/duykhanh/worklane/services/otp-api/internal/domain"
)

type SendQueue struct {
	db     *gorm.DB
	cipher cipher.AEAD
}

func NewSendQueue(db *gorm.DB, encodedKey string) (*SendQueue, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encodedKey))
	if err != nil || len(key) != 32 {
		return nil, errors.New("OTP_OUTBOX_KEY must be a base64-encoded 32-byte key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &SendQueue{db: db, cipher: aead}, nil
}

func sendKeyHash(key string) string {
	digest := sha256.Sum256([]byte(key))
	return hex.EncodeToString(digest[:])
}

// WithKey holds a session lock across replay lookup, Redis work, and commit.
// The server releases it if this process loses its connection.
func (q *SendQueue) WithKey(ctx context.Context, key string, work func(app.SendStore) error) error {
	name := sendKeyHash(key)
	return q.db.WithContext(ctx).Connection(func(db *gorm.DB) error {
		conn := db.Statement.ConnPool.(*sql.Conn)
		var acquired bool
		if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", name).Scan(&acquired); err != nil {
			// An interrupted query may have acquired the lock. Discard the session.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			return fmt.Errorf("mysql: acquire OTP send lock: %w", err)
		}
		if !acquired {
			return domain.ErrSendInProgress
		}
		defer func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			var released bool
			if err := conn.QueryRowContext(cleanup, "SELECT RELEASE_LOCK(?)", name).Scan(&released); err != nil || !released {
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			}
		}()
		return work(&SendQueue{db: db, cipher: q.cipher})
	})
}

func (q *SendQueue) Replay(ctx context.Context, key string) (string, error) {
	var id string
	err := q.db.WithContext(ctx).Raw(
		"SELECT request_id FROM otp_send_replays WHERE key_hash = ? AND expires_at > UTC_TIMESTAMP(6)", sendKeyHash(key),
	).Row().Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("mysql: read OTP replay: %w", err)
	}
	return id, nil
}

func (q *SendQueue) Enqueue(ctx context.Context, send app.QueuedSend) error {
	raw, err := json.Marshal(send.Event)
	if err != nil {
		return fmt.Errorf("encode OTP event: %w", err)
	}
	payload := q.cipher.Seal(nil, nil, raw, []byte(send.Request.ID))
	return q.db.WithContext(ctx).Transaction(func(db *gorm.DB) error {
		if err := New(db).InsertRequest(ctx, send.Request); err != nil {
			return err
		}
		if err := db.Exec(
			"INSERT INTO otp_send_outbox (request_id, topic, payload, ready_at) VALUES (?, ?, ?, UTC_TIMESTAMP(6))",
			send.Request.ID, send.Topic, payload,
		).Error; err != nil {
			return fmt.Errorf("mysql: enqueue OTP event: %w", err)
		}
		if send.ReplayKey == "" {
			return nil
		}
		if err := db.Exec(`
			INSERT INTO otp_send_replays (key_hash, request_id, expires_at) VALUES (?, ?, ?)
			ON DUPLICATE KEY UPDATE request_id = ?, expires_at = ?`,
			sendKeyHash(send.ReplayKey), send.Request.ID, send.ReplayUntil.UTC(), send.Request.ID, send.ReplayUntil.UTC(),
		).Error; err != nil {
			return fmt.Errorf("mysql: store OTP replay: %w", err)
		}
		return nil
	})
}
