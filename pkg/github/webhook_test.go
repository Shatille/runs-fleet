package github

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

const testWebhookSecret = "test-secret"

func TestValidateSignature(t *testing.T) {
	t.Parallel()

	secret := testWebhookSecret
	payload := []byte("test-payload")

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	validSignature := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	tests := []struct {
		name      string
		payload   []byte
		signature string
		secret    string
		wantErr   bool
	}{
		{
			name:      "Valid signature",
			payload:   payload,
			signature: validSignature,
			secret:    secret,
			wantErr:   false,
		},
		{
			name:      "Invalid signature",
			payload:   payload,
			signature: "sha256=invalid",
			secret:    secret,
			wantErr:   true,
		},
		{
			name:      "Wrong secret",
			payload:   payload,
			signature: validSignature,
			secret:    "wrong-secret",
			wantErr:   true,
		},
		{
			name:      "No secret configured",
			payload:   payload,
			signature: "sha256=anything",
			secret:    "",
			wantErr:   true,
		},
		{
			name:      "Malformed signature header",
			payload:   payload,
			signature: "invalid-format",
			secret:    secret,
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if err := ValidateSignature(tt.payload, tt.signature, tt.secret); (err != nil) != tt.wantErr {
				t.Errorf("ValidateSignature() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestParseWebhook(t *testing.T) {
	t.Parallel()

	secret := testWebhookSecret

	// Create a valid signature for a payload
	signPayload := func(payload []byte) string {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(payload)
		return "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}

	// Valid workflow_job event payload (minimal)
	validPayload := []byte(`{"action":"queued","workflow_job":{"id":123,"run_id":456,"labels":["self-hosted"]}}`)
	validSignature := signPayload(validPayload)

	tests := []struct {
		name        string
		event       string
		signature   string
		body        []byte
		wantErr     bool
		errContains string
	}{
		{
			name:      "valid workflow_job event",
			event:     "workflow_job",
			signature: validSignature,
			body:      validPayload,
			wantErr:   false,
		},
		{
			name:        "missing event header",
			event:       "",
			signature:   validSignature,
			body:        validPayload,
			wantErr:     true,
			errContains: "missing X-GitHub-Event",
		},
		{
			name:        "missing signature header",
			event:       "workflow_job",
			signature:   "",
			body:        validPayload,
			wantErr:     true,
			errContains: "invalid or missing signature",
		},
		{
			name:        "invalid signature prefix",
			event:       "workflow_job",
			signature:   "sha1=invalid",
			body:        validPayload,
			wantErr:     true,
			errContains: "invalid or missing signature",
		},
		{
			name:        "signature mismatch",
			event:       "workflow_job",
			signature:   "sha256=0000000000000000000000000000000000000000000000000000000000000000",
			body:        validPayload,
			wantErr:     true,
			errContains: "validation failed",
		},
		{
			name:        "invalid JSON payload",
			event:       "workflow_job",
			signature:   signPayload([]byte("not-json")),
			body:        []byte("not-json"),
			wantErr:     true,
			errContains: "invalid character",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(tt.body))
			if tt.event != "" {
				req.Header.Set("X-GitHub-Event", tt.event)
			}
			if tt.signature != "" {
				req.Header.Set("X-Hub-Signature-256", tt.signature)
			}

			result, err := ParseWebhook(req, secret)
			if (err != nil) != tt.wantErr {
				t.Errorf("ParseWebhook() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
				t.Errorf("ParseWebhook() error = %v, want error containing %q", err, tt.errContains)
			}
			if !tt.wantErr && result == nil {
				t.Error("ParseWebhook() returned nil for valid webhook")
			}
		})
	}
}

func TestParseWebhook_BodySizeLimit(t *testing.T) {
	t.Parallel()

	secret := testWebhookSecret

	// Create a payload that exceeds the size limit (1MB + 1 byte)
	largePayload := bytes.Repeat([]byte("a"), 1024*1024+1)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(largePayload)
	signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(largePayload))
	req.Header.Set("X-GitHub-Event", "workflow_job")
	req.Header.Set("X-Hub-Signature-256", signature)

	_, err := ParseWebhook(req, secret)
	if err == nil {
		t.Error("ParseWebhook() should reject oversized body")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("ParseWebhook() error should mention size limit, got: %v", err)
	}
}

func TestParseWebhook_ReadError(t *testing.T) {
	t.Parallel()

	secret := testWebhookSecret

	// Create a request with an erroring body
	req := httptest.NewRequest(http.MethodPost, "/webhook", &errorReader{})
	req.Header.Set("X-GitHub-Event", "workflow_job")
	req.Header.Set("X-Hub-Signature-256", "sha256=test")

	_, err := ParseWebhook(req, secret)
	if err == nil {
		t.Error("ParseWebhook() should return error on read failure")
	}
	if !strings.Contains(err.Error(), "failed to read") {
		t.Errorf("ParseWebhook() error should mention read failure, got: %v", err)
	}
}

// errorReader is an io.Reader that always returns an error.
type errorReader struct{}

func (e *errorReader) Read(_ []byte) (int, error) {
	return 0, io.ErrUnexpectedEOF
}

func TestParseLabels(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		labels  []string
		want    *JobConfig
		wantErr bool
	}{
		{
			name: "Standard label with CPU and arch",
			labels: []string{
				"self-hosted",
				"runs-fleet=12345/cpu=2/arch=arm64/pool=default",
			},
			want: &JobConfig{
				RunID: "12345",
				Pool:  "default",
				Spot:  true,
			},
			wantErr: false,
		},
		{
			name: "On-Demand instance",
			labels: []string{
				"runs-fleet=67890/cpu=4/arch=amd64/spot=false",
			},
			want: &JobConfig{
				RunID: "67890",
				Pool:  "",
				Spot:  false,
			},
			wantErr: false,
		},
		{
			name: "Large ARM instance",
			labels: []string{
				"runs-fleet=abc/cpu=8/arch=arm64",
			},
			want: &JobConfig{
				RunID: "abc",
				Spot:  true,
			},
			wantErr: false,
		},
		{
			name: "Marker only (no run-id, no spec)",
			labels: []string{
				"runs-fleet",
			},
			want: &JobConfig{
				RunID: "",
				Pool:  "",
				Spot:  true,
			},
			wantErr: false,
		},
		{
			name: "Marker with spec, no run-id",
			labels: []string{
				"runs-fleet/cpu=8/arch=arm64/pool=default/spot=false",
			},
			want: &JobConfig{
				RunID: "",
				Pool:  "default",
				Spot:  false,
			},
			wantErr: false,
		},
		{
			name: "Marker found among other labels",
			labels: []string{
				"self-hosted",
				"linux",
				"runs-fleet/cpu=4",
			},
			want: &JobConfig{
				RunID: "",
				Pool:  "",
				Spot:  true,
			},
			wantErr: false,
		},
		{
			name:    "Missing runs-fleet label",
			labels:  []string{"self-hosted", "linux"},
			want:    nil,
			wantErr: true,
		},
		{
			name:    "runs-fleet prefix in another label is not the marker",
			labels:  []string{"runs-fleet-foo", "runs-fleetish"},
			want:    nil,
			wantErr: true,
		},
		{
			name: "Legacy empty run-id marker only (run-id now optional)",
			labels: []string{
				"runs-fleet=",
			},
			want: &JobConfig{
				RunID: "",
				Pool:  "",
				Spot:  true,
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseLabels(tt.labels)
			if (err != nil) != tt.wantErr {
				t.Errorf("ParseLabels() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr {
				if got.RunID != tt.want.RunID {
					t.Errorf("ParseLabels() RunID = %v, want %v", got.RunID, tt.want.RunID)
				}
				if got.Pool != tt.want.Pool {
					t.Errorf("ParseLabels() Pool = %v, want %v", got.Pool, tt.want.Pool)
				}
				if got.Spot != tt.want.Spot {
					t.Errorf("ParseLabels() Spot = %v, want %v", got.Spot, tt.want.Spot)
				}
			}
		})
	}
}

// TestParseLabels_MarkerForms verifies that the spec is parsed identically
// across all three marker forms (legacy "runs-fleet=<run-id>/...", new
// "runs-fleet/...", and marker-only "runs-fleet"), and that RunID is only
// populated by the legacy form.
func TestParseLabels_MarkerForms(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		labels            []string
		wantRunID         string
		wantCPUMin        int
		wantCPUMax        int
		wantArch          string
		wantPool          string
		wantSpot          bool
		wantOriginalLabel string
	}{
		{
			name:              "legacy form carries run-id and spec",
			labels:            []string{"runs-fleet=12345/cpu=8/arch=arm64/pool=default/spot=false"},
			wantRunID:         "12345",
			wantCPUMin:        8,
			wantCPUMax:        16,
			wantArch:          "arm64",
			wantPool:          "default",
			wantSpot:          false,
			wantOriginalLabel: "runs-fleet=12345/cpu=8/arch=arm64/pool=default/spot=false",
		},
		{
			name:              "new form parses spec with no run-id",
			labels:            []string{"runs-fleet/cpu=8/arch=arm64/pool=default/spot=false"},
			wantRunID:         "",
			wantCPUMin:        8,
			wantCPUMax:        16,
			wantArch:          "arm64",
			wantPool:          "default",
			wantSpot:          false,
			wantOriginalLabel: "runs-fleet/cpu=8/arch=arm64/pool=default/spot=false",
		},
		{
			name:              "marker only yields defaults",
			labels:            []string{"runs-fleet"},
			wantRunID:         "",
			wantCPUMin:        2,
			wantCPUMax:        4,
			wantArch:          "",
			wantPool:          "",
			wantSpot:          true,
			wantOriginalLabel: "runs-fleet",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseLabels(tt.labels)
			if err != nil {
				t.Fatalf("ParseLabels() error = %v", err)
			}
			if got.RunID != tt.wantRunID {
				t.Errorf("RunID = %q, want %q", got.RunID, tt.wantRunID)
			}
			if got.CPUMin != tt.wantCPUMin {
				t.Errorf("CPUMin = %d, want %d", got.CPUMin, tt.wantCPUMin)
			}
			if got.CPUMax != tt.wantCPUMax {
				t.Errorf("CPUMax = %d, want %d", got.CPUMax, tt.wantCPUMax)
			}
			if got.Arch != tt.wantArch {
				t.Errorf("Arch = %q, want %q", got.Arch, tt.wantArch)
			}
			if got.Pool != tt.wantPool {
				t.Errorf("Pool = %q, want %q", got.Pool, tt.wantPool)
			}
			if got.Spot != tt.wantSpot {
				t.Errorf("Spot = %v, want %v", got.Spot, tt.wantSpot)
			}
			if got.OriginalLabel != tt.wantOriginalLabel {
				t.Errorf("OriginalLabel = %q, want %q", got.OriginalLabel, tt.wantOriginalLabel)
			}
		})
	}
}

func TestParseLabels_FlexibleSpecs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		labels            []string
		wantCPUMin        int
		wantCPUMax        int
		wantRAMMin        float64
		wantRAMMax        float64
		wantArch          string
		wantFamilies      []string
		wantInstanceTypes int // minimum number of instance types expected
		wantErr           bool
	}{
		{
			name: "Simple CPU spec (defaults to 2x range)",
			labels: []string{
				"runs-fleet=12345/cpu=4/arch=arm64",
			},
			wantCPUMin:        4,
			wantCPUMax:        8, // Defaults to 2x CPUMin for bounded diversification
			wantArch:          "arm64",
			wantInstanceTypes: 2, // Matches 4 and 8 vCPU instances
		},
		{
			name: "CPU range",
			labels: []string{
				"runs-fleet=12345/cpu=4+16/arch=arm64",
			},
			wantCPUMin:        4,
			wantCPUMax:        16,
			wantArch:          "arm64",
			wantInstanceTypes: 3, // Should match multiple instance sizes
		},
		{
			name: "CPU and RAM range",
			labels: []string{
				"runs-fleet=12345/cpu=4+8/ram=8+32/arch=arm64",
			},
			wantCPUMin:        4,
			wantCPUMax:        8,
			wantRAMMin:        8,
			wantRAMMax:        32,
			wantArch:          "arm64",
			wantInstanceTypes: 2,
		},
		{
			name: "With family filter",
			labels: []string{
				"runs-fleet=12345/cpu=4+8/family=c7g/arch=arm64",
			},
			wantCPUMin:        4,
			wantCPUMax:        8,
			wantArch:          "arm64",
			wantFamilies:      []string{"c7g"},
			wantInstanceTypes: 2,
		},
		{
			name: "Multiple families",
			labels: []string{
				"runs-fleet=12345/cpu=4+8/family=c7g+m7g/arch=arm64",
			},
			wantCPUMin:        4,
			wantCPUMax:        8,
			wantArch:          "arm64",
			wantFamilies:      []string{"c7g", "m7g"},
			wantInstanceTypes: 4, // 2 sizes x 2 families
		},
		{
			name: "amd64 architecture (defaults to 2x range)",
			labels: []string{
				"runs-fleet=12345/cpu=4/arch=amd64",
			},
			wantCPUMin:        4,
			wantCPUMax:        8, // Defaults to 2x CPUMin
			wantArch:          "amd64",
			wantInstanceTypes: 2, // Matches 4 and 8 vCPU instances
		},
		{
			name: "With other options (defaults to 2x range)",
			labels: []string{
				"runs-fleet=12345/cpu=4/arch=arm64/spot=false/private=true/pool=mypool",
			},
			wantCPUMin:        4,
			wantCPUMax:        8, // Defaults to 2x CPUMin
			wantArch:          "arm64",
			wantInstanceTypes: 2, // Matches 4 and 8 vCPU instances
		},
		{
			name: "Empty arch (defaults to 2x range)",
			labels: []string{
				"runs-fleet=12345/cpu=4",
			},
			wantCPUMin:        4,
			wantCPUMax:        8, // Defaults to 2x CPUMin
			wantArch:          "",
			wantInstanceTypes: 2, // Matches 4 and 8 vCPU instances across architectures
		},
		{
			name: "No matching instances",
			labels: []string{
				"runs-fleet=12345/cpu=1000/arch=arm64",
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseLabels(tt.labels)
			if (err != nil) != tt.wantErr {
				t.Errorf("ParseLabels() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr {
				return
			}

			if got.CPUMin != tt.wantCPUMin {
				t.Errorf("ParseLabels() CPUMin = %d, want %d", got.CPUMin, tt.wantCPUMin)
			}
			if got.CPUMax != tt.wantCPUMax {
				t.Errorf("ParseLabels() CPUMax = %d, want %d", got.CPUMax, tt.wantCPUMax)
			}
			if got.RAMMin != tt.wantRAMMin {
				t.Errorf("ParseLabels() RAMMin = %f, want %f", got.RAMMin, tt.wantRAMMin)
			}
			if got.RAMMax != tt.wantRAMMax {
				t.Errorf("ParseLabels() RAMMax = %f, want %f", got.RAMMax, tt.wantRAMMax)
			}
			if got.Arch != tt.wantArch {
				t.Errorf("ParseLabels() Arch = %s, want %s", got.Arch, tt.wantArch)
			}
			if tt.wantFamilies != nil {
				if len(got.Families) != len(tt.wantFamilies) {
					t.Errorf("ParseLabels() Families = %v, want %v", got.Families, tt.wantFamilies)
				}
			}
			if tt.wantInstanceTypes > 0 && len(got.InstanceTypes) < tt.wantInstanceTypes {
				t.Errorf("ParseLabels() InstanceTypes has %d types, want at least %d", len(got.InstanceTypes), tt.wantInstanceTypes)
			}
			// Verify primary instance type is set
			if got.InstanceType == "" {
				t.Error("ParseLabels() InstanceType is empty")
			}
		})
	}
}

func TestParseLabels_DefaultFamiliesExcludeBurstable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		labels          []string
		wantContainsT3  bool
		wantContainsT4g bool
	}{
		{
			name:   "amd64 default (benchmarked shape)",
			labels: []string{"runs-fleet/cpu=2/arch=amd64"},
		},
		{
			name:   "arm64 default",
			labels: []string{"runs-fleet/cpu=2/arch=arm64"},
		},
		{
			name:   "bare (no arch)",
			labels: []string{"runs-fleet/cpu=2"},
		},
		{
			name:           "explicit family=t3 opt-in",
			labels:         []string{"runs-fleet/cpu=2/arch=amd64/family=t3"},
			wantContainsT3: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseLabels(tt.labels)
			if err != nil {
				t.Fatalf("ParseLabels() error = %v", err)
			}
			if len(got.InstanceTypes) == 0 {
				t.Fatal("ParseLabels() InstanceTypes is empty")
			}

			hasT3, hasT4g := false, false
			for _, typ := range got.InstanceTypes {
				if strings.HasPrefix(typ, "t3.") {
					hasT3 = true
				}
				if strings.HasPrefix(typ, "t4g.") {
					hasT4g = true
				}
			}
			if hasT3 != tt.wantContainsT3 {
				t.Errorf("ParseLabels() t3 present = %v, want %v (types %v)", hasT3, tt.wantContainsT3, got.InstanceTypes)
			}
			if hasT4g != tt.wantContainsT4g {
				t.Errorf("ParseLabels() t4g present = %v, want %v (types %v)", hasT4g, tt.wantContainsT4g, got.InstanceTypes)
			}
			if tt.wantContainsT3 && !slices.Contains(got.InstanceTypes, "t3.medium") {
				t.Errorf("ParseLabels() family=t3 should resolve t3.medium, got %v", got.InstanceTypes)
			}
			if !tt.wantContainsT3 && !tt.wantContainsT4g {
				if strings.HasPrefix(got.InstanceType, "t3.") || strings.HasPrefix(got.InstanceType, "t4g.") {
					t.Errorf("ParseLabels() primary InstanceType is burstable %q", got.InstanceType)
				}
			}
		})
	}
}

//nolint:dupl // Similar structure to TestParseRangeFloat but tests different types
func TestParseRange(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input   string
		wantMin int
		wantMax int
		wantErr bool
	}{
		{"4", 4, 0, false},
		{"4+16", 4, 16, false},
		{"2+8", 2, 8, false},
		{"0", 0, 0, false},
		{"", 0, 0, false},
		{"abc", 0, 0, true},
		{"4+abc", 0, 0, true},
		{"abc+16", 0, 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			t.Parallel()

			gotMin, gotMax, err := parseRange(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseRange(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
				return
			}
			if !tt.wantErr {
				if gotMin != tt.wantMin {
					t.Errorf("parseRange(%q) min = %d, want %d", tt.input, gotMin, tt.wantMin)
				}
				if gotMax != tt.wantMax {
					t.Errorf("parseRange(%q) max = %d, want %d", tt.input, gotMax, tt.wantMax)
				}
			}
		})
	}
}

//nolint:dupl // Similar structure to TestParseRange but tests different types
func TestParseRangeFloat(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input   string
		wantMin float64
		wantMax float64
		wantErr bool
	}{
		{"8", 8, 0, false},
		{"8+32", 8, 32, false},
		{"16.5+64", 16.5, 64, false},
		{"0", 0, 0, false},
		{"", 0, 0, false},
		{"abc", 0, 0, true},
		{"8+abc", 0, 0, true},
		{"abc+32", 0, 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			t.Parallel()

			gotMin, gotMax, err := parseRangeFloat(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseRangeFloat(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
				return
			}
			if !tt.wantErr {
				if gotMin != tt.wantMin {
					t.Errorf("parseRangeFloat(%q) min = %f, want %f", tt.input, gotMin, tt.wantMin)
				}
				if gotMax != tt.wantMax {
					t.Errorf("parseRangeFloat(%q) max = %f, want %f", tt.input, gotMax, tt.wantMax)
				}
			}
		})
	}
}

func TestParseLabels_InvalidValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		labels []string
	}{
		{
			name:   "Invalid CPU value",
			labels: []string{"runs-fleet=12345/cpu=abc/arch=arm64"},
		},
		{
			name:   "Invalid CPU max value",
			labels: []string{"runs-fleet=12345/cpu=4+abc/arch=arm64"},
		},
		{
			name:   "Invalid RAM value",
			labels: []string{"runs-fleet=12345/ram=abc/arch=arm64"},
		},
		{
			name:   "Invalid RAM max value",
			labels: []string{"runs-fleet=12345/ram=8+abc/arch=arm64"},
		},
		{
			name:   "Invalid disk value (non-numeric)",
			labels: []string{"runs-fleet=12345/cpu=2/arch=arm64/disk=abc"},
		},
		{
			name:   "Invalid disk value (zero)",
			labels: []string{"runs-fleet=12345/cpu=2/arch=arm64/disk=0"},
		},
		{
			name:   "Invalid disk value (too large)",
			labels: []string{"runs-fleet=12345/cpu=2/arch=arm64/disk=65000"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := ParseLabels(tt.labels)
			if err == nil {
				t.Errorf("ParseLabels() expected error for invalid input, got nil")
			}
		})
	}
}

func TestParseLabels_Storage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		labels         []string
		wantStorageGiB int
		wantErr        bool
	}{
		{
			name:           "Custom disk size",
			labels:         []string{"runs-fleet=12345/cpu=2/arch=arm64/disk=100"},
			wantStorageGiB: 100,
		},
		{
			name:           "Large disk size",
			labels:         []string{"runs-fleet=12345/cpu=4/arch=arm64/disk=500"},
			wantStorageGiB: 500,
		},
		{
			name:           "Maximum valid size (16 TiB gp3 limit)",
			labels:         []string{"runs-fleet=12345/cpu=2/arch=arm64/disk=16384"},
			wantStorageGiB: 16384,
		},
		{
			name:           "Minimum valid size",
			labels:         []string{"runs-fleet=12345/cpu=2/arch=arm64/disk=1"},
			wantStorageGiB: 1,
		},
		{
			name:           "No disk specified (default)",
			labels:         []string{"runs-fleet=12345/cpu=2/arch=arm64"},
			wantStorageGiB: 0,
		},
		{
			name:           "Disk with other options",
			labels:         []string{"runs-fleet=12345/cpu=4/arch=amd64/disk=200/spot=false/pool=ci"},
			wantStorageGiB: 200,
		},
		{
			name:           "Flexible spec with disk",
			labels:         []string{"runs-fleet=12345/cpu=4/arch=arm64/disk=150"},
			wantStorageGiB: 150,
		},
		{
			name:           "Flexible spec CPU range with disk",
			labels:         []string{"runs-fleet=12345/cpu=4+8/ram=8+32/arch=arm64/disk=300"},
			wantStorageGiB: 300,
		},
		{
			name:           "Flexible spec no arch with disk",
			labels:         []string{"runs-fleet=12345/cpu=4/disk=250"},
			wantStorageGiB: 250,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseLabels(tt.labels)
			if (err != nil) != tt.wantErr {
				t.Errorf("ParseLabels() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && got.StorageGiB != tt.wantStorageGiB {
				t.Errorf("ParseLabels() StorageGiB = %v, want %v", got.StorageGiB, tt.wantStorageGiB)
			}
		})
	}
}

func TestParseLabels_Generation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		labels            []string
		wantGen           int
		wantInstanceTypes []string
		wantErr           bool
	}{
		{
			name:              "Gen 8 ARM64",
			labels:            []string{"runs-fleet=12345/cpu=4/arch=arm64/gen=8"},
			wantGen:           8,
			wantInstanceTypes: []string{"c8g.xlarge", "m8g.xlarge"},
		},
		{
			name:              "Gen 7 ARM64",
			labels:            []string{"runs-fleet=12345/cpu=4/arch=arm64/gen=7"},
			wantGen:           7,
			wantInstanceTypes: []string{"c7g.xlarge", "m7g.xlarge"},
		},
		{
			name:              "Gen 7 amd64",
			labels:            []string{"runs-fleet=12345/cpu=4/arch=amd64/gen=7"},
			wantGen:           7,
			wantInstanceTypes: []string{"c7i.xlarge", "m7i.xlarge"},
		},
		{
			name:    "No gen (defaults to 0, any generation)",
			labels:  []string{"runs-fleet=12345/cpu=4/arch=arm64"},
			wantGen: 0,
		},
		{
			name:    "Invalid gen value (non-numeric)",
			labels:  []string{"runs-fleet=12345/cpu=4/arch=arm64/gen=abc"},
			wantErr: true,
		},
		{
			name:    "Invalid gen value (zero)",
			labels:  []string{"runs-fleet=12345/cpu=4/arch=arm64/gen=0"},
			wantErr: true,
		},
		{
			name:    "Invalid gen value (negative)",
			labels:  []string{"runs-fleet=12345/cpu=4/arch=arm64/gen=-1"},
			wantErr: true,
		},
		{
			name:    "Invalid gen value (too large)",
			labels:  []string{"runs-fleet=12345/cpu=4/arch=arm64/gen=11"},
			wantErr: true,
		},
		{
			name:    "Gen 3 amd64 (only burstable t3, excluded from defaults)",
			labels:  []string{"runs-fleet=12345/cpu=4/arch=amd64/gen=3"},
			wantErr: true,
		},
		{
			name:    "Gen 4 arm64 (only burstable t4g, excluded from defaults)",
			labels:  []string{"runs-fleet=12345/cpu=4/arch=arm64/gen=4"},
			wantErr: true,
		},
		{
			name:              "Gen 8 amd64",
			labels:            []string{"runs-fleet/cpu=4/arch=amd64/gen=8"},
			wantGen:           8,
			wantInstanceTypes: []string{"c8i.xlarge", "m8i.xlarge", "c8a.xlarge", "m8a.xlarge"},
		},
		{
			name:              "Gen 9 ARM64",
			labels:            []string{"runs-fleet/cpu=4/arch=arm64/gen=9"},
			wantGen:           9,
			wantInstanceTypes: []string{"c9g.xlarge", "m9g.xlarge"},
		},
		{
			name:              "New-generation families by name",
			labels:            []string{"runs-fleet/cpu=4/family=r8a+m9g"},
			wantInstanceTypes: []string{"r8a.xlarge", "m9g.xlarge"},
		},
		{
			name:              "Gen with family filter",
			labels:            []string{"runs-fleet=12345/cpu=4/arch=arm64/gen=8/family=c8g"},
			wantGen:           8,
			wantInstanceTypes: []string{"c8g.xlarge"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseLabels(tt.labels)
			if (err != nil) != tt.wantErr {
				t.Errorf("ParseLabels() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr {
				return
			}

			if got.Gen != tt.wantGen {
				t.Errorf("ParseLabels() Gen = %d, want %d", got.Gen, tt.wantGen)
			}

			for _, wantType := range tt.wantInstanceTypes {
				found := false
				for _, gotType := range got.InstanceTypes {
					if gotType == wantType {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("ParseLabels() InstanceTypes missing %q, got %v", wantType, got.InstanceTypes)
				}
			}
		})
	}
}

func TestParseLabels_OriginalLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		labels            []string
		wantOriginalLabel string
	}{
		{
			name:              "Flexible CPU spec",
			labels:            []string{"runs-fleet=67890/cpu=2"},
			wantOriginalLabel: "runs-fleet=67890/cpu=2",
		},
		{
			name:              "Flexible CPU with arch",
			labels:            []string{"runs-fleet=11111/cpu=4+8/arch=arm64"},
			wantOriginalLabel: "runs-fleet=11111/cpu=4+8/arch=arm64",
		},
		{
			name:              "With multiple labels",
			labels:            []string{"self-hosted", "linux", "runs-fleet=22222/cpu=2/pool=default"},
			wantOriginalLabel: "runs-fleet=22222/cpu=2/pool=default",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseLabels(tt.labels)
			if err != nil {
				t.Errorf("ParseLabels() error = %v", err)
				return
			}
			if got.OriginalLabel != tt.wantOriginalLabel {
				t.Errorf("ParseLabels() OriginalLabel = %q, want %q", got.OriginalLabel, tt.wantOriginalLabel)
			}
		})
	}
}

func TestParseLabelsWithAliases(t *testing.T) {
	t.Parallel()

	// Heterogeneous rules: distinct vocabularies, capture styles (${n}, named),
	// arch synonyms, range/disk/spot specs — the engine is general, not tied to
	// any one runner system's naming convention.
	const aliasJSON = `[
		{"match":"^ci-(\\d+)x-(amd64|arm64)$","regex":true,"spec":"cpu=${1}+${1}/arch=${2}"},
		{"match":"^builder-(?P<arch>amd64|arm64)-(?P<size>\\d+)$","regex":true,"spec":"cpu=${size}/arch=${arch}"},
		{"match":"^amd-(\\d+)$","regex":true,"spec":"cpu=${1}/arch=x64"},
		{"match":"gpu-large","spec":"cpu=16/arch=amd64/disk=200"},
		{"match":"release-runner","spec":"cpu=8/arch=arm64/spot=false"}
	]`
	resolver, err := ParseAliasRules(aliasJSON)
	if err != nil {
		t.Fatalf("ParseAliasRules() unexpected error: %v", err)
	}

	tests := []struct {
		name              string
		labels            []string
		wantErr           bool
		wantOriginalLabel string
		wantCPUMin        int
		wantCPUMax        int
		wantArch          string
		wantStorageGiB    int
		wantSpot          bool
		wantAliasLabel    string // empty when the job used a native marker
	}{
		{
			name:              "regex numeric capture pins cpu range",
			labels:            []string{"ci-8x-arm64"},
			wantOriginalLabel: "ci-8x-arm64",
			wantCPUMin:        8,
			wantCPUMax:        8,
			wantArch:          ArchARM64,
			wantSpot:          true,
			wantAliasLabel:    "ci-8x-arm64",
		},
		{
			name:              "regex named captures",
			labels:            []string{"builder-amd64-16"},
			wantOriginalLabel: "builder-amd64-16",
			wantCPUMin:        16,
			wantCPUMax:        32, // cpu=16 with no max defaults to 2x
			wantArch:          ArchAMD64,
			wantSpot:          true,
			wantAliasLabel:    "builder-amd64-16",
		},
		{
			name:              "alias spec emitting x64 normalizes to amd64",
			labels:            []string{"amd-4"},
			wantOriginalLabel: "amd-4",
			wantCPUMin:        4,
			wantCPUMax:        8,
			wantArch:          ArchAMD64,
			wantSpot:          true,
			wantAliasLabel:    "amd-4",
		},
		{
			name:              "alias matched within array ignores github default labels",
			labels:            []string{"self-hosted", "linux", "ci-4x-arm64"},
			wantOriginalLabel: "ci-4x-arm64",
			wantCPUMin:        4,
			wantCPUMax:        4,
			wantArch:          ArchARM64,
			wantSpot:          true,
			wantAliasLabel:    "ci-4x-arm64",
		},
		{
			name:              "literal alias resolves spec with disk",
			labels:            []string{"gpu-large"},
			wantOriginalLabel: "gpu-large",
			wantCPUMin:        16,
			wantCPUMax:        32,
			wantArch:          ArchAMD64,
			wantStorageGiB:    200,
			wantSpot:          true,
			wantAliasLabel:    "gpu-large",
		},
		{
			name:              "literal alias can force on-demand",
			labels:            []string{"release-runner"},
			wantOriginalLabel: "release-runner",
			wantCPUMin:        8,
			wantCPUMax:        16, // cpu=8 with no max defaults to 2x
			wantArch:          ArchARM64,
			wantSpot:          false,
			wantAliasLabel:    "release-runner",
		},
		{
			name:              "runs-fleet marker takes precedence over alias",
			labels:            []string{"ci-8x-arm64", "runs-fleet/cpu=2/arch=amd64"},
			wantOriginalLabel: "runs-fleet/cpu=2/arch=amd64",
			wantCPUMin:        2,
			wantCPUMax:        4,
			wantArch:          ArchAMD64,
			wantSpot:          true,
			wantAliasLabel:    "", // native marker: not aliased
		},
		{
			name:    "no marker and no alias match is rejected",
			labels:  []string{"self-hosted", "ubuntu-latest"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseLabelsWithAliases(tt.labels, resolver)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseLabelsWithAliases() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if got.OriginalLabel != tt.wantOriginalLabel {
				t.Errorf("OriginalLabel = %q, want %q", got.OriginalLabel, tt.wantOriginalLabel)
			}
			if got.CPUMin != tt.wantCPUMin {
				t.Errorf("CPUMin = %d, want %d", got.CPUMin, tt.wantCPUMin)
			}
			if got.CPUMax != tt.wantCPUMax {
				t.Errorf("CPUMax = %d, want %d", got.CPUMax, tt.wantCPUMax)
			}
			if got.Arch != tt.wantArch {
				t.Errorf("Arch = %q, want %q", got.Arch, tt.wantArch)
			}
			if got.StorageGiB != tt.wantStorageGiB {
				t.Errorf("StorageGiB = %d, want %d", got.StorageGiB, tt.wantStorageGiB)
			}
			if got.Spot != tt.wantSpot {
				t.Errorf("Spot = %v, want %v", got.Spot, tt.wantSpot)
			}
			if got.AliasLabel != tt.wantAliasLabel {
				t.Errorf("AliasLabel = %q, want %q", got.AliasLabel, tt.wantAliasLabel)
			}
			if len(got.InstanceTypes) == 0 {
				t.Error("InstanceTypes is empty; alias spec did not resolve instance types")
			}
		})
	}
}

func TestParseLabelsWithAliases_InvalidExpansion(t *testing.T) {
	t.Parallel()

	// A regex rule passes startup validation (capture specs are validated
	// lazily), but a matching label can expand to an out-of-range spec. Parsing
	// must fail at job time rather than silently mis-sizing the runner.
	resolver, err := ParseAliasRules(`[{"match":"^bigdisk-(\\d+)$","regex":true,"spec":"disk=${1}/arch=arm64"}]`)
	if err != nil {
		t.Fatalf("ParseAliasRules() unexpected error: %v", err)
	}

	if _, err := ParseLabelsWithAliases([]string{"bigdisk-99999"}, resolver); err == nil {
		t.Error("ParseLabelsWithAliases() should error when an alias expands to an out-of-range spec")
	}
}

func TestParseLabelsWithAliases_NilResolverMatchesParseLabels(t *testing.T) {
	t.Parallel()

	labels := []string{"gpu-large"}
	if _, err := ParseLabelsWithAliases(labels, nil); err == nil {
		t.Error("ParseLabelsWithAliases() with nil resolver should reject a non-marker label")
	}
}

func TestParseLabelsWithAliases_WarmPool(t *testing.T) {
	t.Parallel()

	// "weird.label" matches literally but is not a valid pool name (the dot is
	// disallowed), so it must fall back to cold-start.
	resolver, err := ParseAliasRules(`[
		{"match":"^ci-(\\d+)x-(amd64|arm64)$","regex":true,"spec":"cpu=${1}/arch=${2}"},
		{"match":"with-pool","spec":"cpu=4/arch=arm64/pool=builds"},
		{"match":"weird.label","spec":"cpu=2/arch=arm64"}
	]`)
	if err != nil {
		t.Fatalf("ParseAliasRules() unexpected error: %v", err)
	}

	tests := []struct {
		name     string
		labels   []string
		wantPool string
	}{
		{"aliased label becomes its own warm pool", []string{"ci-8x-arm64"}, "ci-8x-arm64"},
		{"matched within array still pools", []string{"self-hosted", "ci-4x-arm64"}, "ci-4x-arm64"},
		{"explicit pool= in alias spec wins", []string{"with-pool"}, "builds"},
		{"label invalid as a pool name falls back to cold-start", []string{"weird.label"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseLabelsWithAliases(tt.labels, resolver)
			if err != nil {
				t.Fatalf("ParseLabelsWithAliases() unexpected error: %v", err)
			}
			if got.Pool != tt.wantPool {
				t.Errorf("Pool = %q, want %q", got.Pool, tt.wantPool)
			}
		})
	}
}

// TestParseLabels_MarkerNoPoolDefault confirms the warm-pool default applies only
// to aliased labels: a native runs-fleet marker without an explicit pool= still
// cold-starts (Pool empty).
func TestParseLabels_MarkerNoPoolDefault(t *testing.T) {
	t.Parallel()

	got, err := ParseLabels([]string{"runs-fleet/cpu=4/arch=arm64"})
	if err != nil {
		t.Fatalf("ParseLabels() unexpected error: %v", err)
	}
	if got.Pool != "" {
		t.Errorf("Pool = %q, want empty for a marker without pool=", got.Pool)
	}
}

func TestParseLabels_ArchSynonyms(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		label    string
		wantArch string
	}{
		{name: "x64 maps to amd64", label: "runs-fleet/cpu=2/arch=x64", wantArch: ArchAMD64},
		{name: "x86_64 maps to amd64", label: "runs-fleet/cpu=2/arch=x86_64", wantArch: ArchAMD64},
		{name: "aarch64 maps to arm64", label: "runs-fleet/cpu=2/arch=aarch64", wantArch: ArchARM64},
		{name: "unknown arch left unset", label: "runs-fleet/cpu=2/arch=sparc", wantArch: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseLabels([]string{tt.label})
			if err != nil {
				t.Fatalf("ParseLabels() error = %v", err)
			}
			if got.Arch != tt.wantArch {
				t.Errorf("Arch = %q, want %q", got.Arch, tt.wantArch)
			}
		})
	}
}

func TestParseLabelsThroughput(t *testing.T) {
	aliases, err := ParseAliasRules(`[{"match":"fast","spec":"cpu=4/throughput=250"}]`)
	if err != nil {
		t.Fatal(err)
	}
	for label, want := range map[string]int{
		"runs-fleet":                            0,
		"runs-fleet/throughput=125":             125,
		"runs-fleet=123/throughput=750/pool=ci": 750,
		"runs-fleet/pool=ci/throughput=250":     250,
		"fast":                                  250,
	} {
		got, err := ParseLabelsWithAliases([]string{label}, aliases)
		if err != nil {
			t.Fatal(err)
		}
		if got.ThroughputMiBps != want || got.Pool != "" || got.OriginalLabel != label {
			t.Errorf("%s: unexpected placement %+v", label, got)
		}
	}
	for _, value := range []string{"", "0", "-125", "124", "751", "250.5", "250MiB"} {
		if _, err := ParseLabels([]string{"runs-fleet/throughput=" + value}); err == nil {
			t.Errorf("accepted throughput %q", value)
		}
	}
}
