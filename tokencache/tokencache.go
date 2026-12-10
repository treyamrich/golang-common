// Package tokencache caches a short-lived credential (an access token,
// an ID token, a TokenReview verdict) until shortly before it expires.
//
// It exists so every service gets the same, tested behaviour instead of
// a hand-rolled mutex and expiry check:
//
//   - Concurrent callers share one fetch (singleflight): a burst of
//     requests on a cold or expired cache makes one upstream call.
//   - The fetch runs outside the lock, so readers of a still-valid
//     value never wait on network I/O.
//   - The fetch runs on a context detached from the caller that started
//     it (context.WithoutCancel plus a timeout), so one caller giving up
//     returns ctx.Err() to that caller only; the others still get the
//     result.
//   - A value is reused until expiry minus a skew (DefaultSkew).
//   - Errors are not cached, unless WithErrorBackoff asks for a short
//     negative-cache window to protect a failing upstream.
//   - Invalidate drops the value, for a retry after an upstream 401.
//
// Cache holds one value; Keyed holds one per key (per user, per token
// hash, ...).
package tokencache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// DefaultSkew is how long before its expiry a value is treated as
// stale, so a token is never handed out moments before it expires.
const DefaultSkew = 30 * time.Second

// DefaultFetchTimeout bounds one fetch, since the fetch no longer
// inherits the caller's deadline.
const DefaultFetchTimeout = 30 * time.Second

// Fetch obtains a fresh value and the time it expires. A zero expiry,
// or one already inside the skew window, means "use once, don't cache".
type Fetch[T any] func(ctx context.Context) (T, time.Time, error)

// Option configures a Cache or Keyed.
type Option func(*options)

type options struct {
	skew         time.Duration
	fetchTimeout time.Duration
	errBackoff   time.Duration
	now          func() time.Time
	maxEntries   int
}

func defaults() options {
	return options{skew: DefaultSkew, fetchTimeout: DefaultFetchTimeout, now: time.Now, maxEntries: 1024}
}

// WithSkew overrides DefaultSkew. Negative values are treated as 0.
func WithSkew(d time.Duration) Option {
	return func(o *options) { o.skew = max(d, 0) }
}

// WithFetchTimeout overrides DefaultFetchTimeout. 0 means no timeout
// (the fetch must bound itself, e.g. with an HTTP client timeout).
func WithFetchTimeout(d time.Duration) Option {
	return func(o *options) { o.fetchTimeout = max(d, 0) }
}

// WithErrorBackoff makes a failed fetch's error the answer for d, so a
// burst of callers against a failing upstream makes one call per d
// instead of one per caller. Default 0: every Get after a failure
// fetches again.
func WithErrorBackoff(d time.Duration) Option {
	return func(o *options) { o.errBackoff = max(d, 0) }
}

// WithClock overrides time.Now (tests).
func WithClock(now func() time.Time) Option {
	return func(o *options) { o.now = now }
}

// WithMaxEntries bounds a Keyed cache (default 1024). When a new key
// would exceed it, expired idle entries are dropped first, then the
// idle rest. Ignored by Cache.
func WithMaxEntries(n int) Option {
	return func(o *options) { o.maxEntries = n }
}

// ErrFetchPanicked is returned to every waiter when the fetch panics.
var ErrFetchPanicked = errors.New("tokencache: fetch panicked")

// Cache holds one value. The zero value is not usable; call New.
// Safe for concurrent use.
type Cache[T any] struct {
	fetch Fetch[T]
	opts  options

	mu       sync.Mutex
	val      T
	exp      time.Time // zero: nothing cached
	inflight *call[T]
	errUntil time.Time
	err      error
}

type call[T any] struct {
	done chan struct{}
	val  T
	err  error
}

// New returns a Cache that obtains values with fetch.
func New[T any](fetch Fetch[T], opts ...Option) *Cache[T] {
	o := defaults()
	for _, opt := range opts {
		opt(&o)
	}
	return &Cache[T]{fetch: fetch, opts: o}
}

// Get returns the cached value while it is fresh, otherwise waits for a
// fetch (joining one already in flight). If ctx ends first Get returns
// ctx.Err(); the fetch carries on for the other callers and the cache.
func (c *Cache[T]) Get(ctx context.Context) (T, error) {
	c.mu.Lock()
	now := c.opts.now()
	if c.freshLocked(now) {
		v := c.val
		c.mu.Unlock()
		return v, nil
	}
	if c.err != nil && now.Before(c.errUntil) {
		err := c.err
		c.mu.Unlock()
		var zero T
		return zero, err
	}
	cl := c.inflight
	if cl == nil {
		cl = &call[T]{done: make(chan struct{})}
		c.inflight = cl
		go c.run(context.WithoutCancel(ctx), cl)
	}
	c.mu.Unlock()

	select {
	case <-cl.done:
		return cl.val, cl.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// Invalidate drops the cached value (and any cached error), e.g. after
// the upstream rejected it with 401. A fetch already in flight still
// answers its waiters but its result is not cached, since it may have
// fetched the value just rejected.
func (c *Cache[T]) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	var zero T
	c.val, c.exp = zero, time.Time{}
	c.err, c.errUntil = nil, time.Time{}
	c.inflight = nil
}

// idleExpired reports whether the cache holds nothing usable and has no
// fetch in flight (Keyed eviction).
func (c *Cache[T]) idleExpired() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inflight == nil && !c.freshLocked(c.opts.now())
}

func (c *Cache[T]) idle() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inflight == nil
}

func (c *Cache[T]) freshLocked(now time.Time) bool {
	return !c.exp.IsZero() && now.Before(c.exp.Add(-c.opts.skew))
}

func (c *Cache[T]) run(ctx context.Context, cl *call[T]) {
	var exp time.Time
	defer func() {
		if r := recover(); r != nil {
			var zero T
			cl.val, cl.err, exp = zero, fmt.Errorf("%w: %v", ErrFetchPanicked, r), time.Time{}
		}
		c.finish(cl, exp)
		close(cl.done)
	}()
	if c.opts.fetchTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.opts.fetchTimeout)
		defer cancel()
	}
	cl.val, exp, cl.err = c.fetch(ctx)
}

func (c *Cache[T]) finish(cl *call[T], exp time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inflight != cl {
		return // invalidated while fetching: answer waiters, cache nothing
	}
	c.inflight = nil
	now := c.opts.now()
	if cl.err != nil {
		if c.opts.errBackoff > 0 {
			c.err, c.errUntil = cl.err, now.Add(c.opts.errBackoff)
		}
		return
	}
	c.err, c.errUntil = nil, time.Time{}
	c.val, c.exp = cl.val, exp
	if !c.freshLocked(now) {
		var zero T
		c.val, c.exp = zero, time.Time{} // use-once value
	}
}
