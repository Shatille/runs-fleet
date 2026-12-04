package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/Shavakan/runs-fleet/pkg/db"
	"github.com/Shavakan/runs-fleet/pkg/logging"
)

// JobsDB defines the database operations for jobs.
type JobsDB interface {
	ListJobsForAdmin(ctx context.Context, filter db.AdminJobFilter) ([]db.AdminJobEntry, int, error)
	GetJobForAdmin(ctx context.Context, jobID int64) (*db.AdminJobEntry, error)
	GetJobStatsForAdmin(ctx context.Context, since, stalledBefore time.Time) (*db.AdminJobStats, error)
}

// defaultStaleAfter is how long an open job record may sit before the console
// calls it stalled. It is deliberately longer than housekeeping's own
// staleJobThreshold (10m): the console should not flag a job the automated
// sweep has not yet had a turn at.
//
// Stalled is suspicion, not diagnosis — an open record this old may be a
// perfectly healthy long build. Only GitHub can tell the two apart, which is
// what the hung endpoint is for.
const defaultStaleAfter = 15 * time.Minute

// maxStaleAfter bounds the operator-supplied window at a day; past that the
// filter selects the whole table and stops meaning anything.
const maxStaleAfter = 24 * time.Hour

// JobResponse represents a job in the admin API response.
type JobResponse struct {
	JobID           int64  `json:"job_id"`
	RunID           int64  `json:"run_id,omitempty"`
	Repo            string `json:"repo,omitempty"`
	InstanceID      string `json:"instance_id,omitempty"`
	InstanceType    string `json:"instance_type,omitempty"`
	Pool            string `json:"pool,omitempty"`
	Spot            bool   `json:"spot"`
	WarmPoolHit     bool   `json:"warm_pool_hit"`
	RetryCount      int    `json:"retry_count"`
	Status          string `json:"status"`
	ExitCode        *int   `json:"exit_code,omitempty"`
	DurationSeconds int    `json:"duration_seconds,omitempty"`
	// ElapsedSeconds is how long an unfinished job has been open. It is the
	// live counterpart to DurationSeconds, which is written only at
	// completion — leaving a job that hung for six hours reporting nothing.
	ElapsedSeconds int        `json:"elapsed_seconds,omitempty"`
	Stalled        bool       `json:"stalled,omitempty"`
	SpotRequestID  string     `json:"spot_request_id,omitempty"`
	TraceID        string     `json:"trace_id,omitempty"`
	CreatedAt      *time.Time `json:"created_at,omitempty"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	CompletedAt    *time.Time `json:"completed_at,omitempty"`
}

// JobStatsResponse contains aggregate job statistics.
type JobStatsResponse struct {
	Total       int     `json:"total"`
	Completed   int     `json:"completed"`
	Failed      int     `json:"failed"`
	Running     int     `json:"running"`
	Requeued    int     `json:"requeued"`
	Stalled     int     `json:"stalled"`
	WarmPoolHit int     `json:"warm_pool_hit"`
	HitRate     float64 `json:"hit_rate"`
}

// JobsHandler provides HTTP endpoints for job management.
type JobsHandler struct {
	db         JobsDB
	auth       *AuthMiddleware
	log        *logging.Logger
	traceUIURL string

	auditDB       AuditDB
	logsS3        LogsS3API
	logsPresigner LogsPresignAPI
	logsBucket    string
	logsPrefix    string
}

// NewJobsHandler creates a new jobs handler.
func NewJobsHandler(db JobsDB, auth *AuthMiddleware, traceUIURL string) *JobsHandler {
	return &JobsHandler{
		db:         db,
		auth:       auth,
		log:        logging.WithComponent(logging.LogTypeAdmin, "jobs"),
		traceUIURL: traceUIURL,
	}
}

// RegisterRoutes registers jobs API routes on the given mux.
func (h *JobsHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/jobs", h.auth.WrapFunc(h.ListJobs))
	mux.Handle("GET /api/jobs/stats", h.auth.WrapFunc(h.GetJobStats))
	mux.Handle("GET /api/jobs/{id}", h.auth.WrapFunc(h.GetJob))
	mux.Handle("GET /api/jobs/{id}/logs", h.auth.WrapFunc(h.GetJobLogs))
	mux.Handle("GET /api/config/trace-url", h.auth.WrapFunc(h.GetTraceURL))
}

// ListJobs handles GET /api/jobs.
func (h *JobsHandler) ListJobs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()

	statusFilter := q.Get("status")
	if statusFilter != "" {
		validStatuses := map[string]bool{
			string(db.JobStatusLaunched):         true,
			string(db.JobStatusRunning):          true,
			string(db.JobStatusClaiming):         true,
			string(db.JobStatusTerminating):      true,
			string(db.JobStatusRequeued):         true,
			string(db.JobStatusCompleted):        true,
			string(db.JobStatusSuccess):          true,
			string(db.JobStatusFailed):           true,
			string(db.JobStatusError):            true,
			string(db.JobStatusOrphaned):         true,
			string(db.JobStatusCancelled):        true,
			string(db.JobStatusAgentFailure):     true,
			string(db.JobStatusAgentTimeout):     true,
			string(db.JobStatusAgentInterrupted): true,
		}
		if !validStatuses[statusFilter] {
			h.writeError(w, http.StatusBadRequest, "Invalid status filter", fmt.Sprintf("allowed values: launched, running, claiming, terminating, requeued, completed, success, failed, error, orphaned, cancelled; got %q", statusFilter))
			return
		}
	}

	for key, allowed := range map[string][]string{
		"group": {"", "completed", "failed", "active"},
		"sort":  {"", "created_at", "job_id", "repo", "status", "pool", "duration"},
		"order": {"", "asc", "desc"},
	} {
		if !slices.Contains(allowed, q.Get(key)) {
			h.writeError(w, http.StatusBadRequest, "Invalid "+key, "")
			return
		}
	}
	filter := db.AdminJobFilter{
		Group: q.Get("group"), Search: q.Get("search"), Sort: q.Get("sort"), Order: q.Get("order"),
		Status: statusFilter,
		Pool:   q.Get("pool"),
		Limit:  50,
		Offset: 0,
	}

	if since := q.Get("since"); since != "" {
		if t, err := time.Parse(time.RFC3339, since); err == nil {
			filter.Since = t
		}
	}

	if limit := q.Get("limit"); limit != "" {
		if n, err := strconv.Atoi(limit); err == nil && n > 0 && n <= 100 {
			filter.Limit = n
		}
	}

	if offset := q.Get("offset"); offset != "" {
		if n, err := strconv.Atoi(offset); err == nil && n >= 0 {
			filter.Offset = n
		}
	}

	staleAfter, err := parseStaleAfter(q.Get("stale_minutes"))
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "Invalid stale_minutes", err.Error())
		return
	}
	now := time.Now()
	if q.Get("stale") == "true" {
		filter.StaleBefore = now.Add(-staleAfter)
	}

	entries, total, err := h.db.ListJobsForAdmin(ctx, filter)
	if err != nil {
		h.log.Error(ctx, "failed to list jobs", slog.String(logging.KeyError, err.Error()))
		h.writeError(w, http.StatusInternalServerError, "Failed to list jobs", err.Error())
		return
	}

	jobs := make([]JobResponse, len(entries))
	for i, e := range entries {
		jobs[i] = jobEntryToResponse(e, now, staleAfter)
	}

	h.writeJSON(w, http.StatusOK, map[string]interface{}{
		"jobs":   jobs,
		"total":  total,
		"limit":  filter.Limit,
		"offset": filter.Offset,
	})
}

// GetJob handles GET /api/jobs/{id}.
func (h *JobsHandler) GetJob(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if idStr == "" {
		h.writeError(w, http.StatusBadRequest, "Job ID is required", "")
		return
	}

	jobID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "Invalid job ID", err.Error())
		return
	}

	entry, err := h.db.GetJobForAdmin(r.Context(), jobID)
	if err != nil {
		h.log.Error(r.Context(), "failed to get job",
			slog.Int64(logging.KeyJobID, jobID),
			slog.String(logging.KeyError, err.Error()))
		h.writeError(w, http.StatusInternalServerError, "Failed to get job", err.Error())
		return
	}

	if entry == nil {
		h.writeError(w, http.StatusNotFound, "Job not found", "")
		return
	}

	h.writeJSON(w, http.StatusOK, jobEntryToResponse(*entry, time.Now(), defaultStaleAfter))
}

// GetJobStats handles GET /api/jobs/stats.
func (h *JobsHandler) GetJobStats(w http.ResponseWriter, r *http.Request) {
	since := time.Now().Add(-24 * time.Hour)

	if sinceStr := r.URL.Query().Get("since"); sinceStr != "" {
		if t, err := time.Parse(time.RFC3339, sinceStr); err == nil {
			since = t
		}
	}

	stats, err := h.db.GetJobStatsForAdmin(r.Context(), since, time.Now().Add(-defaultStaleAfter))
	if err != nil {
		h.log.Error(r.Context(), "failed to get job stats", slog.String(logging.KeyError, err.Error()))
		h.writeError(w, http.StatusInternalServerError, "Failed to get job stats", err.Error())
		return
	}

	resp := JobStatsResponse{
		Total:       stats.Total,
		Completed:   stats.Completed,
		Failed:      stats.Failed,
		Running:     stats.Running,
		Requeued:    stats.Requeued,
		Stalled:     stats.Stalled,
		WarmPoolHit: stats.WarmPoolHit,
	}
	if stats.Total > 0 {
		resp.HitRate = float64(stats.WarmPoolHit) / float64(stats.Total)
	}

	h.writeJSON(w, http.StatusOK, resp)
}

func jobEntryToResponse(e db.AdminJobEntry, now time.Time, staleAfter time.Duration) JobResponse {
	resp := JobResponse{
		JobID:           e.JobID,
		RunID:           e.RunID,
		Repo:            e.Repo,
		InstanceID:      e.InstanceID,
		InstanceType:    e.InstanceType,
		Pool:            e.Pool,
		Spot:            e.Spot,
		WarmPoolHit:     e.WarmPoolHit,
		RetryCount:      e.RetryCount,
		Status:          e.Status,
		ExitCode:        e.ExitCode,
		DurationSeconds: e.DurationSeconds,
		SpotRequestID:   e.SpotRequestID,
		TraceID:         e.TraceID,
	}
	if !e.CreatedAt.IsZero() {
		resp.CreatedAt = &e.CreatedAt
	}
	if !e.StartedAt.IsZero() {
		resp.StartedAt = &e.StartedAt
	}
	if !e.CompletedAt.IsZero() {
		resp.CompletedAt = &e.CompletedAt
		return resp
	}

	// Prefer started_at: for a record that reached a runner, elapsed-since-start
	// is what an operator is judging. created_at covers everything earlier.
	since := e.StartedAt
	if since.IsZero() {
		since = e.CreatedAt
	}
	if since.IsZero() {
		return resp
	}
	// A timestamp ahead of the server clock yields a negative age; reporting one
	// would be a fabricated figure, so an unusable age says nothing at all.
	if elapsed := now.Sub(since); elapsed > 0 {
		resp.ElapsedSeconds = int(elapsed.Seconds())
		resp.Stalled = elapsed >= staleAfter
	}
	return resp
}

// parseStaleAfter resolves the operator-supplied staleness window. An empty
// value takes the default; anything unparseable or out of range is an error
// rather than a silent fallback, so a mistyped window cannot quietly widen or
// narrow what the operator is looking at.
func parseStaleAfter(raw string) (time.Duration, error) {
	if raw == "" {
		return defaultStaleAfter, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("must be a whole number of minutes, got %q", raw)
	}
	d := time.Duration(n) * time.Minute
	if d <= 0 || d > maxStaleAfter {
		return 0, fmt.Errorf("must be between 1 and %d minutes, got %d", int(maxStaleAfter.Minutes()), n)
	}
	return d, nil
}

// GetTraceURL handles GET /api/config/trace-url.
func (h *JobsHandler) GetTraceURL(w http.ResponseWriter, _ *http.Request) {
	h.writeJSON(w, http.StatusOK, map[string]string{
		"trace_url": h.traceUIURL,
	})
}

func (h *JobsHandler) writeJSON(w http.ResponseWriter, status int, data interface{}) {
	// Response-writer helper with no request/context in scope.
	ctx := context.Background()
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(data); err != nil {
		h.log.Error(ctx, "json encode failed", slog.String(logging.KeyError, err.Error()))
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := buf.WriteTo(w); err != nil {
		h.log.Error(ctx, "write response failed", slog.String(logging.KeyError, err.Error()))
	}
}

func (h *JobsHandler) writeError(w http.ResponseWriter, status int, message, details string) {
	resp := ErrorResponse{Error: message}
	if details != "" {
		resp.Details = details
	}
	h.writeJSON(w, status, resp)
}
