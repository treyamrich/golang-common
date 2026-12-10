package tokencache

import (
	"context"
	"sync"
	"time"
)

// KeyedFetch obtains a fresh value for key; see Fetch.
type KeyedFetch[K comparable, T any] func(ctx context.Context, key K) (T, time.Time, error)

// Keyed is a Cache per key, each with its own singleflight, so a slow
// fetch for one key never delays another. It holds at most
// WithMaxEntries keys. Safe for concurrent use.
type Keyed[K comparable, T any] struct {
	fetch KeyedFetch[K, T]
	opts  []Option
	max   int

	mu      sync.Mutex
	entries map[K]*Cache[T]
}

// NewKeyed returns a Keyed cache that obtains values with fetch.
func NewKeyed[K comparable, T any](fetch KeyedFetch[K, T], opts ...Option) *Keyed[K, T] {
	o := defaults()
	for _, opt := range opts {
		opt(&o)
	}
	return &Keyed[K, T]{fetch: fetch, opts: opts, max: o.maxEntries, entries: map[K]*Cache[T]{}}
}

// Get returns key's value; see Cache.Get.
func (k *Keyed[K, T]) Get(ctx context.Context, key K) (T, error) {
	return k.entry(key).Get(ctx)
}

// Invalidate drops key's value; see Cache.Invalidate.
func (k *Keyed[K, T]) Invalidate(key K) {
	k.mu.Lock()
	c, ok := k.entries[key]
	k.mu.Unlock()
	if ok {
		c.Invalidate()
	}
}

// Len reports how many keys are held (tests, metrics).
func (k *Keyed[K, T]) Len() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.entries)
}

func (k *Keyed[K, T]) entry(key K) *Cache[T] {
	k.mu.Lock()
	defer k.mu.Unlock()
	if c, ok := k.entries[key]; ok {
		return c
	}
	if k.max > 0 && len(k.entries) >= k.max {
		k.evictLocked()
	}
	c := New(func(ctx context.Context) (T, time.Time, error) { return k.fetch(ctx, key) }, k.opts...)
	k.entries[key] = c
	return c
}

// evictLocked drops expired idle entries; if that frees nothing, every
// idle entry (a fetch in flight is never dropped, so its result lands).
func (k *Keyed[K, T]) evictLocked() {
	for key, c := range k.entries {
		if c.idleExpired() {
			delete(k.entries, key)
		}
	}
	if len(k.entries) < k.max {
		return
	}
	for key, c := range k.entries {
		if c.idle() {
			delete(k.entries, key)
		}
	}
}
