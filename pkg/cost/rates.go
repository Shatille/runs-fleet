package cost

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Shavakan/runs-fleet/pkg/fleet"
	"github.com/Shavakan/runs-fleet/pkg/logging"
)

type rateTable struct {
	familyVCPU map[string]float64
	burstable  map[string]float64
}

var activeRates atomic.Pointer[rateTable]

// rateRefreshPause spaces Pricing API calls to stay under its throttle.
var rateRefreshPause = 200 * time.Millisecond

func init() {
	activeRates.Store(&rateTable{
		familyVCPU: maps.Clone(seedFamilyVCPUHourly),
		burstable:  maps.Clone(seedBurstablePricing),
	})
}

// OnDemandFetcher returns the live on-demand hourly price of one instance type.
type OnDemandFetcher interface {
	FetchOnDemand(ctx context.Context, instanceType string) (float64, error)
}

// RefreshRates reprices the fallback rate table from the Pricing API: one
// representative size per non-burstable catalog family (stored per vCPU) and
// every burstable type. A failed lookup keeps that entry's previous value. It
// returns how many entries were refreshed, and an error only when every lookup
// failed or ctx ended the refresh early.
func RefreshRates(ctx context.Context, f OnDemandFetcher) (int, error) {
	prev := activeRates.Load()
	next := &rateTable{familyVCPU: maps.Clone(prev.familyVCPU), burstable: maps.Clone(prev.burstable)}

	byFamily := map[string][]fleet.InstanceSpec{}
	burstable := map[string]bool{}
	for t := range prev.burstable {
		burstable[t] = true
	}
	for _, s := range fleet.Catalog() {
		if fleet.IsBurstableFamily(s.Family) {
			burstable[s.Type] = true
			continue
		}
		byFamily[s.Family] = append(byFamily[s.Family], s)
	}

	type lookup struct {
		instanceType string
		store        func(price float64)
	}
	var lookups []lookup
	for _, family := range slices.Sorted(maps.Keys(byFamily)) {
		rep := representative(byFamily[family])
		if rep.CPU <= 0 {
			continue
		}
		lookups = append(lookups, lookup{rep.Type, func(p float64) { next.familyVCPU[family] = p / float64(rep.CPU) }})
	}
	for _, t := range slices.Sorted(maps.Keys(burstable)) {
		lookups = append(lookups, lookup{t, func(p float64) { next.burstable[t] = p }})
	}

	updated, failed := 0, 0
	var lastErr error
	for i, l := range lookups {
		if i > 0 && rateRefreshPause > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(rateRefreshPause):
			}
		}
		if err := ctx.Err(); err != nil {
			activeRates.Store(next)
			return updated, fmt.Errorf("rate refresh interrupted after %d of %d lookups: %w", i, len(lookups), err)
		}
		price, err := f.FetchOnDemand(ctx, l.instanceType)
		if err != nil || price <= 0 {
			failed++
			lastErr = cmp.Or(err, fmt.Errorf("non-positive price %v for %s", price, l.instanceType))
			costLog.Warn(ctx, "rate lookup failed, keeping previous rate",
				slog.String(logging.KeyInstanceType, l.instanceType),
				slog.String("error", lastErr.Error()))
			continue
		}
		l.store(price)
		updated++
	}
	if updated == 0 && failed > 0 {
		return 0, fmt.Errorf("all %d rate lookups failed: %w", failed, lastErr)
	}
	activeRates.Store(next)
	return updated, nil
}

func representative(specs []fleet.InstanceSpec) fleet.InstanceSpec {
	for _, s := range specs {
		if strings.HasSuffix(s.Type, ".xlarge") {
			return s
		}
	}
	return slices.MinFunc(specs, func(a, b fleet.InstanceSpec) int {
		return cmp.Or(cmp.Compare(a.CPU, b.CPU), cmp.Compare(a.RAM, b.RAM), cmp.Compare(a.Type, b.Type))
	})
}
