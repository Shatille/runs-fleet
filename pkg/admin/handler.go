// Package admin provides HTTP handlers for pool configuration management.
package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Shavakan/runs-fleet/pkg/config"
	"github.com/Shavakan/runs-fleet/pkg/db"
	"github.com/Shavakan/runs-fleet/pkg/logging"
)

var adminLog = logging.WithComponent(logging.LogTypeAdmin, "handler")
var auditLog = logging.WithComponent(logging.LogTypeAdmin, "audit")

const maxRequestBodySize = 1 << 20 // 1 MB

// queryTrue is the opt-in value for the boolean query params on admin actions
// (dry_run, force).
const queryTrue = "true"

// auditDenied marks an action the handler refused, as opposed to one that failed.
const auditDenied = "denied"

// PoolDB defines the database operations required by the admin handler.
type PoolDB interface {
	ListPools(ctx context.Context) ([]string, error)
	GetPoolConfig(ctx context.Context, poolName string) (*db.PoolConfig, error)
	SavePoolConfig(ctx context.Context, config *db.PoolConfig) error
	DeletePoolConfig(ctx context.Context, poolName string) error
	GetPoolBusyInstanceIDs(ctx context.Context, poolName string) ([]string, error)
}

// AuditDB persists and queries audit log entries. Satisfied by *db.Client.
// HasAuditTable is the presence check callers must use -- a nil AuditDB
// value never occurs in production (main.go always wires the shared
// *db.Client, whether or not RUNS_FLEET_AUDIT_TABLE is set), so a nil
// check on the interface itself would never trigger.
type AuditDB interface {
	RecordAudit(ctx context.Context, entry db.AuditEntry) error
	ListAuditLogs(ctx context.Context, filter db.AuditFilter) ([]db.AuditEntry, error)
	HasAuditTable() bool
}

// Handler provides HTTP endpoints for pool configuration management.
type Handler struct {
	db          PoolDB
	auditDB     AuditDB
	auth        *AuthMiddleware
	hotPoolCaps config.HotPoolCaps
}

// NewHandler creates a new admin handler. hotPoolCaps is the same fleet-wide cap
// set the tuner uses, so per-pool override validation bounds against a single
// source of truth.
func NewHandler(poolDB PoolDB, auditDB AuditDB, auth *AuthMiddleware, hotPoolCaps config.HotPoolCaps) *Handler {
	return &Handler{
		db:          poolDB,
		auditDB:     auditDB,
		auth:        auth,
		hotPoolCaps: hotPoolCaps,
	}
}

// poolNamePattern validates pool names: alphanumeric, hyphens, underscores.
var poolNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

// PoolResponse represents a pool configuration in API responses.
type PoolResponse struct {
	PoolName       string `json:"pool_name"`
	InstanceType   string `json:"instance_type,omitempty"`
	DesiredRunning int    `json:"desired_running"`
	DesiredStopped int    `json:"desired_stopped"`
	CurrentRunning int    `json:"current_running"`
	CurrentStopped int    `json:"current_stopped"`
	// The targets the last reconcile resolved. Absent until a pool has reconciled
	// once, which is why they are pointers: a client must be able to tell "not yet
	// known" from "the target is zero" to know whether to fall back to the
	// configured values above.
	EffectiveDesiredRunning *int               `json:"effective_desired_running,omitempty"`
	EffectiveDesiredStopped *int               `json:"effective_desired_stopped,omitempty"`
	BusyUnknown             bool               `json:"busy_unknown,omitempty"`
	BusyInstances           int                `json:"busy_instances"`
	IdleTimeoutMinutes      int                `json:"idle_timeout_minutes,omitempty"`
	Ephemeral               bool               `json:"ephemeral"`
	Arch                    string             `json:"arch,omitempty"`
	CPUMin                  int                `json:"cpu_min,omitempty"`
	CPUMax                  int                `json:"cpu_max,omitempty"`
	RAMMin                  float64            `json:"ram_min,omitempty"`
	RAMMax                  float64            `json:"ram_max,omitempty"`
	Families                []string           `json:"families,omitempty"`
	Schedules               []ScheduleResponse `json:"schedules,omitempty"`
	LastReconcileAt         *time.Time         `json:"last_reconcile_at,omitempty"`
	LastReconcileResult     string             `json:"last_reconcile_result,omitempty"`
	// Hot-pool override (admin-settable) and the read-only tuner recommendation.
	OverrideLingerMinutes *int            `json:"override_linger_minutes,omitempty"`
	OverrideMaxHot        *int            `json:"override_max_hot,omitempty"`
	AutoTune              *db.AutoTuneRec `json:"auto_tune,omitempty"`
}

// ScheduleResponse represents a pool schedule in API responses.
type ScheduleResponse struct {
	Name           string `json:"name"`
	StartHour      int    `json:"start_hour"`
	EndHour        int    `json:"end_hour"`
	DaysOfWeek     []int  `json:"days_of_week,omitempty"`
	DesiredRunning int    `json:"desired_running"`
	DesiredStopped int    `json:"desired_stopped"`
}

// PoolRequest represents a pool configuration in API requests.
type PoolRequest struct {
	PoolName           string            `json:"pool_name"`
	InstanceType       string            `json:"instance_type,omitempty"`
	DesiredRunning     int               `json:"desired_running"`
	DesiredStopped     int               `json:"desired_stopped"`
	IdleTimeoutMinutes int               `json:"idle_timeout_minutes,omitempty"`
	Arch               string            `json:"arch,omitempty"`
	CPUMin             int               `json:"cpu_min,omitempty"`
	CPUMax             int               `json:"cpu_max,omitempty"`
	RAMMin             float64           `json:"ram_min,omitempty"`
	RAMMax             float64           `json:"ram_max,omitempty"`
	Families           []string          `json:"families,omitempty"`
	Schedules          []ScheduleRequest `json:"schedules,omitempty"`
	// Hot-pool overrides. nil = "use auto"; &0 = "force cold". auto_tune is
	// never accepted from clients (read-only, tuner-written).
	OverrideLingerMinutes *int `json:"override_linger_minutes,omitempty"`
	OverrideMaxHot        *int `json:"override_max_hot,omitempty"`
}

// ScheduleRequest represents a pool schedule in API requests.
type ScheduleRequest struct {
	Name           string `json:"name"`
	StartHour      int    `json:"start_hour"`
	EndHour        int    `json:"end_hour"`
	DaysOfWeek     []int  `json:"days_of_week,omitempty"`
	DesiredRunning int    `json:"desired_running"`
	DesiredStopped int    `json:"desired_stopped"`
}

// ErrorResponse represents an API error.
type ErrorResponse struct {
	Error   string `json:"error"`
	Details string `json:"details,omitempty"`
}

// RegisterRoutes registers admin API routes on the given mux.
// All endpoints require authentication whenever admin OIDC is configured
// (RUNS_FLEET_ADMIN_OIDC_ISSUER_URL and the rest of the required fields).
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/pools", h.auth.WrapFunc(h.ListPools))
	mux.Handle("GET /api/pools/{name}", h.auth.WrapFunc(h.GetPool))
	mux.Handle("POST /api/pools", h.auth.WrapFunc(h.CreatePool))
	mux.Handle("PUT /api/pools/{name}", h.auth.WrapFunc(h.UpdatePool))
	mux.Handle("DELETE /api/pools/{name}", h.auth.WrapFunc(h.DeletePool))
	mux.Handle("GET /api/audit-logs", h.auth.WrapFunc(h.ListAuditLogs))
}

// ListPools handles GET /api/pools.
func (h *Handler) ListPools(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	poolNames, err := h.db.ListPools(ctx)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "Failed to list pools", err.Error())
		return
	}

	pools := make([]PoolResponse, 0, len(poolNames))
	var unavailable []string
	for _, name := range poolNames {
		config, err := h.db.GetPoolConfig(ctx, name)
		if err != nil {
			unavailable = append(unavailable, name)
			adminLog.Error(ctx, "pool config fetch failed",
				slog.String(logging.KeyPoolName, name),
				slog.String("error", err.Error()))
			continue
		}
		if config == nil {
			continue
		}

		pools = append(pools, h.poolWithActivity(ctx, config))
	}

	h.writeJSON(w, http.StatusOK, map[string]interface{}{
		"pools":       pools,
		"unavailable": unavailable,
	})
}

// GetPool handles GET /api/pools/{name}.
func (h *Handler) GetPool(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name := r.PathValue("name")
	if name == "" {
		h.writeError(w, http.StatusBadRequest, "Pool name is required", "")
		return
	}

	config, err := h.db.GetPoolConfig(ctx, name)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "Failed to get pool", err.Error())
		return
	}
	if config == nil {
		h.writeError(w, http.StatusNotFound, "Pool not found", "")
		return
	}

	h.writeJSON(w, http.StatusOK, h.poolWithActivity(ctx, config))
}

func (h *Handler) poolWithActivity(ctx context.Context, config *db.PoolConfig) PoolResponse {
	ids, err := h.db.GetPoolBusyInstanceIDs(ctx, config.PoolName)
	resp := h.configToResponseWithBusy(config, len(ids))
	if err != nil {
		resp.BusyUnknown = true
		adminLog.Warn(ctx, "failed to get busy instances", slog.String(logging.KeyPoolName, config.PoolName), slog.String("error", err.Error()))
	}
	return resp
}

// CreatePool handles POST /api/pools.
func (h *Handler) CreatePool(w http.ResponseWriter, r *http.Request) {
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		h.writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json", "")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodySize)
	var req PoolRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.writeError(w, http.StatusBadRequest, "Invalid request body", err.Error())
		return
	}

	if err := h.validatePoolRequest(&req, true); err != nil {
		h.recordAudit(r, "pool.create", req.PoolName, auditDenied, slog.String(logging.KeyReason, err.Error()))
		h.writeError(w, http.StatusBadRequest, "Validation failed", err.Error())
		return
	}

	existing, err := h.db.GetPoolConfig(r.Context(), req.PoolName)
	if err != nil {
		h.recordAudit(r, "pool.create", req.PoolName, "error", slog.String(logging.KeyError, err.Error()))
		h.writeError(w, http.StatusInternalServerError, "Failed to check existing pool", err.Error())
		return
	}
	if existing != nil {
		h.recordAudit(r, "pool.create", req.PoolName, auditDenied, slog.String(logging.KeyReason, "already exists"))
		h.writeError(w, http.StatusConflict, "Pool already exists", "")
		return
	}

	config := h.requestToConfig(&req)
	if err := h.db.SavePoolConfig(r.Context(), config); err != nil {
		h.recordAudit(r, "pool.create", req.PoolName, "error", slog.String(logging.KeyError, err.Error()))
		h.writeError(w, http.StatusInternalServerError, "Failed to create pool", err.Error())
		return
	}

	h.recordAudit(r, "pool.create", req.PoolName, "success")
	h.writeJSON(w, http.StatusCreated, h.configToResponse(config))
}

// UpdatePool handles PUT /api/pools/{name}.
func (h *Handler) UpdatePool(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		h.writeError(w, http.StatusBadRequest, "Pool name is required", "")
		return
	}

	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		h.writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json", "")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodySize)
	var req PoolRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.writeError(w, http.StatusBadRequest, "Invalid request body", err.Error())
		return
	}

	req.PoolName = name

	if err := h.validatePoolRequest(&req, false); err != nil {
		h.recordAudit(r, "pool.update", name, auditDenied, slog.String(logging.KeyReason, err.Error()))
		h.writeError(w, http.StatusBadRequest, "Validation failed", err.Error())
		return
	}

	existing, err := h.db.GetPoolConfig(r.Context(), name)
	if err != nil {
		h.recordAudit(r, "pool.update", name, "error", slog.String(logging.KeyError, err.Error()))
		h.writeError(w, http.StatusInternalServerError, "Failed to get pool", err.Error())
		return
	}
	if existing == nil {
		h.recordAudit(r, "pool.update", name, auditDenied, slog.String(logging.KeyReason, "not found"))
		h.writeError(w, http.StatusNotFound, "Pool not found", "")
		return
	}

	config := h.requestToConfig(&req)
	config.Ephemeral = existing.Ephemeral
	config.LastJobTime = existing.LastJobTime
	// auto_tune is tuner-written and never comes from the request; preserve it so
	// the returned in-memory config (handler.go response) reflects the real
	// recommendation. SavePoolConfig also excludes it from its SET list, so this
	// is response accuracy only, not persistence.
	config.AutoTune = existing.AutoTune

	if err := h.db.SavePoolConfig(r.Context(), config); err != nil {
		h.recordAudit(r, "pool.update", name, "error", slog.String(logging.KeyError, err.Error()))
		h.writeError(w, http.StatusInternalServerError, "Failed to update pool", err.Error())
		return
	}

	changes := poolDiff(existing, config)
	h.recordAudit(r, "pool.update", name, "success", slog.String("changes", changes))
	h.writeJSON(w, http.StatusOK, h.configToResponse(config))
}

// DeletePool handles DELETE /api/pools/{name}.
func (h *Handler) DeletePool(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		h.writeError(w, http.StatusBadRequest, "Pool name is required", "")
		return
	}

	existing, err := h.db.GetPoolConfig(r.Context(), name)
	if err != nil {
		h.recordAudit(r, "pool.delete", name, "error", slog.String(logging.KeyError, err.Error()))
		h.writeError(w, http.StatusInternalServerError, "Failed to get pool", err.Error())
		return
	}
	if existing == nil {
		h.recordAudit(r, "pool.delete", name, auditDenied, slog.String(logging.KeyReason, "not found"))
		h.writeError(w, http.StatusNotFound, "Pool not found", "")
		return
	}

	if !existing.Ephemeral {
		h.recordAudit(r, "pool.delete", name, auditDenied, slog.String(logging.KeyReason, "non-ephemeral"))
		h.writeError(w, http.StatusForbidden, "Cannot delete non-ephemeral pool", "Only ephemeral pools can be deleted via API")
		return
	}

	if err := h.db.DeletePoolConfig(r.Context(), name); err != nil {
		h.recordAudit(r, "pool.delete", name, "error", slog.String(logging.KeyError, err.Error()))
		h.writeError(w, http.StatusInternalServerError, "Failed to delete pool", err.Error())
		return
	}

	h.recordAudit(r, "pool.delete", name, "success")
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) validatePoolRequest(req *PoolRequest, isCreate bool) error {
	if isCreate {
		if req.PoolName == "" {
			return errors.New("pool_name is required")
		}
		if !poolNamePattern.MatchString(req.PoolName) {
			return errors.New("pool_name must be alphanumeric with hyphens or underscores, starting with alphanumeric")
		}
		if len(req.PoolName) > 63 {
			return errors.New("pool_name must not exceed 63 characters")
		}
	}

	if req.DesiredRunning < 0 {
		return errors.New("desired_running must be non-negative")
	}
	if req.DesiredStopped < 0 {
		return errors.New("desired_stopped must be non-negative")
	}
	if req.IdleTimeoutMinutes < 0 {
		return errors.New("idle_timeout_minutes must be non-negative")
	}

	if err := h.validateOverrides(req); err != nil {
		return err
	}

	if req.Arch != "" && req.Arch != "arm64" && req.Arch != "amd64" {
		return fmt.Errorf("arch must be 'arm64' or 'amd64', got %q", req.Arch)
	}

	if req.CPUMin < 0 || req.CPUMax < 0 {
		return errors.New("cpu_min and cpu_max must be non-negative")
	}
	if req.CPUMin > 0 && req.CPUMax > 0 && req.CPUMin > req.CPUMax {
		return errors.New("cpu_min must not exceed cpu_max")
	}

	if req.RAMMin < 0 || req.RAMMax < 0 {
		return errors.New("ram_min and ram_max must be non-negative")
	}
	if req.RAMMin > 0 && req.RAMMax > 0 && req.RAMMin > req.RAMMax {
		return errors.New("ram_min must not exceed ram_max")
	}

	return validateSchedules(req.Schedules)
}

// validateSchedules bounds each pool schedule's hours and day-of-week entries.
func validateSchedules(schedules []ScheduleRequest) error {
	for i, sched := range schedules {
		if sched.Name == "" {
			return fmt.Errorf("schedule[%d].name is required", i)
		}
		if sched.StartHour < 0 || sched.StartHour > 23 {
			return fmt.Errorf("schedule[%d].start_hour must be 0-23", i)
		}
		if sched.EndHour < 0 || sched.EndHour > 23 {
			return fmt.Errorf("schedule[%d].end_hour must be 0-23", i)
		}
		for j, day := range sched.DaysOfWeek {
			if day < 0 || day > 6 {
				return fmt.Errorf("schedule[%d].days_of_week[%d] must be 0-6", i, j)
			}
		}
	}
	return nil
}

// validateOverrides bounds the three-state hot-pool overrides. nil (use auto) and
// &0 (force cold) are both allowed; a set value must be non-negative and within
// the configured cap so an operator can never exceed the fleet-wide ceiling the
// tuner respects.
func (h *Handler) validateOverrides(req *PoolRequest) error {
	if req.OverrideLingerMinutes != nil {
		v := *req.OverrideLingerMinutes
		if v < 0 {
			return errors.New("override_linger_minutes must be non-negative")
		}
		if v > h.hotPoolCaps.MaxLingerMinutes {
			return fmt.Errorf("override_linger_minutes must not exceed the configured cap of %d", h.hotPoolCaps.MaxLingerMinutes)
		}
	}
	if req.OverrideMaxHot != nil {
		v := *req.OverrideMaxHot
		if v < 0 {
			return errors.New("override_max_hot must be non-negative")
		}
		if v > h.hotPoolCaps.MaxHot {
			return fmt.Errorf("override_max_hot must not exceed the configured cap of %d", h.hotPoolCaps.MaxHot)
		}
	}
	return nil
}

func (h *Handler) configToResponse(config *db.PoolConfig) PoolResponse {
	return h.configToResponseWithBusy(config, 0)
}

func (h *Handler) configToResponseWithBusy(config *db.PoolConfig, busyCount int) PoolResponse {
	resp := PoolResponse{
		PoolName:       config.PoolName,
		InstanceType:   config.InstanceType,
		DesiredRunning: config.DesiredRunning,
		DesiredStopped: config.DesiredStopped,
		CurrentRunning: config.CurrentRunning,
		CurrentStopped: config.CurrentStopped,
		// Deliberately separate from DesiredRunning/DesiredStopped, which keep
		// serving the configured values: pool-form.tsx prefills its edit inputs from
		// those, so folding the resolved target into them would let a save write the
		// reconciler's output back as the pool's configuration.
		EffectiveDesiredRunning: config.EffectiveDesiredRunning,
		EffectiveDesiredStopped: config.EffectiveDesiredStopped,
		BusyInstances:           busyCount,
		IdleTimeoutMinutes:      config.IdleTimeoutMinutes,
		Ephemeral:               config.Ephemeral,
		Arch:                    config.Arch,
		CPUMin:                  config.CPUMin,
		CPUMax:                  config.CPUMax,
		RAMMin:                  config.RAMMin,
		RAMMax:                  config.RAMMax,
		Families:                config.Families,
		LastReconcileResult:     config.LastReconcileResult,
		OverrideLingerMinutes:   config.OverrideLingerMinutes,
		OverrideMaxHot:          config.OverrideMaxHot,
		AutoTune:                config.AutoTune,
	}
	if !config.LastReconcileAt.IsZero() {
		t := config.LastReconcileAt
		resp.LastReconcileAt = &t
	}

	if len(config.Schedules) > 0 {
		resp.Schedules = make([]ScheduleResponse, len(config.Schedules))
		for i, s := range config.Schedules {
			resp.Schedules[i] = ScheduleResponse{
				Name:           s.Name,
				StartHour:      s.StartHour,
				EndHour:        s.EndHour,
				DaysOfWeek:     s.DaysOfWeek,
				DesiredRunning: s.DesiredRunning,
				DesiredStopped: s.DesiredStopped,
			}
		}
	}

	return resp
}

func (h *Handler) requestToConfig(req *PoolRequest) *db.PoolConfig {
	config := &db.PoolConfig{
		PoolName:           req.PoolName,
		InstanceType:       req.InstanceType,
		DesiredRunning:     req.DesiredRunning,
		DesiredStopped:     req.DesiredStopped,
		IdleTimeoutMinutes: req.IdleTimeoutMinutes,
		Arch:               req.Arch,
		CPUMin:             req.CPUMin,
		CPUMax:             req.CPUMax,
		RAMMin:             req.RAMMin,
		RAMMax:             req.RAMMax,
		Families:           req.Families,
		// auto_tune is deliberately not mapped from the request: it is
		// tuner-written and read-only to admin CRUD.
		OverrideLingerMinutes: req.OverrideLingerMinutes,
		OverrideMaxHot:        req.OverrideMaxHot,
	}

	if len(req.Schedules) > 0 {
		config.Schedules = make([]db.PoolSchedule, len(req.Schedules))
		for i, s := range req.Schedules {
			config.Schedules[i] = db.PoolSchedule{
				Name:           s.Name,
				StartHour:      s.StartHour,
				EndHour:        s.EndHour,
				DaysOfWeek:     s.DaysOfWeek,
				DesiredRunning: s.DesiredRunning,
				DesiredStopped: s.DesiredStopped,
			}
		}
	}

	return config
}

func (h *Handler) writeJSON(w http.ResponseWriter, status int, data interface{}) {
	// Response-writer helper with no request/context in scope; the JSON-encode and
	// write-failure logs carry no task identity.
	ctx := context.Background()
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(data); err != nil {
		adminLog.Error(ctx, "json encode failed", slog.String("error", err.Error()))
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := buf.WriteTo(w); err != nil {
		adminLog.Error(ctx, "write response failed", slog.String("error", err.Error()))
	}
}

func (h *Handler) writeError(w http.ResponseWriter, status int, message, details string) {
	resp := ErrorResponse{Error: message}
	if details != "" {
		resp.Details = details
	}
	h.writeJSON(w, status, resp)
}

// logAdminAction writes the structured slog line for an admin action. Free
// function (not a Handler method) so HousekeepingHandler and any future
// handler can share it without depending on Handler itself.
func logAdminAction(r *http.Request, action, target, result string, extra ...any) {
	remoteAddr := r.Header.Get("X-Forwarded-For")
	if remoteAddr == "" {
		remoteAddr = r.RemoteAddr
	}
	user := GetUsername(r.Context())
	if user == "" {
		user = "anonymous"
	}
	attrs := []any{
		slog.Bool(logging.KeyAudit, true),
		slog.String(logging.KeyUser, user),
		slog.String(logging.KeyAction, action),
		slog.String(logging.KeyPoolName, target),
		slog.String(logging.KeyResult, result),
		slog.String(logging.KeyRemoteAddr, remoteAddr),
	}
	attrs = append(attrs, extra...)

	ctx := r.Context()
	switch result {
	case auditDenied:
		auditLog.Warn(ctx, "admin action denied", attrs...)
	case "error":
		auditLog.Error(ctx, "admin action failed", attrs...)
	default:
		auditLog.Info(ctx, "admin action", attrs...)
	}
}

// recordAudit logs the action via auditLog (unchanged, for CloudWatch
// Insights / log-based alerting) and additionally persists it via auditDB
// so it can be queried later through GET /api/audit-logs. extra's slog.Attr
// values double as the persisted entry's Details, so call sites need no
// separate details argument.
func (h *Handler) recordAudit(r *http.Request, action, poolName, result string, extra ...any) {
	recordAdminAction(r, h.auditDB, action, poolName, result, extra...)
}

// recordAdminAction is the shared implementation behind Handler.recordAudit
// and HousekeepingHandler's audit call: log via logAdminAction, then persist
// via auditDB so the action can be queried later through GET
// /api/audit-logs. Persistence failures are logged but never fail the
// parent request -- a gap in the audit trail is a lesser failure than
// blocking an admin action. Checks HasAuditTable rather than nil-checking
// auditDB: main.go always wires the shared *db.Client here regardless of
// whether RUNS_FLEET_AUDIT_TABLE is set, so a nil interface never occurs in
// production -- HasAuditTable is the real "is this configured" signal,
// matching the jobs/pools table's empty-name-disables-feature convention.
// auditDB itself may still be nil in tests that don't care about audit
// persistence at all.
func recordAdminAction(r *http.Request, auditDB AuditDB, action, target, result string, extra ...any) {
	logAdminAction(r, action, target, result, extra...)

	if auditDB == nil || !auditDB.HasAuditTable() {
		return
	}

	remoteAddr := r.Header.Get("X-Forwarded-For")
	if remoteAddr == "" {
		remoteAddr = r.RemoteAddr
	}

	err := auditDB.RecordAudit(r.Context(), db.AuditEntry{
		User:     GetUsername(r.Context()),
		Action:   action,
		Target:   target,
		Result:   result,
		Details:  auditDetailsFromAttrs(extra),
		ClientIP: remoteAddr,
	})
	if err != nil {
		adminLog.Error(r.Context(), "failed to persist audit entry",
			slog.String(logging.KeyAction, action),
			slog.String("error", err.Error()))
	}
}

// auditDetailsFromAttrs converts auditLog's variadic slog.Attr values into a
// plain map so the same call-site arguments serve both the structured log
// line and the persisted audit entry. Non-slog.Attr values are ignored
// (auditLog's call sites only ever pass slog.String/slog.Bool/etc.).
func auditDetailsFromAttrs(attrs []any) map[string]any {
	if len(attrs) == 0 {
		return nil
	}
	details := make(map[string]any, len(attrs))
	for _, a := range attrs {
		if attr, ok := a.(slog.Attr); ok {
			details[attr.Key] = attr.Value.Any()
		}
	}
	if len(details) == 0 {
		return nil
	}
	return details
}

func poolDiff(old, updated *db.PoolConfig) string {
	var diffs []string

	if old.InstanceType != updated.InstanceType {
		diffs = append(diffs, fmt.Sprintf("instance_type: %q -> %q", old.InstanceType, updated.InstanceType))
	}
	if old.DesiredRunning != updated.DesiredRunning {
		diffs = append(diffs, fmt.Sprintf("desired_running: %d -> %d", old.DesiredRunning, updated.DesiredRunning))
	}
	if old.DesiredStopped != updated.DesiredStopped {
		diffs = append(diffs, fmt.Sprintf("desired_stopped: %d -> %d", old.DesiredStopped, updated.DesiredStopped))
	}
	if old.IdleTimeoutMinutes != updated.IdleTimeoutMinutes {
		diffs = append(diffs, fmt.Sprintf("idle_timeout_minutes: %d -> %d", old.IdleTimeoutMinutes, updated.IdleTimeoutMinutes))
	}
	if old.Arch != updated.Arch {
		diffs = append(diffs, fmt.Sprintf("arch: %q -> %q", old.Arch, updated.Arch))
	}
	if old.CPUMin != updated.CPUMin {
		diffs = append(diffs, fmt.Sprintf("cpu_min: %d -> %d", old.CPUMin, updated.CPUMin))
	}
	if old.CPUMax != updated.CPUMax {
		diffs = append(diffs, fmt.Sprintf("cpu_max: %d -> %d", old.CPUMax, updated.CPUMax))
	}
	if old.RAMMin != updated.RAMMin {
		diffs = append(diffs, fmt.Sprintf("ram_min: %g -> %g", old.RAMMin, updated.RAMMin))
	}
	if old.RAMMax != updated.RAMMax {
		diffs = append(diffs, fmt.Sprintf("ram_max: %g -> %g", old.RAMMax, updated.RAMMax))
	}
	oldFamilies := slices.Sorted(slices.Values(old.Families))
	updatedFamilies := slices.Sorted(slices.Values(updated.Families))
	if fmt.Sprint(oldFamilies) != fmt.Sprint(updatedFamilies) {
		diffs = append(diffs, fmt.Sprintf("families: %v -> %v", oldFamilies, updatedFamilies))
	}
	if !reflect.DeepEqual(old.Schedules, updated.Schedules) {
		diffs = append(diffs, fmt.Sprintf("schedules: %d -> %d entries", len(old.Schedules), len(updated.Schedules)))
	}
	// auto_tune is tuner-written, not an operator change, so it is never diffed.
	if d := diffIntPtr("override_linger_minutes", old.OverrideLingerMinutes, updated.OverrideLingerMinutes); d != "" {
		diffs = append(diffs, d)
	}
	if d := diffIntPtr("override_max_hot", old.OverrideMaxHot, updated.OverrideMaxHot); d != "" {
		diffs = append(diffs, d)
	}

	if len(diffs) == 0 {
		return "none"
	}
	return strings.Join(diffs, "; ")
}

// diffIntPtr renders a change to a three-state *int field, distinguishing unset
// (nil) from 0 from N, or returns "" when unchanged. e.g. "override_linger_minutes: unset -> 5".
func diffIntPtr(field string, old, updated *int) string {
	if old == nil && updated == nil {
		return ""
	}
	if old != nil && updated != nil && *old == *updated {
		return ""
	}
	return fmt.Sprintf("%s: %s -> %s", field, fmtIntPtr(old), fmtIntPtr(updated))
}

// fmtIntPtr renders a *int as "unset" (nil) or its decimal value.
func fmtIntPtr(p *int) string {
	if p == nil {
		return "unset"
	}
	return strconv.Itoa(*p)
}
