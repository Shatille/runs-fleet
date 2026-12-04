package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Shavakan/runs-fleet/pkg/db"
)

type usageDBStub struct {
	points []db.UsageSample
	err    error
}

func (s usageDBStub) GetUsageSamples(context.Context, time.Time, time.Time) ([]db.UsageSample, error) {
	return s.points, s.err
}

func TestUsageHistoryAvailability(t *testing.T) {
	for _, tc := range []struct {
		name    string
		store   usageDBStub
		status  int
		current bool
	}{
		{"empty", usageDBStub{}, 200, false},
		{"recent", usageDBStub{points: []db.UsageSample{{At: time.Now(), ActiveJobs: 3, AllocatedVCPU: 12}}}, 200, true},
		{"fresh partial capacity", usageDBStub{points: []db.UsageSample{{At: time.Now(), ActiveJobs: 7, Partial: true}}}, 200, true},
		{"stale", usageDBStub{points: []db.UsageSample{{At: time.Now().Add(-time.Hour)}}}, 200, false},
		{"unavailable", usageDBStub{err: errors.New("db unavailable")}, 503, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			NewUsageHandler(tc.store, NewAuthMiddleware("")).RegisterRoutes(mux)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/metrics/usage?range=24h", nil))
			if w.Code != tc.status {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if tc.status != 200 {
				return
			}
			var body struct {
				Current *db.UsageSample  `json:"current"`
				Samples []db.UsageSample `json:"samples"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if (body.Current != nil) != tc.current {
				t.Fatalf("body=%s", w.Body.String())
			}
		})
	}
}
