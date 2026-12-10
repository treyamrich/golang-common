package tokencache_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/treyamrich/golang-common/tokencache"
)

// clock is a settable time source safe for concurrent reads.
type clock struct{ ns atomic.Int64 }

func newClock() *clock {
	c := &clock{}
	c.ns.Store(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).UnixNano())
	return c
}
func (c *clock) Now() time.Time          { return time.Unix(0, c.ns.Load()).UTC() }
func (c *clock) Advance(d time.Duration) { c.ns.Add(int64(d)) }

// counter returns a fetch that yields "v<n>" valid for ttl from clk.
func counter(clk *clock, ttl time.Duration, n *atomic.Int32) tokencache.Fetch[string] {
	return func(context.Context) (string, time.Time, error) {
		i := n.Add(1)
		return fmt.Sprintf("v%d", i), clk.Now().Add(ttl), nil
	}
}

func mustGet[T any](t *testing.T, c *tokencache.Cache[T]) T {
	t.Helper()
	v, err := c.Get(t.Context())
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return v
}

func TestCache_ReusesUntilSkew(t *testing.T) {
	t.Parallel()
	clk := newClock()
	var n atomic.Int32
	c := tokencache.New(counter(clk, time.Hour, &n), tokencache.WithClock(clk.Now), tokencache.WithSkew(time.Minute))

	for range 3 {
		if v := mustGet(t, c); v != "v1" {
			t.Fatalf("got %q, want v1", v)
		}
	}
	clk.Advance(time.Hour - time.Minute - time.Second) // just outside skew
	if v := mustGet(t, c); v != "v1" {
		t.Fatalf("got %q before skew window, want v1", v)
	}
	clk.Advance(time.Second) // exactly expiry-skew: stale
	if v := mustGet(t, c); v != "v2" {
		t.Fatalf("got %q inside skew window, want v2", v)
	}
	if n.Load() != 2 {
		t.Fatalf("fetches = %d, want 2", n.Load())
	}
}

func TestCache_DefaultSkew(t *testing.T) {
	t.Parallel()
	clk := newClock()
	var n atomic.Int32
	c := tokencache.New(counter(clk, time.Minute, &n), tokencache.WithClock(clk.Now))
	mustGet(t, c)
	clk.Advance(time.Minute - tokencache.DefaultSkew)
	if v := mustGet(t, c); v != "v2" {
		t.Fatalf("got %q, want refetch at expiry-DefaultSkew", v)
	}
}

func TestCache_NotCachedWhenNoOrShortExpiry(t *testing.T) {
	t.Parallel()
	for name, ttl := range map[string]time.Duration{
		"zero expiry":  0,
		"inside skew":  10 * time.Second,
		"already past": -time.Minute,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			clk := newClock()
			var n atomic.Int32
			c := tokencache.New(func(context.Context) (string, time.Time, error) {
				n.Add(1)
				if ttl == 0 {
					return "x", time.Time{}, nil
				}
				return "x", clk.Now().Add(ttl), nil
			}, tokencache.WithClock(clk.Now))
			for range 3 {
				if v := mustGet(t, c); v != "x" {
					t.Fatalf("got %q; a use-once value is still returned", v)
				}
			}
			if n.Load() != 3 {
				t.Fatalf("fetches = %d, want 3 (never cached)", n.Load())
			}
		})
	}
}

func TestCache_ErrorsNotCachedByDefault(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	var n atomic.Int32
	c := tokencache.New(func(context.Context) (string, time.Time, error) {
		n.Add(1)
		return "", time.Time{}, boom
	})
	for range 3 {
		if _, err := c.Get(t.Context()); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
	}
	if n.Load() != 3 {
		t.Fatalf("fetches = %d, want 3", n.Load())
	}
}

func TestCache_ErrorBackoff(t *testing.T) {
	t.Parallel()
	clk := newClock()
	boom := errors.New("boom")
	var n atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	c := tokencache.New(func(context.Context) (string, time.Time, error) {
		n.Add(1)
		if fail.Load() {
			return "", time.Time{}, boom
		}
		return "ok", clk.Now().Add(time.Hour), nil
	}, tokencache.WithClock(clk.Now), tokencache.WithErrorBackoff(5*time.Second))

	for range 3 {
		if _, err := c.Get(t.Context()); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
	}
	if n.Load() != 1 {
		t.Fatalf("fetches during backoff = %d, want 1", n.Load())
	}
	fail.Store(false)
	clk.Advance(5 * time.Second)
	if v := mustGet(t, c); v != "ok" {
		t.Fatalf("after backoff got %q", v)
	}
	if n.Load() != 2 {
		t.Fatalf("fetches = %d, want 2", n.Load())
	}
}

func TestCache_InvalidateClearsErrorBackoff(t *testing.T) {
	t.Parallel()
	var n atomic.Int32
	c := tokencache.New(func(context.Context) (string, time.Time, error) {
		if n.Add(1) == 1 {
			return "", time.Time{}, errors.New("boom")
		}
		return "ok", time.Now().Add(time.Hour), nil
	}, tokencache.WithErrorBackoff(time.Hour))
	if _, err := c.Get(t.Context()); err == nil {
		t.Fatal("want error")
	}
	c.Invalidate()
	if v := mustGet(t, c); v != "ok" {
		t.Fatalf("got %q", v)
	}
}

func TestCache_Invalidate(t *testing.T) {
	t.Parallel()
	clk := newClock()
	var n atomic.Int32
	c := tokencache.New(counter(clk, time.Hour, &n), tokencache.WithClock(clk.Now))
	mustGet(t, c)
	c.Invalidate()
	if v := mustGet(t, c); v != "v2" {
		t.Fatalf("got %q after Invalidate, want v2", v)
	}
	c.Invalidate()
	c.Invalidate() // idempotent
	if v := mustGet(t, c); v != "v3" {
		t.Fatalf("got %q, want v3", v)
	}
}

// gated is a fetch that blocks until release is closed, counting calls.
type gated struct {
	calls   atomic.Int32
	started chan struct{} // receives once per call
	release chan struct{}
	ctxErr  atomic.Value // error seen on the fetch ctx after release
	clk     *clock
}

func newGated(clk *clock) *gated {
	return &gated{started: make(chan struct{}, 16), release: make(chan struct{}), clk: clk}
}

func (g *gated) fetch(ctx context.Context) (string, time.Time, error) {
	i := g.calls.Add(1)
	g.started <- struct{}{}
	<-g.release
	if err := ctx.Err(); err != nil {
		g.ctxErr.Store(err)
		return "", time.Time{}, err
	}
	return fmt.Sprintf("v%d", i), g.clk.Now().Add(time.Hour), nil
}

func TestCache_ConcurrentCallersShareOneFetch(t *testing.T) {
	t.Parallel()
	clk := newClock()
	g := newGated(clk)
	c := tokencache.New(g.fetch, tokencache.WithClock(clk.Now))

	const callers = 50
	var wg sync.WaitGroup
	results := make(chan string, callers)
	for range callers {
		wg.Go(func() {
			v, err := c.Get(t.Context())
			if err != nil {
				t.Errorf("Get: %v", err)
			}
			results <- v
		})
	}
	<-g.started
	close(g.release)
	wg.Wait()
	close(results)
	for v := range results {
		if v != "v1" {
			t.Fatalf("caller got %q, want v1", v)
		}
	}
	if got := g.calls.Load(); got != 1 {
		t.Fatalf("fetches = %d, want 1", got)
	}
}

func TestCache_ReadersNotBlockedByRefresh(t *testing.T) {
	t.Parallel()
	// A Keyed cache: one key mid-fetch must not block another key's reads.
	clk := newClock()
	slow := make(chan struct{})
	started := make(chan struct{}, 1)
	k := tokencache.NewKeyed(func(_ context.Context, key string) (string, time.Time, error) {
		if key == "slow" {
			started <- struct{}{}
			<-slow
		}
		return key, clk.Now().Add(time.Hour), nil
	}, tokencache.WithClock(clk.Now))
	defer close(slow)

	if v, err := k.Get(t.Context(), "fast"); err != nil || v != "fast" {
		t.Fatalf("fast: %q %v", v, err)
	}
	go func() { _, _ = k.Get(context.WithoutCancel(t.Context()), "slow") }()
	<-started

	done := make(chan struct{})
	go func() {
		defer close(done)
		if v, err := k.Get(t.Context(), "fast"); err != nil || v != "fast" {
			t.Errorf("fast during slow fetch: %q %v", v, err)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a cached read waited on another key's fetch")
	}
}

func TestCache_CallerCancelDoesNotFailOthers(t *testing.T) {
	t.Parallel()
	clk := newClock()
	g := newGated(clk)
	c := tokencache.New(g.fetch, tokencache.WithClock(clk.Now))

	// The first caller starts the fetch, then gives up.
	ctx1, cancel1 := context.WithCancel(t.Context())
	err1 := make(chan error, 1)
	go func() {
		_, err := c.Get(ctx1)
		err1 <- err
	}()
	<-g.started

	// A second caller joins the same fetch.
	res2 := make(chan string, 1)
	go func() {
		v, err := c.Get(t.Context())
		if err != nil {
			t.Errorf("second caller: %v", err)
		}
		res2 <- v
	}()

	cancel1()
	if err := <-err1; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller err = %v, want context.Canceled", err)
	}
	close(g.release)
	if v := <-res2; v != "v1" {
		t.Fatalf("second caller got %q, want v1", v)
	}
	if err, _ := g.ctxErr.Load().(error); err != nil {
		t.Fatalf("fetch ctx was cancelled by the first caller: %v", err)
	}
	// And the result was cached for later callers.
	if v := mustGet(t, c); v != "v1" || g.calls.Load() != 1 {
		t.Fatalf("got %q after %d fetches, want cached v1", v, g.calls.Load())
	}
}

func TestCache_FetchKeepsCallerValues(t *testing.T) {
	t.Parallel()
	type ctxKey struct{}
	var seen atomic.Value
	c := tokencache.New(func(ctx context.Context) (string, time.Time, error) {
		seen.Store(ctx.Value(ctxKey{}))
		if _, ok := ctx.Deadline(); !ok {
			t.Error("fetch ctx has no deadline; want DefaultFetchTimeout")
		}
		return "x", time.Now().Add(time.Hour), nil
	})
	if _, err := c.Get(context.WithValue(t.Context(), ctxKey{}, "cxid-1")); err != nil {
		t.Fatal(err)
	}
	if seen.Load() != "cxid-1" {
		t.Fatalf("fetch ctx value = %v, want the caller's (logs/traces)", seen.Load())
	}
}

func TestCache_FetchTimeout(t *testing.T) {
	t.Parallel()
	c := tokencache.New(func(ctx context.Context) (string, time.Time, error) {
		<-ctx.Done()
		return "", time.Time{}, ctx.Err()
	}, tokencache.WithFetchTimeout(10*time.Millisecond))
	if _, err := c.Get(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
}

func TestCache_NonPositiveFetchTimeoutMeansDefault(t *testing.T) {
	t.Parallel()
	for _, d := range []time.Duration{0, -time.Second} {
		start := time.Now()
		c := tokencache.New(func(ctx context.Context) (string, time.Time, error) {
			dl, ok := ctx.Deadline()
			if !ok {
				t.Errorf("WithFetchTimeout(%v): fetch ctx has no deadline", d)
			} else if got := dl.Sub(start); got < tokencache.DefaultFetchTimeout-time.Second || got > tokencache.DefaultFetchTimeout+time.Second {
				t.Errorf("WithFetchTimeout(%v): deadline in %v, want ~DefaultFetchTimeout", d, got)
			}
			return "x", time.Time{}, nil
		}, tokencache.WithFetchTimeout(d))
		if _, err := c.Get(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCache_InvalidateDuringFetch(t *testing.T) {
	t.Parallel()
	clk := newClock()
	g := newGated(clk)
	c := tokencache.New(g.fetch, tokencache.WithClock(clk.Now))

	res := make(chan string, 1)
	go func() {
		v, _ := c.Get(t.Context())
		res <- v
	}()
	<-g.started
	c.Invalidate() // e.g. a 401 on a token fetched before this fetch began

	// The next caller must not join the pre-invalidation fetch.
	res2 := make(chan string, 1)
	go func() {
		v, _ := c.Get(t.Context())
		res2 <- v
	}()
	<-g.started
	close(g.release)

	if v := <-res; v != "v1" {
		t.Fatalf("waiter of the old fetch got %q, want v1", v)
	}
	if v := <-res2; v != "v2" {
		t.Fatalf("post-invalidate caller got %q, want v2", v)
	}
	if v := mustGet(t, c); v != "v2" {
		t.Fatalf("cached %q, want v2 (the old fetch's result is not cached)", v)
	}
}

func TestCache_PanicIsAnError(t *testing.T) {
	t.Parallel()
	var n atomic.Int32
	c := tokencache.New(func(context.Context) (string, time.Time, error) {
		if n.Add(1) == 1 {
			panic("kaboom")
		}
		return "ok", time.Now().Add(time.Hour), nil
	})
	if _, err := c.Get(t.Context()); !errors.Is(err, tokencache.ErrFetchPanicked) {
		t.Fatalf("err = %v, want ErrFetchPanicked", err)
	}
	if v := mustGet(t, c); v != "ok" {
		t.Fatalf("after panic got %q", v)
	}
}

func TestCache_PanicErrorCarriesStack(t *testing.T) {
	t.Parallel()
	c := tokencache.New(func(context.Context) (string, time.Time, error) { panic("kaboom") })
	_, err := c.Get(t.Context())
	if err == nil || !strings.Contains(err.Error(), "kaboom") || !strings.Contains(err.Error(), "goroutine") {
		t.Fatalf("err = %v, want panic value and stack", err)
	}
}

func TestCache_GoexitIsAnError(t *testing.T) {
	t.Parallel()
	var n atomic.Int32
	c := tokencache.New(func(context.Context) (string, time.Time, error) {
		if n.Add(1) == 1 {
			runtime.Goexit()
		}
		return "ok", time.Now().Add(time.Hour), nil
	})
	if v, err := c.Get(t.Context()); !errors.Is(err, tokencache.ErrFetchPanicked) {
		t.Fatalf("Get = %q, %v; want ErrFetchPanicked, not a zero value with nil error", v, err)
	}
	if v := mustGet(t, c); v != "ok" {
		t.Fatalf("after Goexit got %q", v)
	}
}

func TestCache_ConcurrentStress(t *testing.T) {
	t.Parallel()
	// Readers, invalidators and clock movement at once; run with -race.
	clk := newClock()
	var n atomic.Int32
	c := tokencache.New(counter(clk, time.Minute, &n), tokencache.WithClock(clk.Now), tokencache.WithSkew(time.Second))
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			for j := range 200 {
				switch {
				case i == 0 && j%10 == 0:
					c.Invalidate()
				case i == 1 && j%20 == 0:
					clk.Advance(30 * time.Second)
				default:
					if v, err := c.Get(t.Context()); err != nil || v == "" {
						t.Errorf("Get: %q %v", v, err)
						return
					}
				}
			}
		})
	}
	wg.Wait()
	if n.Load() == 0 {
		t.Fatal("no fetches")
	}
}
