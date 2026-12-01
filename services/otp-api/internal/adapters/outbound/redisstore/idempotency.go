package redisstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/duykhanh/worklane/services/otp-api/internal/domain"
)

const pendingSendPrefix = "pending:"

var claimSendScript = goredis.NewScript(`
local existing = redis.call('GET', KEYS[1])
if existing == ARGV[1] then
  return ''
end
if existing then
  return existing
end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
return ''
`)

func (s *Store) Claim(ctx context.Context, key, requestID string, ttl time.Duration) (string, error) {
	value, err := claimSendScript.Run(ctx, s.c, []string{key}, pendingSendPrefix+requestID, ttl.Milliseconds()).Text()
	if err != nil {
		return "", fmt.Errorf("redis: claim send: %w", err)
	}
	// Legacy markers also lack proof of publication. Let them expire before resending.
	if value == "1" || strings.HasPrefix(value, pendingSendPrefix) {
		return "", domain.ErrSendInProgress
	}
	return value, nil
}

var completeSendScript = goredis.NewScript(`
local existing = redis.call('GET', KEYS[1])
if existing == ARGV[2] then
  return 1
end
if existing ~= ARGV[1] then
  return 0
end
if tonumber(ARGV[3]) > 0 then
  redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
else
  redis.call('SET', KEYS[1], ARGV[2])
end
return 1
`)

func (s *Store) Complete(ctx context.Context, key, requestID string, ttl time.Duration) error {
	expiryMillis := ttl.Milliseconds()
	if ttl > 0 {
		expiryMillis = max(1, expiryMillis)
	}
	completed, err := completeSendScript.Run(ctx, s.c, []string{key}, pendingSendPrefix+requestID, requestID, expiryMillis).Int()
	if err != nil {
		return fmt.Errorf("redis: complete send: %w", err)
	}
	if completed == 0 {
		return errors.New("redis: send claim lost before completion")
	}
	return nil
}

var releaseSendScript = goredis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`)

func (s *Store) Release(ctx context.Context, key, requestID string) error {
	if err := releaseSendScript.Run(ctx, s.c, []string{key}, pendingSendPrefix+requestID).Err(); err != nil {
		return fmt.Errorf("redis: release send: %w", err)
	}
	return nil
}
