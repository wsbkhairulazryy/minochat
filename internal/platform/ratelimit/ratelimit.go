// Package ratelimit counts attempts per key in fixed time windows.
package ratelimit

import (
	"context"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Limiter counts attempts.
type Limiter interface {
	// Hit records one attempt and reports whether it is within the limit.
	Hit(ctx context.Context, key string, limit int, window time.Duration) (allowed bool, err error)
	// Reset clears the count, for example after a successful login.
	Reset(ctx context.Context, key string) error
}

// Redis is a Limiter shared by every app instance.
type Redis struct {
	client *redis.Client
}

// NewRedis creates a Redis-backed Limiter.
func NewRedis(client *redis.Client) *Redis { return &Redis{client: client} }

// Hit implements Limiter.
func (l *Redis) Hit(ctx context.Context, key string, limit int, window time.Duration) (bool, error) {
	key = "ratelimit:" + key
	pipe := l.client.TxPipeline()
	incr := pipe.Incr(ctx, key)
	pipe.ExpireNX(ctx, key, window)
	if _, err := pipe.Exec(ctx); err != nil {
		return true, err // fail open: Redis trouble shouldn't lock everyone out
	}
	return incr.Val() <= int64(limit), nil
}

// Reset implements Limiter.
func (l *Redis) Reset(ctx context.Context, key string) error {
	return l.client.Del(ctx, "ratelimit:"+key).Err()
}

// Memory is an in-process Limiter for tests.
type Memory struct {
	mu     sync.Mutex
	counts map[string]memEntry
}

type memEntry struct {
	n       int
	expires time.Time
}

// NewMemory creates an in-memory Limiter.
func NewMemory() *Memory { return &Memory{counts: map[string]memEntry{}} }

// Hit implements Limiter.
func (l *Memory) Hit(_ context.Context, key string, limit int, window time.Duration) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.counts[key]
	if time.Now().After(e.expires) {
		e = memEntry{expires: time.Now().Add(window)}
	}
	e.n++
	l.counts[key] = e
	return e.n <= limit, nil
}

// Reset implements Limiter.
func (l *Memory) Reset(_ context.Context, key string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.counts, key)
	return nil
}
