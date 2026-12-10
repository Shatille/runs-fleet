package cost

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shavakan/runs-fleet/pkg/fleet"
)

type fakeOnDemand struct {
	mu     sync.Mutex
	prices map[string]float64
	fail   map[string]bool
	calls  []string
	onCall func(n int)
}

func (f *fakeOnDemand) FetchOnDemand(_ context.Context, instanceType string) (float64, error) {
	f.mu.Lock()
	f.calls = append(f.calls, instanceType)
	n := len(f.calls)
	f.mu.Unlock()
	if f.onCall != nil {
		f.onCall(n)
	}
	if f.fail["*"] || f.fail[instanceType] {
		return 0, errors.New("throttled")
	}
	if p, ok := f.prices[instanceType]; ok {
		return p, nil
	}
	return 0.1, nil
}

func swapRatesForTest(t *testing.T) {
	t.Helper()
	prevTable := activeRates.Load()
	prevPause := rateRefreshPause
	rateRefreshPause = 0
	t.Cleanup(func() {
		activeRates.Store(prevTable)
		rateRefreshPause = prevPause
	})
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestSeedBurstableRatesAreTokyo(t *testing.T) {
	want := map[string]float64{
		"t4g.nano": 0.0054, "t4g.micro": 0.0108, "t4g.small": 0.0216, "t4g.medium": 0.0432,
		"t4g.large": 0.0864, "t4g.xlarge": 0.1728, "t4g.2xlarge": 0.3456,
	}
	for typ, w := range want {
		if got := seedBurstablePricing[typ]; !near(got, w) {
			t.Errorf("seed %s = %v, want Tokyo rate %v", typ, got, w)
		}
	}
}

func TestRefreshRatesDerivesPerVCPUFromRepresentative(t *testing.T) {
	swapRatesForTest(t)
	f := &fakeOnDemand{prices: map[string]float64{
		"c7g.xlarge": 0.1819,
		"c8a.xlarge": 0.27132,
		"t4g.medium": 0.0432,
		"t3.nano":    0.0068,
	}}

	updated, err := RefreshRates(context.Background(), f)
	if err != nil {
		t.Fatalf("RefreshRates() error = %v", err)
	}
	if updated != len(f.calls) {
		t.Errorf("updated = %d, want %d (every lookup succeeded)", updated, len(f.calls))
	}
	for _, typ := range f.calls {
		if typ == "c8a.medium" || typ == "c7g.medium" {
			t.Errorf("priced %s; the .xlarge is the representative", typ)
		}
	}
	if got := GetInstancePrice("c7g.2xlarge"); !near(got, 0.1819/4*8) {
		t.Errorf("GetInstancePrice(c7g.2xlarge) = %v, want %v", got, 0.1819/4*8)
	}
	if got := GetInstancePrice("c8a.large"); !near(got, 0.27132/2) {
		t.Errorf("GetInstancePrice(c8a.large) = %v, want %v", got, 0.27132/2)
	}
	if got := GetInstancePrice("t4g.medium"); !near(got, 0.0432) {
		t.Errorf("GetInstancePrice(t4g.medium) = %v, want 0.0432", got)
	}
	called := strings.Join(f.calls, ",")
	if !strings.Contains(called, "t3.nano") {
		t.Error("a burstable type already in the table but outside the catalog was not refreshed")
	}
}

func TestRefreshRatesUsesSmallestWhenNoXlarge(t *testing.T) {
	got := representative([]fleet.InstanceSpec{
		{Type: "c9z.2xlarge", CPU: 8}, {Type: "c9z.large", CPU: 2}, {Type: "c9z.4xlarge", CPU: 16},
	})
	if got.Type != "c9z.large" {
		t.Errorf("representative = %s, want c9z.large", got.Type)
	}
}

func TestRefreshRatesKeepsPreviousOnFailure(t *testing.T) {
	swapRatesForTest(t)
	before := GetInstancePrice("c8g.2xlarge")
	f := &fakeOnDemand{fail: map[string]bool{"c8g.xlarge": true}, prices: map[string]float64{"c7g.xlarge": 0.2}}

	updated, err := RefreshRates(context.Background(), f)
	if err != nil {
		t.Fatalf("RefreshRates() error = %v", err)
	}
	if updated != len(f.calls)-1 {
		t.Errorf("updated = %d, want %d", updated, len(f.calls)-1)
	}
	if got := GetInstancePrice("c8g.2xlarge"); !near(got, before) {
		t.Errorf("c8g rate changed after a failed lookup: %v -> %v", before, got)
	}
	if got := GetInstancePrice("c7g.xlarge"); !near(got, 0.2) {
		t.Errorf("c7g.xlarge = %v, want 0.2", got)
	}
}

func TestRefreshRatesAllFailedIsError(t *testing.T) {
	swapRatesForTest(t)
	table := activeRates.Load()

	_, err := RefreshRates(context.Background(), &fakeOnDemand{fail: map[string]bool{"*": true}})
	if err == nil {
		t.Fatal("RefreshRates() error = nil, want error when every lookup failed")
	}
	if activeRates.Load() != table {
		t.Error("an all-failed refresh replaced the rate table")
	}
}

func TestRefreshRatesStopsOnCancel(t *testing.T) {
	swapRatesForTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	f := &fakeOnDemand{onCall: func(n int) {
		if n == 3 {
			cancel()
		}
	}}

	_, err := RefreshRates(ctx, f)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("RefreshRates() error = %v, want context.Canceled", err)
	}
	if len(f.calls) != 3 {
		t.Errorf("lookups after cancel: %d calls, want 3", len(f.calls))
	}
}

func TestRefreshRatesPausesBetweenCalls(t *testing.T) {
	swapRatesForTest(t)
	rateRefreshPause = time.Millisecond
	f := &fakeOnDemand{}
	start := time.Now()
	if _, err := RefreshRates(context.Background(), f); err != nil {
		t.Fatalf("RefreshRates() error = %v", err)
	}
	if elapsed, floor := time.Since(start), time.Duration(len(f.calls)-1)*time.Millisecond; elapsed < floor {
		t.Errorf("elapsed %v, want at least %v of pauses", elapsed, floor)
	}
}
