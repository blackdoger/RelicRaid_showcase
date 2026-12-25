package ratelimit

import (
	"math"
	"time"
)

type tokenBucket struct {
	rate           float64
	n              float64
	capacity       float64
	lastUpdateTime time.Time
}

func newTokenBucket(rate, burst float64, now time.Time) tokenBucket {
	tb := tokenBucket{
		rate:           rate,
		capacity:       burst,
		lastUpdateTime: now,
		n:              burst,
	}
	return tb
}
func (b *tokenBucket) take(now time.Time) bool {
	b.n = min(b.n+b.rate*now.Sub(b.lastUpdateTime).Seconds(), b.capacity)
	b.lastUpdateTime = now
	if b.n >= 1 {
		b.n -= 1
		return true
	}
	return false
}
func (b *tokenBucket) untilNext(now time.Time) time.Duration {
	b.n += b.rate * now.Sub(b.lastUpdateTime).Seconds()
	b.lastUpdateTime = now
	if b.n >= 1 {
		return 0
	}
	duration := ((1 - b.n) / b.rate) * float64(time.Second)
	return time.Duration(math.Ceil(duration)) + 1
}
