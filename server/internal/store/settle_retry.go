package store

import (
	"context"
	"errors"
	"fmt"
	"log"
	"relicraid/internal/drop"
	"time"
)

type retryPolicy struct {
	attempts int
	timeout  time.Duration
	waits    []time.Duration
}

var defaultRetry = retryPolicy{
	attempts: 3,
	timeout:  2 * time.Second,
	waits:    []time.Duration{200 * time.Millisecond, 1000 * time.Millisecond},
}
var errClaimUnconfirmed = errors.New("claimed unconfirmed")

func settleWithRetry(ctx context.Context, p retryPolicy, attempt func(context.Context) ([]drop.Relic, error)) ([]drop.Relic, error) {
	var errLast error
	for i := 0; i < p.attempts; i++ {
		if i > 0 {
			timer := time.NewTimer(p.waits[i-1])
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%w: %w", errClaimUnconfirmed, ctx.Err())
		}
		ctxp, cancel := context.WithTimeout(ctx, p.timeout)
		relics, err := attempt(ctxp)
		cancel()
		if err != nil {
			log.Printf("settle attempt %d/%d\n  failed: %v", i, p.attempts, err)
			errLast = err
		} else {
			return relics, nil
		}
	}
	return nil, fmt.Errorf("%w and %w", errLast, errClaimUnconfirmed)
}
