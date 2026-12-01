package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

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

// SendResult carries the new request id and the plaintext code. Code is returned only
// so the caller can hand it to the dispatcher via the Kafka event; it is never logged.
type SendResult struct {
	RequestID string
	Code      string
}

func codeKey(tenantID, recipient string) string {
	return fmt.Sprintf("otp:code:%s:%s", tenantID, recipient)
}

const (
	minSendClaimTTL          = 5 * time.Minute // Give the synchronous Kafka producer time to retry.
	idempotencyUpdateTimeout = 3 * time.Second
)

// Send issues an OTP: claim the idempotency key, rate limit, generate code, store hash+TTL,
// insert the audit row, and publish otp.requested for the dispatcher to deliver.
func (s *Service) Send(ctx context.Context, in SendInput) (SendResult, error) {
	channel := domain.Channel(in.Channel)
	if channel == "" {
		channel = domain.ChannelEmail
	}
	if err := domain.ValidateRecipient(channel, in.Recipient); err != nil {
		return SendResult{}, err
	}

	requestID := newID()
	if in.IdempotencyKey == "" {
		return s.issueCode(ctx, in, channel, requestID)
	}

	key := fmt.Sprintf("otp:idem:%s:%s", in.TenantID, in.IdempotencyKey)
	publishedID, err := s.d.Idempotency.Claim(ctx, key, requestID, max(s.cfg.TTL, minSendClaimTTL))
	if err != nil {
		return SendResult{}, err
	}
	if publishedID != "" {
		return SendResult{RequestID: publishedID}, nil
	}

	res, err := s.issueCode(ctx, in, channel, requestID)
	// Kafka may finish after the caller disconnects. Still record the outcome for retries.
	updateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), idempotencyUpdateTimeout)
	defer cancel()
	if err != nil {
		return SendResult{}, errors.Join(err, s.d.Idempotency.Release(updateCtx, key, requestID))
	}
	if err := s.d.Idempotency.Complete(updateCtx, key, requestID, s.cfg.TTL); err != nil {
		return SendResult{}, err
	}
	return res, nil
}

func (s *Service) issueCode(ctx context.Context, in SendInput, channel domain.Channel, requestID string) (SendResult, error) {
	if err := s.rl.CheckAndCount(ctx, in.TenantID, in.Recipient); err != nil {
		return SendResult{}, err
	}

	code, err := domain.GenerateCode(s.cfg.CodeLength)
	if err != nil {
		return SendResult{}, err
	}
	salt := requestID // reuse the request id as the per-request salt (unique per request)
	rec := CodeRecord{Hash: domain.HashCode(code, salt), Salt: salt}
	if err := s.d.Store.Save(ctx, codeKey(in.TenantID, in.Recipient), rec, s.cfg.TTL); err != nil {
		return SendResult{}, err
	}

	if err := s.d.Repo.InsertRequest(ctx, Request{
		ID: requestID, TenantID: in.TenantID, Recipient: in.Recipient,
		Channel: string(channel), State: contracts.StateRequested, CreatedAt: s.d.Clock.Now(),
	}); err != nil {
		return SendResult{}, err
	}

	locale := in.Locale
	if locale == "" {
		locale = "en"
	}
	evt := contracts.RequestedEvent{
		RequestID: requestID, TenantID: in.TenantID, Recipient: in.Recipient,
		Channel: string(channel), Locale: locale, Code: code,
	}
	if err := s.d.Pub.Publish(ctx, s.cfg.RequestedTopic, evt); err != nil {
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
