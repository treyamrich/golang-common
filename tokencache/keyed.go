package tokencache

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"
)

// KeyedFetch obtains a fresh value for key; see Fetch.
type KeyedFetch[K comparable, T any] func(ctx context.Context, key K) (T, time.Time, error)

// Keyed is a Cache per key, each with its own singleflight, so a slow
// fetch for one key never delays another. It holds at most
// WithMaxEntries keys (see there for eviction). Safe for concurrent use.
type Keyed[K comparable, T any] struct {
	fetch KeyedFetch[K, T]
	opts  []Option
	max   int

	mu      sync.Mutex
	entries map[K]*keyedEntry[T]
}

type keyedEntry[T any] struct {
	c    *Cache[T]
	pins int // Gets in progress; a pinned entry is never evicted
}

// NewKeyed returns a Keyed cache that obtains values with fetch.
func NewKeyed[K comparable, T any](fetch KeyedFetch[K, T], opts ...Option) *Keyed[K, T] {
	o := defaults()
	for _, opt := range opts {
		opt(&o)
	}
	return &Keyed[K, T]{fetch: fetch, opts: opts, max: o.maxEntries, entries: map[K]*keyedEntry[T]{}}
}

// Get returns key's value; see Cache.Get.
func (k *Keyed[K, T]) Get(ctx context.Context, key K) (T, error) {
	e := k.pin(key)
	defer k.unpin(e)
	return e.c.Get(ctx)
}

// Invalidate drops key's value; see Cache.Invalidate.
func (k *Keyed[K, T]) Invalidate(key K) {
	k.mu.Lock()
	e, ok := k.entries[key]
	k.mu.Unlock()
	if ok {
		e.c.Invalidate()
	}
}

// Len reports how many keys are held (tests, metrics).
func (k *Keyed[K, T]) Len() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.entries)
}

// pin returns key's entry, creating it (and evicting one other if the
// cache is full), and marks it in use so it can't be evicted before
// the Get finishes.
func (k *Keyed[K, T]) pin(key K) *keyedEntry[T] {
	k.mu.Lock()
	defer k.mu.Unlock()
	e, ok := k.entries[key]
	if !ok {
		if k.max > 0 && len(k.entries) >= k.max {
			k.evictOneLocked()
		}
		e = &keyedEntry[T]{c: New(func(ctx context.Context) (T, time.Time, error) { return k.fetch(ctx, key) }, k.opts...)}
		k.entries[key] = e
	}
	e.pins++
	return e
}

func (k *Keyed[K, T]) unpin(e *keyedEntry[T]) {
	k.mu.Lock()
	e.pins--
	k.mu.Unlock()
}

// evictOneLocked drops one unpinned entry of the lowest eviction class,
// chosen at random within the class. Random rather than LRU: with a few
// more hot keys than the cap, LRU evicts exactly the key needed next
// and every Get misses; random keeps most of them. If every entry is
// pinned or fetching, nothing is dropped and the cache briefly exceeds
// max.
func (k *Keyed[K, T]) evictOneLocked() {
	var (
		victim    K
		bestClass = evictNever
		seen      int // candidates in bestClass so far (reservoir sampling)
	)
	for key, e := range k.entries {
		if e.pins > 0 {
			continue
		}
		class := e.c.evictClass()
		if class == evictNever {
			continue
		}
		switch {
		case class > bestClass:
			continue
		case class < bestClass:
			bestClass, seen = class, 0
		}
		seen++
		if rand.IntN(seen) == 0 { //nolint:gosec // eviction choice, not security
			victim = key
		}
	}
	if seen > 0 {
		delete(k.entries, victim)
	}
}
