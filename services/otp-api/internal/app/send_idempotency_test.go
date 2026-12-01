package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/duykhanh/worklane/services/otp-api/internal/domain"
)

type fakeSendClaim struct {
	id        string
	completed bool
}

type fakeIdempotency struct {
	mu     sync.Mutex
	claims map[string]fakeSendClaim
}

func newFakeIdempotency() *fakeIdempotency {
	return &fakeIdempotency{claims: make(map[string]fakeSendClaim)}
}

func (f *fakeIdempotency) Claim(ctx context.Context, key, id string, _ time.Duration) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if claim, ok := f.claims[key]; ok {
		if claim.completed {
			return claim.id, nil
		}
		return "", domain.ErrSendInProgress
	}
	f.claims[key] = fakeSendClaim{id: id}
	return "", nil
}

func (f *fakeIdempotency) Complete(ctx context.Context, key, id string, _ time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims[key] = fakeSendClaim{id: id, completed: true}
	return nil
}

func (f *fakeIdempotency) Release(ctx context.Context, key, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if claim := f.claims[key]; claim.id == id && !claim.completed {
		delete(f.claims, key)
	}
	return nil
}

func TestSend_Idempotency_ConcurrentDuplicate(t *testing.T) {
	svc, _, pub := newSvc()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	in := SendInput{TenantID: "t1", Recipient: "a@b.co", IdempotencyKey: "concurrent"}
	started, resume := make(chan struct{}, 2), make(chan struct{})
	pub.before = func(ctx context.Context) error {
		started <- struct{}{}
		select {
		case <-resume:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	type outcome struct {
		result SendResult
		err    error
	}
	first := make(chan outcome, 1)
	go func() {
		result, err := svc.Send(ctx, in)
		first <- outcome{result, err}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("first send did not reach the publisher")
	}
	if res, err := svc.Send(ctx, in); !errors.Is(err, domain.ErrSendInProgress) || res.RequestID != "" {
		t.Fatalf("duplicate during publish: id = %q, error = %v", res.RequestID, err)
	}
	close(resume)
	sent := <-first
	if sent.err != nil || sent.result.RequestID == "" {
		t.Fatalf("first send: id = %q, error = %v", sent.result.RequestID, sent.err)
	}
	replay, err := svc.Send(ctx, in)
	if err != nil || replay.RequestID != sent.result.RequestID || len(pub.events) != 1 {
		t.Fatalf("replay: id = %q, error = %v, publishes = %d", replay.RequestID, err, len(pub.events))
	}
}

func TestSend_Idempotency_CompletesAfterClientCancellation(t *testing.T) {
	svc, _, pub := newSvc()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pub.before = func(context.Context) error {
		cancel()
		return nil
	}
	in := SendInput{TenantID: "t1", Recipient: "a@b.co", IdempotencyKey: "cancelled"}
	first, err := svc.Send(ctx, in)
	if err != nil || first.RequestID == "" {
		t.Fatalf("send: id = %q, error = %v", first.RequestID, err)
	}
	replay, err := svc.Send(context.Background(), in)
	if err != nil || replay.RequestID != first.RequestID || len(pub.events) != 1 {
		t.Fatalf("replay: id = %q, error = %v, publishes = %d", replay.RequestID, err, len(pub.events))
	}
}
