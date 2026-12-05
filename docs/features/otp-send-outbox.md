# OTP send outbox

HTTP 202 means MySQL has committed the request for delivery. The commit contains
the masked audit row, the encrypted Kafka event, and, when supplied, the
tenant-scoped idempotency key hash and its request ID. A separate polling relay
publishes to Kafka with at-least-once delivery.

```mermaid
sequenceDiagram
    participant C as Client
    participant A as OTP API
    participant R as Redis
    participant M as MySQL
    participant K as Kafka
    participant D as OTP dispatcher
    C->>A: Send OTP
    A->>M: Lock key and check replay
    A->>R: Apply limits and store code hash
    A->>M: Commit audit, encrypted event, and replay
    A-->>C: 202 with request ID
    loop Until Kafka acknowledges
        A->>M: Relay locks one ready event
        A->>K: Publish using request ID
    end
    A->>M: Remove acknowledged event
    K->>D: Deliver event (possibly again)
    D->>M: Serialize and record outcome by request ID
```

## Request and retry behavior

- Keyed requests use a nonblocking MySQL session lock. Concurrent callers get
  HTTP 409 while the first call holds the lock. If the process or connection
  dies, MySQL releases the lock. This assumes one writable MySQL primary.
- Replays return the original HTTP 202 and request ID for the configured OTP
  lifetime, including after code consumption. They read MySQL before Redis.
  The existing cooldown and rate limits apply to new sends.
- The API still writes the verification hash to Redis before accepting a send.
  If MySQL fails before commit, the Redis code and rate-limit effects can
  remain until their original TTLs. If the API loses the commit response,
  a retry with the same key recovers the committed ID when present.
- The relay locks one ready row while publishing and deletes it after Kafka
  acknowledges. A failed attempt is delayed so other ready events can move
  ahead. A crash after the broker accepts a message can cause the same ID
  to be published again. Each attempt uses the topic saved at acceptance.
- The dispatcher serializes provider calls by request ID and commits the
  result alongside the delivery log. Retries resume outcome notification from
  the saved result. If the dispatcher itself crashes after the provider accepts
  the message and before the result commits, that provider call may repeat.
  SMTP and SMS providers cannot share the MySQL transaction.
- During an extended outage, a queued event can reach Kafka after its code
  expires or is superseded. The Redis verification lifetime stays fixed.
  The send endpoint caps request bodies at 64 KiB to keep accepted events
  within the broker's default message-size limit.

## Configuration

| Setting | Purpose |
| --- | --- |
| `OTP_OUTBOX_KEY` or `OTP_OUTBOX_KEY_FILE` | Required base64-encoded 32-byte AES-GCM key. The relay deletes ciphertext after publication is acknowledged. |
| `OTP_OUTBOX_POLL_INTERVAL` | Polling interval, default `250ms`. |
| `OTP_OUTBOX_RETRY_DELAY` | Delay after an unsuccessful attempt, default `5s`. |

## Rollout and rollback

1. Provision a stable outbox key and apply additive OTP migration 0005.
   The OTP API applies it automatically at startup. The dispatcher needs the
   migration before it starts consuming with receipts.
2. Upgrade the dispatcher before enabling sends through the new API. If
   migration is applied by the new API, keep send traffic paused until both
   versions are active. Stop old API writers before resuming traffic.
3. The new API reads legacy Redis replay IDs until they expire. Legacy pending
   markers still produce HTTP 409 until their existing TTL expires.
4. If rolling back, keep a new relay running with the same key until all
   accepted rows are acknowledged. Keep the new dispatcher through broker
   backlog drain, and allow the new replay window to close before routing
   retries to the old API. Leave the additive tables in place.

Keep the key available for every pending row. Drain the outbox before changing
the key. Dispatcher receipts are retained alongside their delivery logs so
replaying the Kafka topic does not repeat completed provider calls for those
requests.
