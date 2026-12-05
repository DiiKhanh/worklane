package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"

	contracts "github.com/duykhanh/worklane/pkg/contracts/otp"
	"github.com/duykhanh/worklane/services/otp-api/internal/domain"
)

// SendInput is the request to issue an OTP. Repeating an optional IdempotencyKey
// after a successful send returns the original request ID within the replay TTL.
type SendInput struct {
	TenantID       string
	Recipient      string
	Channel        string // "email" | "sms"; empty defaults to email
	Locale         string // "" defaults to "en"
	IdempotencyKey string
}

// SendResult carries the accepted request ID and, for a new send, its code.
// The HTTP response exposes only the request ID.
type SendResult struct {
	RequestID string
	Code      string
}

func codeKey(tenantID, recipient string) string {
	return fmt.Sprintf("otp:code:%s:%s", tenantID, recipient)
}

// Send accepts an OTP for delivery after its audit row and event are committed.
func (s *Service) Send(ctx context.Context, in SendInput) (SendResult, error) {
	channel := domain.Channel(in.Channel)
	if channel == "" {
		channel = domain.ChannelEmail
	}
	if err := domain.ValidateRecipient(channel, in.Recipient); err != nil {
		return SendResult{}, err
	}

	if in.IdempotencyKey == "" {
		return s.issueCode(ctx, in, channel, "", s.d.Sends)
	}

	key := fmt.Sprintf("otp:idem:%s:%s", in.TenantID, in.IdempotencyKey)
	id, err := s.d.Sends.Replay(ctx, key)
	if err != nil || id != "" {
		return SendResult{RequestID: id}, err
	}

	var result SendResult
	err = s.d.Sends.WithKey(ctx, key, func(store SendStore) error {
		id, err := store.Replay(ctx, key)
		if err != nil {
			return err
		}
		if id == "" {
			id, err = s.d.LegacyReplay.Lookup(ctx, key)
			if err != nil {
				return err
			}
		}
		if id != "" {
			result = SendResult{RequestID: id}
			return nil
		}
		result, err = s.issueCode(ctx, in, channel, key, store)
		return err
	})
	if err != nil {
		return SendResult{}, err
	}
	return result, nil
}

func (s *Service) issueCode(ctx context.Context, in SendInput, channel domain.Channel, key string, store SendStore) (SendResult, error) {
	if err := s.rl.CheckAndCount(ctx, in.TenantID, in.Recipient); err != nil {
		return SendResult{}, err
	}

	requestID := newID()
	code, err := domain.GenerateCode(s.cfg.CodeLength)
	if err != nil {
		return SendResult{}, err
	}
	rec := CodeRecord{Hash: domain.HashCode(code, requestID), Salt: requestID}
	now := s.d.Clock.Now()
	if err := s.d.Store.Save(ctx, codeKey(in.TenantID, in.Recipient), rec, s.cfg.TTL); err != nil {
		return SendResult{}, err
	}

	locale := in.Locale
	if locale == "" {
		locale = "en"
	}
	send := QueuedSend{
		Request: Request{
			ID: requestID, TenantID: in.TenantID, Recipient: in.Recipient,
			Channel: string(channel), State: contracts.StateRequested, CreatedAt: now,
		},
		Event: contracts.RequestedEvent{
			RequestID: requestID, TenantID: in.TenantID, Recipient: in.Recipient,
			Channel: string(channel), Locale: locale, Code: code,
		},
		Topic: s.cfg.RequestedTopic, ReplayKey: key, ReplayUntil: now.Add(s.cfg.TTL),
	}
	if err := store.Enqueue(ctx, send); err != nil {
		return SendResult{}, err
	}
	return SendResult{RequestID: requestID, Code: code}, nil
}

// newID returns a random 128-bit hex id used as both request id and hash salt.
func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
