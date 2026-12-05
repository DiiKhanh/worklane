package redisstore

import (
	"context"
	"errors"
	"fmt"
	"strings"

	goredis "github.com/redis/go-redis/v9"

	"github.com/duykhanh/worklane/services/otp-api/internal/domain"
)

// Lookup reads replay markers from the synchronous send path during rollout.
func (s *Store) Lookup(ctx context.Context, key string) (string, error) {
	value, err := s.c.Get(ctx, key).Result()
	if errors.Is(err, goredis.Nil) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("redis: read legacy send marker: %w", err)
	}
	if value == "1" || strings.HasPrefix(value, "pending:") {
		return "", domain.ErrSendInProgress
	}
	return value, nil
}
