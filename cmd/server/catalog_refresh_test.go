package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type fakeCatalogRefresher struct {
	catalogCalls atomic.Int32
	ratesCalls   atomic.Int32
	catalogErr   error
	failCatalog  int32
	ratesErr     error
	blockCatalog bool
}

func (f *fakeCatalogRefresher) RefreshCatalog(ctx context.Context) ([]string, error) {
	n := f.catalogCalls.Add(1)
	if f.blockCatalog {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if n <= f.failCatalog {
		return nil, errors.New("throttled")
	}
	return []string{"t9g.medium"}, f.catalogErr
}

func (f *fakeCatalogRefresher) RefreshRates(context.Context) (int, error) {
	f.ratesCalls.Add(1)
	return 3, f.ratesErr
}

func (f *fakeCatalogRefresher) CatalogSize() int { return 42 }

func TestRefreshCatalogAtStartupIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeCatalogRefresher{blockCatalog: true}
		start := time.Now()

		if refreshCatalogAtStartup(context.Background(), f) {
			t.Error("a timed-out startup refresh reported success")
		}

		if got := time.Since(start); got != catalogStartupTimeout {
			t.Errorf("startup refresh took %v, want the %v bound", got, catalogStartupTimeout)
		}
		if f.catalogCalls.Load() != 1 || f.ratesCalls.Load() != 0 {
			t.Errorf("calls catalog=%d rates=%d, want 1 and 0", f.catalogCalls.Load(), f.ratesCalls.Load())
		}
	})
}

func TestRefreshCatalogAtStartupContinuesOnError(t *testing.T) {
	f := &fakeCatalogRefresher{catalogErr: errors.New("access denied")}
	if refreshCatalogAtStartup(context.Background(), f) {
		t.Error("a failed startup refresh reported success")
	}
	if f.catalogCalls.Load() != 1 {
		t.Errorf("catalog calls = %d, want 1", f.catalogCalls.Load())
	}
	if !refreshCatalogAtStartup(context.Background(), &fakeCatalogRefresher{}) {
		t.Error("a successful startup refresh reported failure")
	}
}

func TestCatalogRefreshLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeCatalogRefresher{ratesErr: errors.New("throttled")}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			runCatalogRefreshLoop(ctx, f, true)
			close(done)
		}()

		synctest.Wait()
		if f.ratesCalls.Load() != 1 || f.catalogCalls.Load() != 0 {
			t.Fatalf("at start: catalog=%d rates=%d, want 0 and 1", f.catalogCalls.Load(), f.ratesCalls.Load())
		}

		time.Sleep(catalogRetryInterval)
		synctest.Wait()
		if f.catalogCalls.Load() != 0 {
			t.Fatal("a healthy start retried the catalog refresh")
		}

		time.Sleep(catalogRefreshInterval - catalogRetryInterval - time.Second)
		synctest.Wait()
		if f.catalogCalls.Load() != 0 {
			t.Fatal("catalog refreshed before the interval elapsed")
		}

		time.Sleep(time.Second)
		synctest.Wait()
		if f.catalogCalls.Load() != 1 || f.ratesCalls.Load() != 2 {
			t.Fatalf("after one interval: catalog=%d rates=%d, want 1 and 2", f.catalogCalls.Load(), f.ratesCalls.Load())
		}

		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("loop did not exit on cancel")
		}
	})
}

func startCatalogLoop(t *testing.T, f *fakeCatalogRefresher, catalogOK bool) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runCatalogRefreshLoop(ctx, f, catalogOK)
		close(done)
	}()
	return func() {
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("loop did not exit on cancel")
		}
	}
}

func expectCalls(t *testing.T, f *fakeCatalogRefresher, when string, catalog, rates int32) {
	t.Helper()
	synctest.Wait()
	if got, gotRates := f.catalogCalls.Load(), f.ratesCalls.Load(); got != catalog || gotRates != rates {
		t.Fatalf("%s: catalog=%d rates=%d, want %d and %d", when, got, gotRates, catalog, rates)
	}
}

func TestCatalogRefreshLoopRetriesFailedStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeCatalogRefresher{}
		stop := startCatalogLoop(t, f, false)

		expectCalls(t, f, "at start", 0, 1)
		time.Sleep(catalogRetryInterval - time.Second)
		expectCalls(t, f, "before the retry interval", 0, 1)
		time.Sleep(time.Second)
		expectCalls(t, f, "after the retry interval", 1, 2)
		time.Sleep(catalogRefreshInterval - time.Second)
		expectCalls(t, f, "before the next scheduled refresh", 1, 2)
		time.Sleep(time.Second)
		expectCalls(t, f, "24h after the successful retry", 2, 3)

		stop()
	})
}

func TestCatalogRefreshLoopRetriesFailedTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeCatalogRefresher{failCatalog: 2}
		stop := startCatalogLoop(t, f, true)

		time.Sleep(catalogRefreshInterval)
		expectCalls(t, f, "failed scheduled refresh", 1, 2)
		time.Sleep(catalogRetryInterval)
		expectCalls(t, f, "failed retry", 2, 2)
		time.Sleep(catalogRetryInterval)
		expectCalls(t, f, "successful retry", 3, 3)
		time.Sleep(catalogRetryInterval)
		expectCalls(t, f, "after recovery", 3, 3)
		time.Sleep(catalogRefreshInterval - catalogRetryInterval)
		expectCalls(t, f, "next scheduled refresh", 4, 4)

		stop()
	})
}
