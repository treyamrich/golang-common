package tokencache_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treyamrich/golang-common/tokencache"
)

func TestKeyed_PerKeyCaching(t *testing.T) {
	t.Parallel()
	clk := newClock()
	var mu sync.Mutex
	calls := map[string]int{}
	k := tokencache.NewKeyed(func(_ context.Context, key string) (string, time.Time, error) {
		mu.Lock()
		calls[key]++
		n := calls[key]
		mu.Unlock()
		return fmt.Sprintf("%s-%d", key, n), clk.Now().Add(time.Hour), nil
	}, tokencache.WithClock(clk.Now))

	for _, key := range []string{"a", "b", "a", "b", "a"} {
		v, err := k.Get(t.Context(), key)
		if err != nil || v != key+"-1" {
			t.Fatalf("Get(%s) = %q, %v", key, v, err)
		}
	}
	k.Invalidate("a")
	k.Invalidate("missing") // no-op
	if v, _ := k.Get(t.Context(), "a"); v != "a-2" {
		t.Fatalf("a after Invalidate = %q", v)
	}
	if v, _ := k.Get(t.Context(), "b"); v != "b-1" {
		t.Fatalf("b must be untouched by Invalidate(a), got %q", v)
	}
	if k.Len() != 2 {
		t.Fatalf("Len = %d", k.Len())
	}
}

func TestKeyed_ConcurrentSameKeyShareFetch(t *testing.T) {
	t.Parallel()
	clk := newClock()
	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	k := tokencache.NewKeyed(func(_ context.Context, key string) (string, time.Time, error) {
		calls.Add(1)
		started <- struct{}{}
		<-release
		return key, clk.Now().Add(time.Hour), nil
	}, tokencache.WithClock(clk.Now))

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if v, err := k.Get(t.Context(), "k"); err != nil || v != "k" {
				t.Errorf("Get = %q, %v", v, err)
			}
		})
	}
	<-started
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("fetches = %d, want 1", calls.Load())
	}
}

func TestKeyed_EvictsOneEntryExpiredFirst(t *testing.T) {
	t.Parallel()
	clk := newClock()
	var fetches sync.Map // key -> *atomic.Int32
	count := func(key int) int32 {
		v, _ := fetches.LoadOrStore(key, new(atomic.Int32))
		return v.(*atomic.Int32).Load()
	}
	k := tokencache.NewKeyed(func(_ context.Context, key int) (int, time.Time, error) {
		v, _ := fetches.LoadOrStore(key, new(atomic.Int32))
		v.(*atomic.Int32).Add(1)
		ttl := time.Hour
		if key == 1 {
			ttl = time.Minute // key 1 expires soon
		}
		return key, clk.Now().Add(ttl), nil
	}, tokencache.WithClock(clk.Now), tokencache.WithMaxEntries(4), tokencache.WithSkew(0))

	for i := range 4 {
		if _, err := k.Get(t.Context(), i); err != nil {
			t.Fatal(err)
		}
	}
	clk.Advance(2 * time.Minute) // key 1 expired; the others live
	if _, err := k.Get(t.Context(), 10); err != nil {
		t.Fatal(err)
	}
	if got := k.Len(); got != 4 {
		t.Fatalf("Len = %d, want 4 (one evicted, one added)", got)
	}
	for _, key := range []int{0, 2, 3} {
		if _, err := k.Get(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		if count(key) != 1 {
			t.Fatalf("key %d refetched (%d); only the expired key should be evicted", key, count(key))
		}
	}
}

// overCap runs pattern through a Keyed of capacity capN and returns
// the fetch count, checking the cap holds throughout.
func overCap(t *testing.T, capN int, pattern []int) int {
	t.Helper()
	var fetches atomic.Int32
	k := tokencache.NewKeyed(func(_ context.Context, key int) (int, time.Time, error) {
		fetches.Add(1)
		return key, time.Now().Add(time.Hour), nil
	}, tokencache.WithMaxEntries(capN))
	for _, key := range pattern {
		if _, err := k.Get(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		if k.Len() > capN {
			t.Fatalf("Len = %d > cap %d", k.Len(), capN)
		}
	}
	if k.Len() != capN {
		t.Fatalf("Len = %d, want %d (one eviction per new key, not all)", k.Len(), capN)
	}
	return int(fetches.Load())
}

func TestKeyed_StrictRoundRobinOverCapKeepsHits(t *testing.T) {
	t.Parallel()
	// Cap N, N+1 keys in strict rotation. Dropping every idle entry, or
	// LRU, makes every Get a fetch; random single eviction hits ~60%.
	const capN, gets = 4, 1000
	pattern := make([]int, gets)
	for i := range pattern {
		pattern[i] = i % (capN + 1)
	}
	if f := overCap(t, capN, pattern); f > gets*6/10 {
		t.Fatalf("%d fetches for %d Gets; want a high hit rate", f, gets)
	}
}

func TestKeyed_HotKeysSurviveAColdKey(t *testing.T) {
	t.Parallel()
	// N hot keys at the cap plus an occasional cold one.
	const capN = 4
	var pattern []int
	for round := range 250 {
		pattern = append(pattern, 0, 1, 2, 3)
		if round%5 == 0 {
			pattern = append(pattern, capN)
		}
	}
	if f := overCap(t, capN, pattern); f > len(pattern)*35/100 {
		t.Fatalf("%d fetches for %d Gets; want a high hit rate", f, len(pattern))
	}
}

func TestKeyed_EvictionPrefersEmptyOverBackoff(t *testing.T) {
	t.Parallel()
	clk := newClock()
	var failing atomic.Int32
	k := tokencache.NewKeyed(func(_ context.Context, key int) (int, time.Time, error) {
		switch key {
		case 0: // errors, held in backoff
			failing.Add(1)
			return 0, time.Time{}, errors.New("upstream down")
		case 1: // expires at once: nothing usable cached
			return 1, time.Time{}, nil
		}
		return key, clk.Now().Add(time.Hour), nil
	}, tokencache.WithClock(clk.Now), tokencache.WithMaxEntries(2), tokencache.WithErrorBackoff(time.Minute))

	_, _ = k.Get(t.Context(), 0)
	_, _ = k.Get(t.Context(), 1)
	_, _ = k.Get(t.Context(), 2) // evicts 1 (empty), not 0 (backoff)
	if _, err := k.Get(t.Context(), 0); err == nil {
		t.Fatal("want backoff error")
	}
	if failing.Load() != 1 {
		t.Fatalf("failing fetches = %d, want 1: the backoff entry was evicted", failing.Load())
	}
}

func TestKeyed_PinnedEntryNotEvicted(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var slowFetches atomic.Int32
	k := tokencache.NewKeyed(func(_ context.Context, key int) (int, time.Time, error) {
		if key == 0 {
			slowFetches.Add(1)
			started <- struct{}{}
			<-release
		}
		return key, time.Now().Add(time.Hour), nil
	}, tokencache.WithMaxEntries(1))

	done := make(chan struct{})
	go func() {
		defer close(done)
		if v, err := k.Get(t.Context(), 0); err != nil || v != 0 {
			t.Errorf("Get(0) = %d, %v", v, err)
		}
	}()
	<-started
	// Key 0 is in use; adding key 1 must not evict it, so the cache
	// briefly exceeds its cap.
	if _, err := k.Get(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if k.Len() != 2 {
		t.Fatalf("Len = %d, want 2 (pinned entry kept)", k.Len())
	}
	close(release)
	<-done
	if _, err := k.Get(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	if slowFetches.Load() != 1 {
		t.Fatalf("key 0 fetched %d times; its in-flight result was lost", slowFetches.Load())
	}
}

func TestKeyed_MaxEntriesBounded(t *testing.T) {
	t.Parallel()
	k := tokencache.NewKeyed(func(_ context.Context, key int) (int, time.Time, error) {
		return key, time.Now().Add(time.Hour), nil
	}, tokencache.WithMaxEntries(8))
	for i := range 100 {
		if _, err := k.Get(t.Context(), i); err != nil {
			t.Fatal(err)
		}
		if k.Len() > 8 {
			t.Fatalf("Len = %d after %d keys, want <= 8", k.Len(), i+1)
		}
	}
}

func TestKeyed_ConcurrentStress(t *testing.T) {
	t.Parallel()
	clk := newClock()
	k := tokencache.NewKeyed(func(_ context.Context, key int) (int, time.Time, error) {
		return key, clk.Now().Add(time.Minute), nil
	}, tokencache.WithClock(clk.Now), tokencache.WithMaxEntries(16))
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			for j := range 300 {
				key := (i * j) % 40
				switch j % 50 {
				case 0:
					k.Invalidate(key)
				case 1:
					clk.Advance(10 * time.Second)
				default:
					if v, err := k.Get(t.Context(), key); err != nil || v != key {
						t.Errorf("Get(%d) = %d, %v", key, v, err)
						return
					}
				}
			}
		})
	}
	wg.Wait()
}
