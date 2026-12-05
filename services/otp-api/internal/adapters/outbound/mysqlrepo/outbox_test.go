//go:build integration

package mysqlrepo_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/IBM/sarama"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"
	tcredpanda "github.com/testcontainers/testcontainers-go/modules/redpanda"

	contracts "github.com/duykhanh/worklane/pkg/contracts/otp"
	"github.com/duykhanh/worklane/pkg/platform/kafka"
	platformredis "github.com/duykhanh/worklane/pkg/platform/redis"
	"github.com/duykhanh/worklane/services/otp-api/internal/adapters/outbound/mysqlrepo"
	"github.com/duykhanh/worklane/services/otp-api/internal/adapters/outbound/redisstore"
	"github.com/duykhanh/worklane/services/otp-api/internal/app"
	"github.com/duykhanh/worklane/services/otp-api/internal/domain"
)

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

type afterSaveStore struct {
	app.CodeStore
	after func(context.Context) error
}

func (s afterSaveStore) Save(ctx context.Context, key string, rec app.CodeRecord, ttl time.Duration) error {
	if err := s.CodeStore.Save(ctx, key, rec, ttl); err != nil {
		return err
	}
	return s.after(ctx)
}

type publishFunc func(context.Context, string, any) error

func (p publishFunc) Publish(ctx context.Context, topic string, event any) error {
	return p(ctx, topic, event)
}

func TestSend_OutboxRecoversAfterRestartAndAmbiguousAck(t *testing.T) {
	repo, db := newRepo(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{42}, 32))
	newQueue := func() *mysqlrepo.SendQueue {
		t.Helper()
		queue, err := mysqlrepo.NewSendQueue(db, key)
		if err != nil {
			t.Fatal(err)
		}
		return queue
	}
	queue := newQueue()

	redis, err := tcredis.Run(ctx, "redis:7")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = redis.Terminate(context.Background()) })
	url, err := redis.ConnectionString(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := platformredis.Open(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	store := redisstore.New(rc)
	saved, resume := make(chan struct{}), make(chan struct{})
	deps := app.Deps{Sends: queue, Repo: repo, Counter: store, LegacyReplay: store, Clock: wallClock{},
		Store: afterSaveStore{CodeStore: store, after: func(ctx context.Context) error {
			close(saved)
			select {
			case <-resume:
				return rc.Close()
			case <-ctx.Done():
				return ctx.Err()
			}
		}},
	}
	const topic = "otp.requested"
	cfg := app.Config{
		CodeLength: 6, TTL: 5 * time.Minute, RequestedTopic: topic,
		Limits: app.LimitConfig{PerRecipientMax: 5, PerRecipientWindow: time.Hour,
			PerTenantMax: 100, PerTenantWindow: time.Hour, ResendCooldown: time.Minute},
	}
	svc := app.New(deps, cfg)
	in := app.SendInput{TenantID: "t1", Recipient: "recipient@example.com", IdempotencyKey: "recover"}
	type sendOutcome struct {
		result app.SendResult
		err    error
	}
	finished := make(chan sendOutcome, 1)
	go func() {
		result, err := svc.Send(ctx, in)
		finished <- sendOutcome{result, err}
	}()
	select {
	case first := <-finished:
		t.Fatalf("send finished before Redis write completed: %v", first.err)
	case <-saved:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := svc.Send(ctx, in); !errors.Is(err, domain.ErrSendInProgress) {
		t.Fatalf("concurrent send: %v, want pending error", err)
	}
	close(resume)
	first := <-finished
	if first.err != nil || first.result.RequestID == "" {
		t.Fatalf("accept send with Redis disconnected after code storage: %v", first.err)
	}

	// A fresh queue and service see the transaction committed before any relay ran.
	queue = newQueue()
	deps.Sends = queue
	if replay, err := app.New(deps, cfg).Send(ctx, in); err != nil || replay.RequestID != first.result.RequestID {
		t.Fatalf("replay with Redis disconnected: id = %q, error = %v", replay.RequestID, err)
	}
	requests, err := repo.ListRequests(ctx, in.TenantID, 10)
	if err != nil || len(requests) != 1 || requests[0].ID != first.result.RequestID {
		t.Fatalf("audit lookup: %d rows, error = %v", len(requests), err)
	}
	var payload []byte
	if err := db.Raw("SELECT payload FROM otp_send_outbox WHERE request_id = ?", first.result.RequestID).Row().Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(payload, []byte(in.Recipient)) || bytes.Contains(payload, []byte(first.result.Code)) {
		t.Fatal("outbox contains plaintext OTP or recipient")
	}

	offline, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	brokerAddr := offline.Addr().String()
	if err := offline.Close(); err != nil {
		t.Fatal(err)
	}
	offlineProducer, err := kafka.NewRelayProducer([]string{brokerAddr}, time.Second)
	if err != nil {
		t.Fatalf("start relay producer with unavailable Kafka: %v", err)
	}
	t.Cleanup(func() { _ = offlineProducer.Close() })
	if processed, err := queue.PublishNext(ctx, offlineProducer, 0); !processed || err == nil {
		t.Fatalf("broker unavailable: processed = %v, error = %v", processed, err)
	}

	broker, err := tcredpanda.Run(ctx, "redpandadata/redpanda:v23.3.3")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broker.Terminate(context.Background()) })
	addr, err := broker.KafkaSeedBroker(ctx)
	if err != nil {
		t.Fatal(err)
	}
	brokers := []string{addr}
	admin, err := sarama.NewClusterAdmin(brokers, sarama.NewConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	if err := admin.CreateTopic(topic, &sarama.TopicDetail{NumPartitions: 1, ReplicationFactor: 1}, false); err != nil {
		t.Fatal(err)
	}
	producer, err := kafka.NewRelayProducer(brokers, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = producer.Close() })
	lostAck := errors.New("broker acknowledgement lost")
	ambiguous := publishFunc(func(ctx context.Context, topic string, event any) error {
		if err := producer.Publish(ctx, topic, event); err != nil {
			return err
		}
		return lostAck
	})
	if processed, err := queue.PublishNext(ctx, ambiguous, 0); !processed || !errors.Is(err, lostAck) {
		t.Fatalf("ambiguous ack: processed = %v, error = %v", processed, err)
	}
	queue = newQueue()
	if processed, err := queue.PublishNext(ctx, producer, time.Minute); !processed || err != nil {
		t.Fatalf("relay restarted after broker accepted: processed = %v, error = %v", processed, err)
	}
	if processed, err := queue.PublishNext(ctx, producer, 0); processed || err != nil {
		t.Fatalf("relay after successful ack: processed = %v, error = %v", processed, err)
	}
	consumer, err := sarama.NewConsumer(brokers, sarama.NewConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = consumer.Close() })
	partition, err := consumer.ConsumePartition(topic, 0, sarama.OffsetOldest)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = partition.Close() })
	for range 2 {
		select {
		case message, ok := <-partition.Messages():
			if !ok {
				t.Fatal("broker closed before returning both events")
			}
			var event contracts.RequestedEvent
			if _, err := kafka.Unwrap(message.Value, &event); err != nil {
				t.Fatal(err)
			}
			if event.RequestID != first.result.RequestID || string(message.Key) != first.result.RequestID ||
				event.Recipient != in.Recipient || event.Code != first.result.Code {
				t.Fatal("relayed event does not match the accepted request")
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestEnqueue_RollsBackAuditOnOutboxWriteFailure(t *testing.T) {
	repo, db := newRepo(t)
	ctx := context.Background()
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{42}, 32))
	queue, err := mysqlrepo.NewSendQueue(db, key)
	if err != nil {
		t.Fatal(err)
	}
	send := app.QueuedSend{
		Request: app.Request{ID: "r1", TenantID: "t1", Recipient: "a@b.co",
			Channel: "email", State: contracts.StateRequested, CreatedAt: time.Now()},
		Event:       contracts.RequestedEvent{RequestID: "r1", TenantID: "t1", Recipient: "a@b.co", Channel: "email"},
		Topic:       strings.Repeat("x", 250), // The Kafka topic column permits at most 249 characters.
		ReplayKey:   "otp:idem:t1:key",
		ReplayUntil: time.Now().Add(time.Minute),
	}
	if err := queue.Enqueue(ctx, send); err == nil {
		t.Fatal("expected outbox write to fail")
	}
	if rows, err := repo.ListRequests(ctx, "t1", 10); err != nil || len(rows) != 0 {
		t.Fatalf("partial audit write: %d rows, error = %v", len(rows), err)
	}
	if id, err := queue.Replay(ctx, send.ReplayKey); err != nil || id != "" {
		t.Fatalf("partial replay write: id = %q, error = %v", id, err)
	}
}
