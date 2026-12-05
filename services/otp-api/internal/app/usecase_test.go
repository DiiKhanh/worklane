package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/duykhanh/worklane/services/otp-api/internal/domain"
)

// fakeStore models Redis key expiry against clock, so tests can observe a code's
// lifetime the way the real adapter enforces it.
type fakeStore struct {
	mu    sync.Mutex
	m     map[string]CodeRecord
	exp   map[string]time.Time
	clock Clock
}

func newFakeStore(clock Clock) *fakeStore {
	return &fakeStore{m: map[string]CodeRecord{}, exp: map[string]time.Time{}, clock: clock}
}
func (f *fakeStore) Save(_ context.Context, k string, r CodeRecord, ttl time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[k] = r
	f.exp[k] = f.clock.Now().Add(ttl)
	return nil
}
func (f *fakeStore) Get(_ context.Context, k string) (CodeRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expire(k)
	r, ok := f.m[k]
	if !ok {
		return CodeRecord{}, domain.ErrNotFound
	}
	return r, nil
}
func (f *fakeStore) ReserveAttempt(_ context.Context, k string, maxAttempts int) (CodeRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expire(k)
	r, ok := f.m[k]
	if !ok {
		return CodeRecord{}, domain.ErrNotFound
	}
	if r.Attempts >= maxAttempts {
		return CodeRecord{}, domain.ErrTooManyAttempts
	}
	r.Attempts++
	f.m[k] = r // expiry deadline untouched, like Redis KEEPTTL
	return r, nil
}
func (f *fakeStore) Consume(_ context.Context, k, requestID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expire(k)
	if r, ok := f.m[k]; !ok || r.Salt != requestID {
		return domain.ErrNotFound
	}
	delete(f.m, k)
	delete(f.exp, k)
	return nil
}

func (f *fakeStore) expire(k string) {
	if deadline, ok := f.exp[k]; ok && !f.clock.Now().Before(deadline) {
		delete(f.m, k)
		delete(f.exp, k)
	}
}

type fakeRepo struct {
	states     map[string]string
	lastInsert Request
}

func newFakeRepo() *fakeRepo { return &fakeRepo{states: map[string]string{}} }
func (f *fakeRepo) InsertRequest(_ context.Context, r Request) error {
	f.states[r.ID] = r.State
	f.lastInsert = r
	return nil
}
func (f *fakeRepo) UpdateState(_ context.Context, id, to string) error {
	f.states[id] = to
	return nil
}
func (f *fakeRepo) ListRequests(context.Context, string, int) ([]Request, error) { return nil, nil }
func (f *fakeRepo) ListDeliveryLogs(context.Context, string, int) ([]DeliveryLog, error) {
	return nil, nil
}
func (f *fakeRepo) Stats(context.Context, string, time.Time) (Stats, error) { return Stats{}, nil }

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

// manualClock is a clock tests can move forward to cross TTL boundaries.
type manualClock struct{ t time.Time }

func (c *manualClock) Now() time.Time          { return c.t }
func (c *manualClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

func newSvc() (*Service, *fakeRepo, *fakeSendQueue) {
	return newSvcWithClock(&manualClock{t: time.Unix(1000, 0)})
}

func newSvcWithClock(clock *manualClock) (*Service, *fakeRepo, *fakeSendQueue) {
	repo := newFakeRepo()
	queue := newFakeSendQueue(repo, clock)
	svc := New(Deps{
		Store: newFakeStore(clock), Counter: newFakeCounter(), LegacyReplay: &fakeLegacyReplay{},
		Sends: queue, Repo: repo, Clock: clock,
	}, Config{
		CodeLength: 6, TTL: 5 * time.Minute, MaxVerifyAttempts: 3, RequestedTopic: "otp.requested",
		Limits: LimitConfig{PerRecipientMax: 5, PerRecipientWindow: time.Hour,
			PerTenantMax: 100, PerTenantWindow: time.Hour, ResendCooldown: 0},
	})
	return svc, repo, queue
}

func TestSend_QueuesLocaleDefaultingToEn(t *testing.T) {
	svc, _, queue := newSvc()
	if _, err := svc.Send(context.Background(), SendInput{TenantID: "t1", Recipient: "a@b.co"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	evt := queue.sends[0].Event
	if evt.Locale != "en" {
		t.Fatalf("empty locale must default to en, got %q", evt.Locale)
	}
}

func TestSend_QueuesGivenLocale(t *testing.T) {
	svc, _, queue := newSvc()
	if _, err := svc.Send(context.Background(), SendInput{TenantID: "t1", Recipient: "a@b.co", Locale: "vi"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if evt := queue.sends[0].Event; evt.Locale != "vi" {
		t.Fatalf("locale should pass through, got %q", evt.Locale)
	}
}

func TestSend_ThenVerify_Success(t *testing.T) {
	svc, repo, queue := newSvc()
	ctx := context.Background()
	res, err := svc.Send(ctx, SendInput{TenantID: "t1", Recipient: "a@b.co"})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if len(queue.sends) != 1 || queue.sends[0].Topic != "otp.requested" {
		t.Fatalf("expected one queued otp.requested event, got %d sends", len(queue.sends))
	}
	if err := svc.Verify(ctx, VerifyInput{TenantID: "t1", Recipient: "a@b.co", Code: res.Code}); err != nil {
		t.Fatalf("verify correct code: %v", err)
	}
	if repo.states[res.RequestID] != string(domain.StateVerified) {
		t.Fatalf("request should be verified, got %q", repo.states[res.RequestID])
	}
}

func TestSend_SMSChannel_QueuesSMSEvent(t *testing.T) {
	svc, repo, queue := newSvc()
	res, err := svc.Send(context.Background(), SendInput{
		TenantID: "t1", Recipient: "+84901234567", Channel: "sms",
	})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if res.RequestID == "" {
		t.Fatal("expected a request id")
	}
	evt := queue.sends[0].Event
	if evt.Channel != "sms" || evt.Recipient != "+84901234567" {
		t.Fatalf("published event = %+v, want sms channel", evt)
	}
	if got := repo.lastInsert.Channel; got != "sms" {
		t.Fatalf("audit row channel = %q, want sms", got)
	}
}

func TestSend_PhoneUnderEmailChannel_Rejected(t *testing.T) {
	svc, _, _ := newSvc()
	_, err := svc.Send(context.Background(), SendInput{
		TenantID: "t1", Recipient: "+84901234567", Channel: "email",
	})
	if !errors.Is(err, domain.ErrInvalidRecipient) {
		t.Fatalf("want ErrInvalidRecipient, got %v", err)
	}
}

func TestSend_OmittedChannel_DefaultsToEmail(t *testing.T) {
	svc, _, queue := newSvc()
	if _, err := svc.Send(context.Background(), SendInput{
		TenantID: "t1", Recipient: "user@example.com", // no Channel
	}); err != nil {
		t.Fatalf("send: %v", err)
	}
	evt := queue.sends[0].Event
	if evt.Channel != "email" {
		t.Fatalf("default channel should be email, got %q", evt.Channel)
	}
}

func TestVerify_WrongCode_LocksAfterMax(t *testing.T) {
	svc, _, _ := newSvc()
	ctx := context.Background()
	res, err := svc.Send(ctx, SendInput{TenantID: "t1", Recipient: "a@b.co"})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	in := VerifyInput{TenantID: "t1", Recipient: "a@b.co", Code: wrongCode(res.Code)}
	for i := 0; i < 3; i++ {
		if err := svc.Verify(ctx, in); err != domain.ErrCodeMismatch {
			t.Fatalf("attempt %d want ErrCodeMismatch, got %v", i, err)
		}
	}
	if err := svc.Verify(ctx, in); err != domain.ErrTooManyAttempts {
		t.Fatalf("want ErrTooManyAttempts after max, got %v", err)
	}
}

// A code's lifetime is fixed at issuance: a wrong guess must not restart the TTL, or
// an attacker (or a confused user) could keep a code alive indefinitely.
func TestVerify_WrongAttempt_DoesNotExtendExpiry(t *testing.T) {
	clock := &manualClock{t: time.Unix(1000, 0)}
	svc, _, _ := newSvcWithClock(clock) // TTL 5m
	ctx := context.Background()
	res, err := svc.Send(ctx, SendInput{TenantID: "t1", Recipient: "a@b.co"})
	if err != nil {
		t.Fatalf("send: %v", err)
	}

	clock.Advance(4 * time.Minute)
	if err := svc.Verify(ctx, VerifyInput{TenantID: "t1", Recipient: "a@b.co", Code: wrongCode(res.Code)}); err != domain.ErrCodeMismatch {
		t.Fatalf("wrong guess want ErrCodeMismatch, got %v", err)
	}

	clock.Advance(time.Minute) // exactly issuance + TTL
	if err := svc.Verify(ctx, VerifyInput{TenantID: "t1", Recipient: "a@b.co", Code: res.Code}); err != domain.ErrNotFound {
		t.Fatalf("code must expire at issuance+TTL despite the wrong guess, got %v", err)
	}
}

func TestVerify_WrongAttempt_CountSurvivesWithinLifetime(t *testing.T) {
	clock := &manualClock{t: time.Unix(1000, 0)}
	svc, _, _ := newSvcWithClock(clock) // TTL 5m, 3 attempts
	ctx := context.Background()
	res, _ := svc.Send(ctx, SendInput{TenantID: "t1", Recipient: "a@b.co"})
	for i := 0; i < 3; i++ {
		clock.Advance(time.Minute)
		if err := svc.Verify(ctx, VerifyInput{TenantID: "t1", Recipient: "a@b.co", Code: wrongCode(res.Code)}); err != domain.ErrCodeMismatch {
			t.Fatalf("attempt %d want ErrCodeMismatch, got %v", i, err)
		}
	}
	clock.Advance(time.Minute) // 4m after issuance: still alive, but locked
	if err := svc.Verify(ctx, VerifyInput{TenantID: "t1", Recipient: "a@b.co", Code: res.Code}); err != domain.ErrTooManyAttempts {
		t.Fatalf("want ErrTooManyAttempts before expiry, got %v", err)
	}
}

// wrongCode returns a same-length code guaranteed to differ from code.
func wrongCode(code string) string {
	if code[0] == '0' {
		return "1" + code[1:]
	}
	return "0" + code[1:]
}

func TestVerify_NoActiveCode(t *testing.T) {
	svc, _, _ := newSvc()
	if err := svc.Verify(context.Background(), VerifyInput{TenantID: "t1", Recipient: "x@y.co", Code: "111111"}); err != domain.ErrNotFound {
		t.Fatalf("want ErrNotFound for no active code, got %v", err)
	}
}

func TestSend_RateLimited(t *testing.T) {
	repo := newFakeRepo()
	clock := fixedClock{t: time.Unix(1000, 0)}
	svc := New(Deps{
		Store: newFakeStore(clock), Counter: newFakeCounter(), Repo: repo, Sends: newFakeSendQueue(repo, clock),
		Clock: clock,
	}, Config{
		CodeLength: 6, TTL: time.Minute, MaxVerifyAttempts: 3, RequestedTopic: "otp.requested",
		Limits: LimitConfig{PerRecipientMax: 1, PerRecipientWindow: time.Hour,
			PerTenantMax: 100, PerTenantWindow: time.Hour, ResendCooldown: 0},
	})
	ctx := context.Background()
	if _, err := svc.Send(ctx, SendInput{TenantID: "t1", Recipient: "a@b.co"}); err != nil {
		t.Fatalf("first send: %v", err)
	}
	if _, err := svc.Send(ctx, SendInput{TenantID: "t1", Recipient: "a@b.co"}); err != domain.ErrRateLimited {
		t.Fatalf("second send want ErrRateLimited, got %v", err)
	}
}

func TestSend_Idempotency_Collapses(t *testing.T) {
	svc, _, queue := newSvc()
	ctx := context.Background()
	in := SendInput{TenantID: "t1", Recipient: "a@b.co", IdempotencyKey: "abc"}
	r1, err := svc.Send(ctx, in)
	if err != nil {
		t.Fatalf("send 1: %v", err)
	}
	r2, err := svc.Send(ctx, in)
	if err != nil {
		t.Fatalf("send 2: %v", err)
	}
	if r1.RequestID != r2.RequestID {
		t.Fatalf("idempotent send must return same request id (%q vs %q)", r1.RequestID, r2.RequestID)
	}
	if len(queue.sends) != 1 {
		t.Fatalf("idempotent send must enqueue once, got %d", len(queue.sends))
	}
	if err := svc.Verify(ctx, VerifyInput{TenantID: in.TenantID, Recipient: in.Recipient, Code: r1.Code}); err != nil {
		t.Fatalf("verify issued code: %v", err)
	}
	r3, err := svc.Send(ctx, in)
	if err != nil || r3.RequestID != r1.RequestID || len(queue.sends) != 1 {
		t.Fatalf("replay after code consumption: id = %q, error = %v, queued = %d", r3.RequestID, err, len(queue.sends))
	}
}
