package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Shavakan/runs-fleet/pkg/config"
	"github.com/Shavakan/runs-fleet/pkg/db"
)

const resultSuccess = "success"

type mockPoolDB struct {
	pools       map[string]*db.PoolConfig
	listErr     error
	getErr      error
	saveErr     error
	deleteErr   error
	deleteCalls []string
}

func newMockDB() *mockPoolDB {
	return &mockPoolDB{
		pools:       make(map[string]*db.PoolConfig),
		deleteCalls: make([]string, 0),
	}
}

func (m *mockPoolDB) ListPools(_ context.Context) ([]string, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	names := make([]string, 0, len(m.pools))
	for name := range m.pools {
		names = append(names, name)
	}
	return names, nil
}

func (m *mockPoolDB) GetPoolConfig(_ context.Context, poolName string) (*db.PoolConfig, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	return m.pools[poolName], nil
}

func (m *mockPoolDB) SavePoolConfig(_ context.Context, config *db.PoolConfig) error {
	if m.saveErr != nil {
		return m.saveErr
	}
	m.pools[config.PoolName] = config
	return nil
}

func (m *mockPoolDB) DeletePoolConfig(_ context.Context, poolName string) error {
	m.deleteCalls = append(m.deleteCalls, poolName)
	if m.deleteErr != nil {
		return m.deleteErr
	}
	delete(m.pools, poolName)
	return nil
}

func (m *mockPoolDB) GetPoolBusyInstanceIDs(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

type mockAuditDB struct {
	entries    []db.AuditEntry
	err        error
	listErr    error
	listResult []db.AuditEntry
	gotFilter  db.AuditFilter
	tableUnset bool // when true, HasAuditTable reports false (simulates RUNS_FLEET_AUDIT_TABLE unset)
}

func (m *mockAuditDB) RecordAudit(_ context.Context, entry db.AuditEntry) error {
	if m.err != nil {
		return m.err
	}
	m.entries = append(m.entries, entry)
	return nil
}

func (m *mockAuditDB) ListAuditLogs(_ context.Context, filter db.AuditFilter) ([]db.AuditEntry, error) {
	m.gotFilter = filter
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.listResult, nil
}

func (m *mockAuditDB) HasAuditTable() bool {
	return !m.tableUnset
}

func TestListPools(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		pools      map[string]*db.PoolConfig
		listErr    error
		wantStatus int
		wantCount  int
	}{
		{
			name:       "empty list",
			pools:      map[string]*db.PoolConfig{},
			wantStatus: http.StatusOK,
			wantCount:  0,
		},
		{
			name: "multiple pools",
			pools: map[string]*db.PoolConfig{
				"pool1": {PoolName: "pool1", DesiredRunning: 1},
				"pool2": {PoolName: "pool2", DesiredRunning: 2},
			},
			wantStatus: http.StatusOK,
			wantCount:  2,
		},
		{
			name:       "database error",
			listErr:    errors.New("db error"),
			wantStatus: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mockDB := newMockDB()
			mockDB.pools = tt.pools
			mockDB.listErr = tt.listErr

			h := NewHandler(mockDB, nil, NewAuthMiddleware(""), config.DefaultHotPoolCaps())
			req := httptest.NewRequest(http.MethodGet, "/api/pools", nil)
			rec := httptest.NewRecorder()

			h.ListPools(rec, req)

			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tt.wantStatus)
			}

			if tt.wantStatus == http.StatusOK {
				var resp struct {
					Pools []PoolResponse `json:"pools"`
				}
				if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
					t.Fatalf("failed to decode response: %v", err)
				}
				if len(resp.Pools) != tt.wantCount {
					t.Errorf("pool count = %d, want %d", len(resp.Pools), tt.wantCount)
				}
			}
		})
	}
}

func TestGetPool(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		poolName   string
		pool       *db.PoolConfig
		getErr     error
		wantStatus int
	}{
		{
			name:     "existing pool",
			poolName: "test-pool",
			pool: &db.PoolConfig{
				PoolName:       "test-pool",
				InstanceType:   "c7g.xlarge",
				DesiredRunning: 2,
				DesiredStopped: 5,
				Arch:           "arm64",
			},
			wantStatus: http.StatusOK,
		},
		{
			name:       "pool not found",
			poolName:   "nonexistent",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "database error",
			poolName:   "test-pool",
			getErr:     errors.New("db error"),
			wantStatus: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mockDB := newMockDB()
			if tt.pool != nil {
				mockDB.pools[tt.pool.PoolName] = tt.pool
			}
			mockDB.getErr = tt.getErr

			h := NewHandler(mockDB, nil, NewAuthMiddleware(""), config.DefaultHotPoolCaps())

			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/pools/{name}", h.GetPool)

			req := httptest.NewRequest(http.MethodGet, "/api/pools/"+tt.poolName, nil)
			rec := httptest.NewRecorder()

			mux.ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tt.wantStatus)
			}

			if tt.wantStatus == http.StatusOK {
				var resp PoolResponse
				if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
					t.Fatalf("failed to decode response: %v", err)
				}
				if resp.PoolName != tt.pool.PoolName {
					t.Errorf("pool_name = %q, want %q", resp.PoolName, tt.pool.PoolName)
				}
				if resp.InstanceType != tt.pool.InstanceType {
					t.Errorf("instance_type = %q, want %q", resp.InstanceType, tt.pool.InstanceType)
				}
			}
		})
	}
}

func TestCreatePool(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		body       PoolRequest
		existing   *db.PoolConfig
		saveErr    error
		wantStatus int
	}{
		{
			name: "create valid pool",
			body: PoolRequest{
				PoolName:       "new-pool",
				InstanceType:   "c7g.xlarge",
				DesiredRunning: 1,
				DesiredStopped: 3,
				Arch:           "arm64",
			},
			wantStatus: http.StatusCreated,
		},
		{
			name: "pool already exists",
			body: PoolRequest{
				PoolName:       "existing-pool",
				DesiredRunning: 1,
			},
			existing:   &db.PoolConfig{PoolName: "existing-pool"},
			wantStatus: http.StatusConflict,
		},
		{
			name: "missing pool name",
			body: PoolRequest{
				DesiredRunning: 1,
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "invalid pool name",
			body: PoolRequest{
				PoolName: "invalid pool name!",
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "negative desired_running",
			body: PoolRequest{
				PoolName:       "test-pool",
				DesiredRunning: -1,
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "invalid arch",
			body: PoolRequest{
				PoolName: "test-pool",
				Arch:     "x86",
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "database error",
			body: PoolRequest{
				PoolName:       "test-pool",
				DesiredRunning: 1,
			},
			saveErr:    errors.New("db error"),
			wantStatus: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mockDB := newMockDB()
			if tt.existing != nil {
				mockDB.pools[tt.existing.PoolName] = tt.existing
			}
			mockDB.saveErr = tt.saveErr

			h := NewHandler(mockDB, nil, NewAuthMiddleware(""), config.DefaultHotPoolCaps())

			body, _ := json.Marshal(tt.body)
			req := httptest.NewRequest(http.MethodPost, "/api/pools", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()

			h.CreatePool(rec, req)

			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d, body: %s", rec.Code, tt.wantStatus, rec.Body.String())
			}

			if tt.wantStatus == http.StatusCreated {
				if _, exists := mockDB.pools[tt.body.PoolName]; !exists {
					t.Error("pool was not saved to database")
				}
			}
		})
	}
}

func TestUpdatePool(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		poolName   string
		body       PoolRequest
		existing   *db.PoolConfig
		saveErr    error
		wantStatus int
	}{
		{
			name:     "update existing pool",
			poolName: "test-pool",
			body: PoolRequest{
				DesiredRunning: 5,
				DesiredStopped: 10,
			},
			existing: &db.PoolConfig{
				PoolName:       "test-pool",
				DesiredRunning: 2,
				DesiredStopped: 3,
			},
			wantStatus: http.StatusOK,
		},
		{
			name:     "pool not found",
			poolName: "nonexistent",
			body: PoolRequest{
				DesiredRunning: 1,
			},
			wantStatus: http.StatusNotFound,
		},
		{
			name:     "preserves ephemeral flag",
			poolName: "ephemeral-pool",
			body: PoolRequest{
				DesiredRunning: 3,
			},
			existing: &db.PoolConfig{
				PoolName:  "ephemeral-pool",
				Ephemeral: true,
			},
			wantStatus: http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mockDB := newMockDB()
			if tt.existing != nil {
				mockDB.pools[tt.existing.PoolName] = tt.existing
			}
			mockDB.saveErr = tt.saveErr

			h := NewHandler(mockDB, nil, NewAuthMiddleware(""), config.DefaultHotPoolCaps())

			mux := http.NewServeMux()
			mux.HandleFunc("PUT /api/pools/{name}", h.UpdatePool)

			body, _ := json.Marshal(tt.body)
			req := httptest.NewRequest(http.MethodPut, "/api/pools/"+tt.poolName, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()

			mux.ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tt.wantStatus)
			}

			if tt.wantStatus == http.StatusOK && tt.existing != nil && tt.existing.Ephemeral {
				saved := mockDB.pools[tt.poolName]
				if !saved.Ephemeral {
					t.Error("ephemeral flag was not preserved")
				}
			}
		})
	}
}

func TestDeletePool(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		poolName   string
		existing   *db.PoolConfig
		deleteErr  error
		wantStatus int
	}{
		{
			name:     "delete ephemeral pool",
			poolName: "ephemeral-pool",
			existing: &db.PoolConfig{
				PoolName:  "ephemeral-pool",
				Ephemeral: true,
			},
			wantStatus: http.StatusNoContent,
		},
		{
			name:     "cannot delete non-ephemeral pool",
			poolName: "persistent-pool",
			existing: &db.PoolConfig{
				PoolName:  "persistent-pool",
				Ephemeral: false,
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "pool not found",
			poolName:   "nonexistent",
			wantStatus: http.StatusNotFound,
		},
		{
			name:     "database error",
			poolName: "ephemeral-pool",
			existing: &db.PoolConfig{
				PoolName:  "ephemeral-pool",
				Ephemeral: true,
			},
			deleteErr:  errors.New("db error"),
			wantStatus: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mockDB := newMockDB()
			if tt.existing != nil {
				mockDB.pools[tt.existing.PoolName] = tt.existing
			}
			mockDB.deleteErr = tt.deleteErr

			h := NewHandler(mockDB, nil, NewAuthMiddleware(""), config.DefaultHotPoolCaps())

			mux := http.NewServeMux()
			mux.HandleFunc("DELETE /api/pools/{name}", h.DeletePool)

			req := httptest.NewRequest(http.MethodDelete, "/api/pools/"+tt.poolName, nil)
			rec := httptest.NewRecorder()

			mux.ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tt.wantStatus)
			}

			if tt.wantStatus == http.StatusNoContent {
				if len(mockDB.deleteCalls) != 1 || mockDB.deleteCalls[0] != tt.poolName {
					t.Error("delete was not called correctly")
				}
			}
		})
	}
}

func TestValidatePoolRequest(t *testing.T) {
	t.Parallel()

	h := NewHandler(nil, nil, NewAuthMiddleware(""), config.DefaultHotPoolCaps())

	tests := []struct {
		name     string
		req      PoolRequest
		isCreate bool
		wantErr  bool
	}{
		{
			name:     "valid create request",
			req:      PoolRequest{PoolName: "valid-pool", DesiredRunning: 1},
			isCreate: true,
			wantErr:  false,
		},
		{
			name:     "pool name with underscore",
			req:      PoolRequest{PoolName: "valid_pool", DesiredRunning: 1},
			isCreate: true,
			wantErr:  false,
		},
		{
			name:     "pool name starting with number",
			req:      PoolRequest{PoolName: "1pool", DesiredRunning: 1},
			isCreate: true,
			wantErr:  false,
		},
		{
			name:     "pool name with spaces",
			req:      PoolRequest{PoolName: "invalid pool"},
			isCreate: true,
			wantErr:  true,
		},
		{
			name:     "pool name starting with hyphen",
			req:      PoolRequest{PoolName: "-invalid"},
			isCreate: true,
			wantErr:  true,
		},
		{
			name:     "cpu_min greater than cpu_max",
			req:      PoolRequest{PoolName: "test", CPUMin: 8, CPUMax: 4},
			isCreate: true,
			wantErr:  true,
		},
		{
			name:     "ram_min greater than ram_max",
			req:      PoolRequest{PoolName: "test", RAMMin: 16, RAMMax: 8},
			isCreate: true,
			wantErr:  true,
		},
		{
			name: "valid schedule",
			req: PoolRequest{
				PoolName: "test",
				Schedules: []ScheduleRequest{
					{Name: "business-hours", StartHour: 9, EndHour: 17, DaysOfWeek: []int{1, 2, 3, 4, 5}},
				},
			},
			isCreate: true,
			wantErr:  false,
		},
		{
			name: "invalid schedule hour",
			req: PoolRequest{
				PoolName: "test",
				Schedules: []ScheduleRequest{
					{Name: "invalid", StartHour: 25},
				},
			},
			isCreate: true,
			wantErr:  true,
		},
		{
			name: "invalid schedule day",
			req: PoolRequest{
				PoolName: "test",
				Schedules: []ScheduleRequest{
					{Name: "invalid", DaysOfWeek: []int{7}},
				},
			},
			isCreate: true,
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := h.validatePoolRequest(&tt.req, tt.isCreate)
			if (err != nil) != tt.wantErr {
				t.Errorf("validatePoolRequest() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestCreatePoolContentType(t *testing.T) {
	t.Parallel()

	mockDB := newMockDB()
	h := NewHandler(mockDB, nil, NewAuthMiddleware(""), config.DefaultHotPoolCaps())

	body := []byte(`{"pool_name": "test-pool"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/pools", bytes.NewReader(body))
	// No Content-Type header set
	rec := httptest.NewRecorder()

	h.CreatePool(rec, req)

	if rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusUnsupportedMediaType)
	}
}

func TestPoolDiff(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		old     *db.PoolConfig
		updated *db.PoolConfig
		want    string
	}{
		{
			name:    "no changes",
			old:     &db.PoolConfig{PoolName: "p", DesiredRunning: 2},
			updated: &db.PoolConfig{PoolName: "p", DesiredRunning: 2},
			want:    "none",
		},
		{
			name:    "single field change",
			old:     &db.PoolConfig{PoolName: "p", DesiredRunning: 2},
			updated: &db.PoolConfig{PoolName: "p", DesiredRunning: 5},
			want:    "desired_running: 2 -> 5",
		},
		{
			name: "multiple field changes",
			old: &db.PoolConfig{
				PoolName:       "p",
				DesiredRunning: 1,
				Arch:           "arm64",
				CPUMin:         2,
			},
			updated: &db.PoolConfig{
				PoolName:       "p",
				DesiredRunning: 3,
				Arch:           "amd64",
				CPUMin:         4,
			},
			want: "desired_running: 1 -> 3; arch: \"arm64\" -> \"amd64\"; cpu_min: 2 -> 4",
		},
		{
			name:    "schedule count change",
			old:     &db.PoolConfig{PoolName: "p", Schedules: []db.PoolSchedule{{Name: "a"}}},
			updated: &db.PoolConfig{PoolName: "p", Schedules: []db.PoolSchedule{{Name: "a"}, {Name: "b"}}},
			want:    "schedules: 1 -> 2 entries",
		},
		{
			name:    "families change",
			old:     &db.PoolConfig{PoolName: "p", Families: []string{"c7g"}},
			updated: &db.PoolConfig{PoolName: "p", Families: []string{"c7g", "m7g"}},
			want:    "families: [c7g] -> [c7g m7g]",
		},
		{
			name:    "families reorder is not a change",
			old:     &db.PoolConfig{PoolName: "p", Families: []string{"m7g", "c7g"}},
			updated: &db.PoolConfig{PoolName: "p", Families: []string{"c7g", "m7g"}},
			want:    "none",
		},
		{
			name: "schedule content change same count",
			old: &db.PoolConfig{PoolName: "p", Schedules: []db.PoolSchedule{
				{Name: "biz", StartHour: 9, EndHour: 17},
			}},
			updated: &db.PoolConfig{PoolName: "p", Schedules: []db.PoolSchedule{
				{Name: "biz", StartHour: 8, EndHour: 18},
			}},
			want: "schedules: 1 -> 1 entries",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := poolDiff(tt.old, tt.updated)
			if got != tt.want {
				t.Errorf("poolDiff() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCreatePool_PersistsAuditEntry(t *testing.T) {
	t.Parallel()

	mockDB := newMockDB()
	auditDB := &mockAuditDB{}
	h := NewHandler(mockDB, auditDB, NewAuthMiddleware(""), config.DefaultHotPoolCaps())

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/pools", h.CreatePool)

	body, _ := json.Marshal(PoolRequest{PoolName: "audited-pool", DesiredRunning: 1})
	req := httptest.NewRequest(http.MethodPost, "/api/pools", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	ctx := context.WithValue(req.Context(), UserContextKey, UserInfo{Username: "carol"})
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d, body: %s", rec.Code, http.StatusCreated, rec.Body.String())
	}
	if len(auditDB.entries) != 1 {
		t.Fatalf("got %d persisted audit entries, want 1", len(auditDB.entries))
	}
	entry := auditDB.entries[0]
	if entry.User != "carol" || entry.Action != "pool.create" || entry.Target != "audited-pool" || entry.Result != "success" {
		t.Errorf("entry = %+v, want user=carol action=pool.create target=audited-pool result=success", entry)
	}
}

func TestCreatePool_AuditPersistenceFailureDoesNotFailRequest(t *testing.T) {
	t.Parallel()

	mockDB := newMockDB()
	auditDB := &mockAuditDB{err: errors.New("dynamodb unavailable")}
	h := NewHandler(mockDB, auditDB, NewAuthMiddleware(""), config.DefaultHotPoolCaps())

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/pools", h.CreatePool)

	body, _ := json.Marshal(PoolRequest{PoolName: "still-created", DesiredRunning: 1})
	req := httptest.NewRequest(http.MethodPost, "/api/pools", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Errorf("status = %d, want %d -- audit persistence failure must not fail the request", rec.Code, http.StatusCreated)
	}
	if mockDB.pools["still-created"] == nil {
		t.Error("pool should still be created despite audit persistence failure")
	}
}

// TestCreatePool_SkipsPersistenceWhenTableUnset covers the production
// wiring shape: main.go always passes the shared *db.Client as AuditDB,
// whether or not RUNS_FLEET_AUDIT_TABLE is set. recordAdminAction must
// check HasAuditTable rather than assume an unconfigured table means a
// nil AuditDB, or every admin action would attempt (and fail) a
// RecordAudit call it should have skipped entirely.
func TestCreatePool_SkipsPersistenceWhenTableUnset(t *testing.T) {
	t.Parallel()

	mockDB := newMockDB()
	auditDB := &mockAuditDB{tableUnset: true}
	h := NewHandler(mockDB, auditDB, NewAuthMiddleware(""), config.DefaultHotPoolCaps())

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/pools", h.CreatePool)

	body, _ := json.Marshal(PoolRequest{PoolName: "no-audit-table", DesiredRunning: 1})
	req := httptest.NewRequest(http.MethodPost, "/api/pools", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusCreated)
	}
	if len(auditDB.entries) != 0 {
		t.Errorf("got %d persisted audit entries, want 0 -- RecordAudit should not be attempted when the table is unset", len(auditDB.entries))
	}
}

func TestUpdatePoolContentType(t *testing.T) {
	t.Parallel()

	mockDB := newMockDB()
	mockDB.pools["test-pool"] = &db.PoolConfig{PoolName: "test-pool"}
	h := NewHandler(mockDB, nil, NewAuthMiddleware(""), config.DefaultHotPoolCaps())

	mux := http.NewServeMux()
	mux.HandleFunc("PUT /api/pools/{name}", h.UpdatePool)

	body := []byte(`{"desired_running": 1}`)
	req := httptest.NewRequest(http.MethodPut, "/api/pools/test-pool", bytes.NewReader(body))
	// No Content-Type header set
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusUnsupportedMediaType)
	}
}

func TestGetPool_SurfacesReconcileFields(t *testing.T) {
	t.Parallel()

	reconciledAt := time.Date(2026, 7, 4, 9, 0, 0, 0, time.UTC)
	mockDB := newMockDB()
	mockDB.pools["warm-pool"] = &db.PoolConfig{
		PoolName:            "warm-pool",
		InstanceType:        "c7g.xlarge",
		LastReconcileAt:     reconciledAt,
		LastReconcileResult: resultSuccess,
	}

	h := NewHandler(mockDB, nil, NewAuthMiddleware(""), config.DefaultHotPoolCaps())
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/pools/{name}", h.GetPool)

	req := httptest.NewRequest(http.MethodGet, "/api/pools/warm-pool", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	var resp PoolResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if resp.LastReconcileResult != resultSuccess {
		t.Errorf("last_reconcile_result = %q, want success", resp.LastReconcileResult)
	}
	if resp.LastReconcileAt == nil || !resp.LastReconcileAt.Equal(reconciledAt) {
		t.Errorf("last_reconcile_at = %v, want %v", resp.LastReconcileAt, reconciledAt)
	}
}

func TestConfigToResponse_OmitsZeroReconcileTime(t *testing.T) {
	t.Parallel()

	h := NewHandler(newMockDB(), nil, NewAuthMiddleware(""), config.DefaultHotPoolCaps())
	resp := h.configToResponse(&db.PoolConfig{PoolName: "p"})
	if resp.LastReconcileAt != nil {
		t.Errorf("last_reconcile_at = %v, want nil for zero time", resp.LastReconcileAt)
	}
}

// The resolved targets ride alongside the configured ones rather than replacing
// them, so the edit form keeps prefilling from configuration.
func TestListPools_ServesEffectiveDesiredWhenReconciled(t *testing.T) {
	t.Parallel()

	effRunning, effStopped := 2, 3
	mockDB := newMockDB()
	mockDB.pools = map[string]*db.PoolConfig{
		"ephemeral-pool": {
			PoolName:                "ephemeral-pool",
			DesiredRunning:          0,
			DesiredStopped:          1,
			EffectiveDesiredRunning: &effRunning,
			EffectiveDesiredStopped: &effStopped,
		},
	}

	h := NewHandler(mockDB, nil, NewAuthMiddleware(""), config.DefaultHotPoolCaps())
	rec := httptest.NewRecorder()
	h.ListPools(rec, httptest.NewRequest(http.MethodGet, "/api/pools", nil))

	var resp struct {
		Pools []PoolResponse `json:"pools"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if len(resp.Pools) != 1 {
		t.Fatalf("pool count = %d, want 1", len(resp.Pools))
	}

	got := resp.Pools[0]
	if got.EffectiveDesiredRunning == nil || *got.EffectiveDesiredRunning != 2 {
		t.Errorf("effective_desired_running = %v, want 2", got.EffectiveDesiredRunning)
	}
	if got.EffectiveDesiredStopped == nil || *got.EffectiveDesiredStopped != 3 {
		t.Errorf("effective_desired_stopped = %v, want 3", got.EffectiveDesiredStopped)
	}
	if got.DesiredRunning != 0 || got.DesiredStopped != 1 {
		t.Errorf("configured desired = %d/%d, want the untouched seed 0/1", got.DesiredRunning, got.DesiredStopped)
	}
}

// A pool that has never reconciled must omit the keys entirely, so a client can
// tell "not yet known" from "the target is zero" and fall back to configuration.
func TestListPools_OmitsEffectiveDesiredForNeverReconciledPool(t *testing.T) {
	t.Parallel()

	mockDB := newMockDB()
	mockDB.pools = map[string]*db.PoolConfig{
		"fresh-pool": {PoolName: "fresh-pool", DesiredRunning: 0, DesiredStopped: 1},
	}

	h := NewHandler(mockDB, nil, NewAuthMiddleware(""), config.DefaultHotPoolCaps())
	rec := httptest.NewRecorder()
	h.ListPools(rec, httptest.NewRequest(http.MethodGet, "/api/pools", nil))

	body := rec.Body.String()
	if strings.Contains(body, "effective_desired_running") || strings.Contains(body, "effective_desired_stopped") {
		t.Errorf("body = %s, want the effective_desired_* keys omitted", body)
	}
}

type partialPoolStore struct{ *mockPoolDB }

func (m partialPoolStore) GetPoolConfig(ctx context.Context, name string) (*db.PoolConfig, error) {
	if name == "unreadable" {
		return nil, errors.New("lookup failed")
	}
	return m.mockPoolDB.GetPoolConfig(ctx, name)
}

func (partialPoolStore) GetPoolBusyInstanceIDs(context.Context, string) ([]string, error) {
	return nil, errors.New("lookup failed")
}

func TestPoolListReportsIncompleteLookups(t *testing.T) {
	store := partialPoolStore{newMockDB()}
	for _, name := range []string{"unreadable", "available"} {
		store.pools[name] = &db.PoolConfig{PoolName: name}
	}
	h := NewHandler(store, nil, NewAuthMiddleware(""), config.HotPoolCaps{})
	w := httptest.NewRecorder()
	h.ListPools(w, httptest.NewRequest("GET", "/api/pools", nil))
	if !strings.Contains(w.Body.String(), `"unavailable":["unreadable"]`) || !strings.Contains(w.Body.String(), `"busy_unknown":true`) {
		t.Fatal(w.Body.String())
	}
}
