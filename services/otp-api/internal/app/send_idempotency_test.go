package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/duykhanh/worklane/services/otp-api/internal/domain"
)

type fakeSendQueue struct {
	repo   *fakeRepo
	clock  Clock
	mu     sync.Mutex
	held   map[string]bool
	sends  []QueuedSend
	before func(context.Context) error
}

func newFakeSendQueue(repo *fakeRepo, clock Clock) *fakeSendQueue {
	return &fakeSendQueue{repo: repo, clock: clock, held: make(map[string]bool)}
}

func (q *fakeSendQueue) WithKey(_ context.Context, key string, work func(SendStore) error) error {
	q.mu.Lock()
	if q.held[key] {
		q.mu.Unlock()
		return domain.ErrSendInProgress
	}
	q.held[key] = true
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		delete(q.held, key)
		q.mu.Unlock()
	}()
	return work(q)
}

func (q *fakeSendQueue) Replay(_ context.Context, key string) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, send := range q.sends {
		if send.ReplayKey == key && q.clock.Now().Before(send.ReplayUntil) {
			return send.Request.ID, nil
		}
	}
	return "", nil
}

func (q *fakeSendQueue) Enqueue(ctx context.Context, send QueuedSend) error {
	if q.before != nil {
		if err := q.before(ctx); err != nil {
			return err
		}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sends = append(q.sends, send)
	return q.repo.InsertRequest(ctx, send.Request)
}

type fakeLegacyReplay struct {
	id  string
	err error
}

func (f *fakeLegacyReplay) Lookup(context.Context, string) (string, error) {
	return f.id, f.err
}

func TestSend_Idempotency_ConcurrentDuplicate(t *testing.T) {
	svc, _, queue := newSvc()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	in := SendInput{TenantID: "t1", Recipient: "a@b.co", IdempotencyKey: "concurrent"}
	started, resume := make(chan struct{}), make(chan struct{})
	queue.before = func(ctx context.Context) error {
		close(started)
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
		t.Fatal("first send did not reach the queue")
	}
	if res, err := svc.Send(ctx, in); !errors.Is(err, domain.ErrSendInProgress) || res.RequestID != "" {
		t.Fatalf("duplicate during enqueue: id = %q, error = %v", res.RequestID, err)
	}
	close(resume)
	sent := <-first
	if sent.err != nil || sent.result.RequestID == "" {
		t.Fatalf("first send: id = %q, error = %v", sent.result.RequestID, sent.err)
	}
	replay, err := svc.Send(ctx, in)
	if err != nil || replay.RequestID != sent.result.RequestID || len(queue.sends) != 1 {
		t.Fatalf("replay: id = %q, error = %v, queued = %d", replay.RequestID, err, len(queue.sends))
	}
}

func TestSend_Idempotency_RetriesFailedEnqueue(t *testing.T) {
	svc, _, queue := newSvc()
	ctx := context.Background()
	in := SendInput{TenantID: "t1", Recipient: "a@b.co", IdempotencyKey: "retry"}
	dbErr := errors.New("mysql unavailable")
	queue.before = func(context.Context) error { return dbErr }
	if got, err := svc.Send(ctx, in); !errors.Is(err, dbErr) || got.RequestID != "" {
		t.Fatalf("failed send: id = %q, error = %v", got.RequestID, err)
	}
	queue.before = nil
	got, err := svc.Send(ctx, in)
	if err != nil || len(queue.sends) != 1 || queue.sends[0].Event.RequestID != got.RequestID {
		t.Fatalf("retry: id = %q, error = %v, queued = %d", got.RequestID, err, len(queue.sends))
	}
}

func TestSend_Idempotency_ReplaysWhenRedisIsUnavailable(t *testing.T) {
	svc, _, queue := newSvc()
	legacy := &fakeLegacyReplay{}
	svc.d.LegacyReplay = legacy
	queue.before = func(context.Context) error {
		legacy.err = errors.New("redis unavailable")
		return nil
	}
	in := SendInput{TenantID: "t1", Recipient: "a@b.co", IdempotencyKey: "redis-outage"}
	first, err := svc.Send(context.Background(), in)
	if err != nil || first.RequestID == "" {
		t.Fatalf("accept send without Redis finalization: id = %q, error = %v", first.RequestID, err)
	}
	replay, err := svc.Send(context.Background(), in)
	if err != nil || replay.RequestID != first.RequestID {
		t.Fatalf("replay: id = %q, error = %v", replay.RequestID, err)
	}
}

func TestSend_Idempotency_ExpiresAndIsTenantScoped(t *testing.T) {
	clock := &manualClock{t: time.Unix(1000, 0)}
	svc, _, queue := newSvcWithClock(clock)
	ctx := context.Background()
	in := SendInput{TenantID: "t1", Recipient: "a@b.co", IdempotencyKey: "reused"}
	first, err := svc.Send(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	otherTenant := in
	otherTenant.TenantID = "t2"
	other, err := svc.Send(ctx, otherTenant)
	if err != nil || other.RequestID == first.RequestID {
		t.Fatalf("different tenant: id = %q, error = %v", other.RequestID, err)
	}
	clock.Advance(svc.cfg.TTL)
	afterExpiry, err := svc.Send(ctx, in)
	if err != nil || afterExpiry.RequestID == first.RequestID || len(queue.sends) != 3 {
		t.Fatalf("after expiry: id = %q, error = %v, queued = %d", afterExpiry.RequestID, err, len(queue.sends))
	}
}

func TestSend_Idempotency_ReplayDoesNotNeedTheLock(t *testing.T) {
	svc, _, queue := newSvc()
	ctx := context.Background()
	in := SendInput{TenantID: "t1", Recipient: "a@b.co", IdempotencyKey: "completed"}
	first, err := svc.Send(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	err = queue.WithKey(ctx, "otp:idem:t1:completed", func(SendStore) error {
		got, err := svc.Send(ctx, in)
		if err != nil || got.RequestID != first.RequestID {
			t.Fatalf("replay while the lock is held: id = %q, error = %v", got.RequestID, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
