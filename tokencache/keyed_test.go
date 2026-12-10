package tokencache_test

import (
	"context"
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

func TestKeyed_MaxEntriesEvictsExpiredFirst(t *testing.T) {
	t.Parallel()
	clk := newClock()
	k := tokencache.NewKeyed(func(_ context.Context, key int) (int, time.Time, error) {
		ttl := time.Hour
		if key%2 == 1 {
			ttl = time.Minute // odd keys expire soon
		}
		return key, clk.Now().Add(ttl), nil
	}, tokencache.WithClock(clk.Now), tokencache.WithMaxEntries(4), tokencache.WithSkew(0))

	for i := range 4 {
		if _, err := k.Get(t.Context(), i); err != nil {
			t.Fatal(err)
		}
	}
	clk.Advance(2 * time.Minute) // odd keys now expired
	if _, err := k.Get(t.Context(), 10); err != nil {
		t.Fatal(err)
	}
	if got := k.Len(); got != 3 {
		t.Fatalf("Len = %d, want 3 (0, 2 kept; 1, 3 evicted; 10 added)", got)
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
