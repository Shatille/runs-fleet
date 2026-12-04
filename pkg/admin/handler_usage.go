package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/Shavakan/runs-fleet/pkg/db"
)

type usageDB interface {
	GetUsageSamples(context.Context, time.Time, time.Time) ([]db.UsageSample, error)
}

// UsageHandler exposes bounded sampled history without converting missing data to zero.
type UsageHandler struct {
	db   usageDB
	auth *AuthMiddleware
}

// NewUsageHandler serves sampled fleet history behind the shared admin authentication.
func NewUsageHandler(store usageDB, auth *AuthMiddleware) *UsageHandler {
	return &UsageHandler{db: store, auth: auth}
}

// RegisterRoutes mounts the authenticated usage endpoint on the admin mux.
func (h *UsageHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/metrics/usage", h.auth.WrapFunc(h.getUsage))
}

func (h *UsageHandler) getUsage(w http.ResponseWriter, r *http.Request) {
	ranges := map[string]time.Duration{"": 24 * time.Hour, "1h": time.Hour, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour}
	window, ok := ranges[r.URL.Query().Get("range")]
	if !ok {
		http.Error(w, "Invalid usage range", http.StatusBadRequest)
		return
	}
	now := time.Now().UTC()
	points, err := h.db.GetUsageSamples(r.Context(), now.Add(-window), now)
	if err != nil {
		http.Error(w, "Usage history unavailable", http.StatusServiceUnavailable)
		return
	}
	if points == nil {
		points = []db.UsageSample{}
	}
	var current *db.UsageSample
	if len(points) > 0 {
		last := points[len(points)-1]
		if now.Sub(last.At) <= 3*time.Minute {
			current = &last
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(struct {
		From     time.Time        `json:"from"`
		Until    time.Time        `json:"until"`
		Interval int              `json:"interval_seconds"`
		Current  *db.UsageSample  `json:"current"`
		Samples  []db.UsageSample `json:"samples"`
	}{now.Add(-window), now, 60, current, points})
}
