package app

import (
	"context"
	"time"
)

type Outbox interface {
	// PublishNext leaves the event queued if publication or its acknowledgement fails.
	PublishNext(ctx context.Context, pub Publisher, retryDelay time.Duration) (bool, error)
	PruneReplays(ctx context.Context) error
}

type Relay struct {
	Outbox       Outbox
	Publisher    Publisher
	PollInterval time.Duration
	RetryDelay   time.Duration
}

func (r Relay) Run(ctx context.Context, reportError func(error)) {
	ticker := time.NewTicker(r.PollInterval)
	defer ticker.Stop()

	var nextPrune time.Time
	for ctx.Err() == nil {
		if now := time.Now(); !now.Before(nextPrune) {
			if err := r.Outbox.PruneReplays(ctx); err != nil && ctx.Err() == nil {
				reportError(err)
			}
			nextPrune = now.Add(time.Minute)
		}
		// Bound each drain so continuous traffic cannot prevent replay cleanup.
		for range 100 {
			if ctx.Err() != nil {
				return
			}
			processed, err := r.Outbox.PublishNext(ctx, r.Publisher, r.RetryDelay)
			if err != nil && ctx.Err() == nil {
				reportError(err)
			}
			if !processed {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
