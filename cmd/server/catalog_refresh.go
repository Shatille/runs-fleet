package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Shavakan/runs-fleet/pkg/cost"
	"github.com/Shavakan/runs-fleet/pkg/fleet"
	"github.com/Shavakan/runs-fleet/pkg/logging"
)

var (
	catalogLog             = logging.WithComponent(logging.LogTypeServer, "catalog")
	catalogStartupTimeout  = 30 * time.Second
	catalogRefreshInterval = 24 * time.Hour
	catalogRetryInterval   = 5 * time.Minute
)

type catalogRefresher interface {
	RefreshCatalog(ctx context.Context) ([]string, error)
	RefreshRates(ctx context.Context) (int, error)
	CatalogSize() int
}

type liveCatalogRefresher struct {
	ec2    fleet.InstanceTypesAPI
	prices cost.OnDemandFetcher
}

func (l liveCatalogRefresher) RefreshCatalog(ctx context.Context) ([]string, error) {
	return fleet.RefreshCatalog(ctx, l.ec2)
}

func (l liveCatalogRefresher) RefreshRates(ctx context.Context) (int, error) {
	return cost.RefreshRates(ctx, l.prices)
}

func (liveCatalogRefresher) CatalogSize() int {
	return len(fleet.Catalog())
}

// refreshCatalogAtStartup runs one bounded catalog refresh before the workers
// start and reports whether it succeeded. Failure leaves the seed catalog in
// place, which launches correctly.
func refreshCatalogAtStartup(ctx context.Context, r catalogRefresher) bool {
	ctx, cancel := context.WithTimeout(ctx, catalogStartupTimeout)
	defer cancel()
	return refreshCatalogOnce(ctx, r)
}

// runCatalogRefreshLoop refreshes the fallback rates immediately (too many
// Pricing API calls to fit the startup bound), then the catalog and the rates
// every catalogRefreshInterval until ctx is done. While the last catalog
// refresh failed (catalogOK is the startup result), the catalog alone is
// retried every catalogRetryInterval; a retry that succeeds reprices too, so
// the types it found do not sit at the default rate for a day.
func runCatalogRefreshLoop(ctx context.Context, r catalogRefresher, catalogOK bool) {
	refreshRatesOnce(ctx, r)
	timer := time.NewTimer(nextCatalogRefresh(catalogOK))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			scheduled := catalogOK
			catalogOK = refreshCatalogOnce(ctx, r)
			if scheduled || catalogOK {
				refreshRatesOnce(ctx, r)
			}
			timer.Reset(nextCatalogRefresh(catalogOK))
		}
	}
}

func nextCatalogRefresh(lastOK bool) time.Duration {
	if lastOK {
		return catalogRefreshInterval
	}
	return catalogRetryInterval
}

func refreshCatalogOnce(ctx context.Context, r catalogRefresher) bool {
	added, err := r.RefreshCatalog(ctx)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return false
		}
		catalogLog.Error(ctx, "instance catalog refresh failed", slog.String("error", err.Error()))
		return false
	}
	catalogLog.Info(ctx, "instance catalog refreshed",
		slog.Int("added_count", len(added)),
		slog.Any("added", added),
		slog.Int("catalog_size", r.CatalogSize()))
	return true
}

func refreshRatesOnce(ctx context.Context, r catalogRefresher) {
	updated, err := r.RefreshRates(ctx)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return
		}
		catalogLog.Error(ctx, "fallback rate refresh failed",
			slog.Int("updated", updated),
			slog.String("error", err.Error()))
		return
	}
	catalogLog.Info(ctx, "fallback rates refreshed", slog.Int("updated", updated))
}
