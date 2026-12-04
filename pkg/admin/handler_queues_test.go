package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

var errTotalQueueFailure = errors.New("sqs unavailable")

type mockSQSAPI struct {
	attrs         map[string]map[string]string
	err           error
	errByURL      map[string]error
	requestedAttr [][]sqstypes.QueueAttributeName
}

func (m *mockSQSAPI) GetQueueAttributes(_ context.Context, params *sqs.GetQueueAttributesInput, _ ...func(*sqs.Options)) (*sqs.GetQueueAttributesOutput, error) {
	m.requestedAttr = append(m.requestedAttr, params.AttributeNames)
	if m.err != nil {
		return nil, m.err
	}
	if err, ok := m.errByURL[*params.QueueUrl]; ok {
		return nil, err
	}
	url := *params.QueueUrl
	return &sqs.GetQueueAttributesOutput{
		Attributes: m.attrs[url],
	}, nil
}

// ApproximateAgeOfOldestMessage is a CloudWatch metric, not a GetQueueAttributes
// attribute. Requesting it made SQS reject the whole call with
// "InvalidAttributeName", so every queue was skipped and the UI reported
// "No queues configured".
func TestQueuesHandler_DoesNotRequestCloudWatchOnlyAttribute(t *testing.T) {
	t.Parallel()

	mock := &mockSQSAPI{attrs: map[string]map[string]string{
		"https://sqs.us-east-1.amazonaws.com/123456789/main": {
			string(sqstypes.QueueAttributeNameApproximateNumberOfMessages): "1",
		},
	}}
	h := NewQueuesHandler(mock, QueueConfig{
		MainQueue: "https://sqs.us-east-1.amazonaws.com/123456789/main",
	}, NewAuthMiddleware(""))

	req := httptest.NewRequest(http.MethodGet, "/api/queues", nil)
	h.ListQueues(httptest.NewRecorder(), req)

	if len(mock.requestedAttr) == 0 {
		t.Fatal("GetQueueAttributes was never called")
	}
	for _, names := range mock.requestedAttr {
		for _, n := range names {
			if string(n) == "ApproximateAgeOfOldestMessage" {
				t.Errorf("requested ApproximateAgeOfOldestMessage; SQS rejects the whole "+
					"GetQueueAttributes call with InvalidAttributeName (requested: %v)", names)
			}
		}
	}
}

func TestQueuesHandler_ListQueuesReportsTotalFailure(t *testing.T) {
	t.Parallel()

	mock := &mockSQSAPI{err: errTotalQueueFailure}
	h := NewQueuesHandler(mock, QueueConfig{
		MainQueue: "https://sqs.us-east-1.amazonaws.com/123456789/main",
		PoolQueue: "https://sqs.us-east-1.amazonaws.com/123456789/pool",
	}, NewAuthMiddleware(""))

	req := httptest.NewRequest(http.MethodGet, "/api/queues", nil)
	w := httptest.NewRecorder()
	h.ListQueues(w, req)

	if w.Code == http.StatusOK {
		t.Errorf("status = 200 with every queue lookup failing; the UI renders that as "+
			"\"No queues configured\" instead of surfacing the error (body: %s)", w.Body.String())
	}
}

func TestQueuesHandler_TotalFailureReportsEveryQueueError(t *testing.T) {
	t.Parallel()

	mock := &mockSQSAPI{errByURL: map[string]error{
		"https://sqs.us-east-1.amazonaws.com/123456789/main": errors.New("first-root-cause"),
		"https://sqs.us-east-1.amazonaws.com/123456789/pool": errors.New("later-side-effect"),
	}}
	h := NewQueuesHandler(mock, QueueConfig{
		MainQueue: "https://sqs.us-east-1.amazonaws.com/123456789/main",
		PoolQueue: "https://sqs.us-east-1.amazonaws.com/123456789/pool",
	}, NewAuthMiddleware(""))

	req := httptest.NewRequest(http.MethodGet, "/api/queues", nil)
	w := httptest.NewRecorder()
	h.ListQueues(w, req)

	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body: %s)", w.Code, w.Body.String())
	}

	var resp ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, want := range []string{"first-root-cause", "later-side-effect", "main", "pool"} {
		if !strings.Contains(resp.Details, want) {
			t.Errorf("details %q omits %q; reporting only one queue's failure hides the "+
				"root cause when a later failure is a side effect of the first", resp.Details, want)
		}
	}
}

func TestQueuesHandler_ListQueuesOmitsOnlyFailedQueues(t *testing.T) {
	t.Parallel()

	mock := &mockSQSAPI{attrs: map[string]map[string]string{
		"https://sqs.us-east-1.amazonaws.com/123456789/main": {
			string(sqstypes.QueueAttributeNameApproximateNumberOfMessages): "7",
		},
	}}
	h := NewQueuesHandler(mock, QueueConfig{
		MainQueue: "https://sqs.us-east-1.amazonaws.com/123456789/main",
		PoolQueue: "https://sqs.us-east-1.amazonaws.com/123456789/pool",
	}, NewAuthMiddleware(""))

	req := httptest.NewRequest(http.MethodGet, "/api/queues", nil)
	w := httptest.NewRecorder()
	h.ListQueues(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 when at least one queue resolves", w.Code)
	}

	var resp struct {
		Queues []QueueStatusResponse `json:"queues"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Queues) != 2 {
		t.Fatalf("got %d queues, want 2 (pool resolves with zeroed attributes)", len(resp.Queues))
	}
}

func TestQueuesHandler_ListQueues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		config         QueueConfig
		attrs          map[string]map[string]string
		wantCount      int
		wantStatusCode int
	}{
		{
			name: "all queues configured",
			config: QueueConfig{
				MainQueue:         "https://sqs.us-east-1.amazonaws.com/123456789/main",
				MainQueueDLQ:      "https://sqs.us-east-1.amazonaws.com/123456789/main-dlq",
				PoolQueue:         "https://sqs.us-east-1.amazonaws.com/123456789/pool",
				EventsQueue:       "https://sqs.us-east-1.amazonaws.com/123456789/events",
				TerminationQueue:  "https://sqs.us-east-1.amazonaws.com/123456789/termination",
				HousekeepingQueue: "https://sqs.us-east-1.amazonaws.com/123456789/housekeeping",
			},
			attrs: map[string]map[string]string{
				"https://sqs.us-east-1.amazonaws.com/123456789/main": {
					string(sqstypes.QueueAttributeNameApproximateNumberOfMessages):           "10",
					string(sqstypes.QueueAttributeNameApproximateNumberOfMessagesNotVisible): "5",
					string(sqstypes.QueueAttributeNameApproximateNumberOfMessagesDelayed):    "2",
				},
				"https://sqs.us-east-1.amazonaws.com/123456789/main-dlq": {
					string(sqstypes.QueueAttributeNameApproximateNumberOfMessages): "3",
				},
				"https://sqs.us-east-1.amazonaws.com/123456789/pool": {
					string(sqstypes.QueueAttributeNameApproximateNumberOfMessages): "0",
				},
				"https://sqs.us-east-1.amazonaws.com/123456789/events": {
					string(sqstypes.QueueAttributeNameApproximateNumberOfMessages): "1",
				},
				"https://sqs.us-east-1.amazonaws.com/123456789/termination": {
					string(sqstypes.QueueAttributeNameApproximateNumberOfMessages): "0",
				},
				"https://sqs.us-east-1.amazonaws.com/123456789/housekeeping": {
					string(sqstypes.QueueAttributeNameApproximateNumberOfMessages): "0",
				},
			},
			wantCount:      5,
			wantStatusCode: http.StatusOK,
		},
		{
			name: "only main queue configured",
			config: QueueConfig{
				MainQueue: "https://sqs.us-east-1.amazonaws.com/123456789/main",
			},
			attrs: map[string]map[string]string{
				"https://sqs.us-east-1.amazonaws.com/123456789/main": {
					string(sqstypes.QueueAttributeNameApproximateNumberOfMessages): "5",
				},
			},
			wantCount:      1,
			wantStatusCode: http.StatusOK,
		},
		{
			name:           "no queues configured",
			config:         QueueConfig{},
			attrs:          map[string]map[string]string{},
			wantCount:      0,
			wantStatusCode: http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sqsMock := &mockSQSAPI{attrs: tt.attrs}
			auth := NewAuthMiddleware("")
			handler := NewQueuesHandler(sqsMock, tt.config, auth)

			mux := http.NewServeMux()
			handler.RegisterRoutes(mux)

			req := httptest.NewRequest("GET", "/api/queues", nil)
			rec := httptest.NewRecorder()

			mux.ServeHTTP(rec, req)

			if rec.Code != tt.wantStatusCode {
				t.Errorf("got status %d, want %d", rec.Code, tt.wantStatusCode)
			}

			if tt.wantStatusCode == http.StatusOK {
				var resp struct {
					Queues []QueueStatusResponse `json:"queues"`
				}
				if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
					t.Fatalf("failed to decode response: %v", err)
				}

				if len(resp.Queues) != tt.wantCount {
					t.Errorf("got queue count %d, want %d", len(resp.Queues), tt.wantCount)
				}
			}
		})
	}
}

func TestQueuesHandler_DLQMessages(t *testing.T) {
	t.Parallel()

	config := QueueConfig{
		MainQueue:    "https://sqs.us-east-1.amazonaws.com/123456789/main",
		MainQueueDLQ: "https://sqs.us-east-1.amazonaws.com/123456789/main-dlq",
	}

	sqsMock := &mockSQSAPI{
		attrs: map[string]map[string]string{
			"https://sqs.us-east-1.amazonaws.com/123456789/main": {
				string(sqstypes.QueueAttributeNameApproximateNumberOfMessages):           "10",
				string(sqstypes.QueueAttributeNameApproximateNumberOfMessagesNotVisible): "0",
				string(sqstypes.QueueAttributeNameApproximateNumberOfMessagesDelayed):    "0",
			},
			"https://sqs.us-east-1.amazonaws.com/123456789/main-dlq": {
				string(sqstypes.QueueAttributeNameApproximateNumberOfMessages): "5",
			},
		},
	}

	auth := NewAuthMiddleware("")
	handler := NewQueuesHandler(sqsMock, config, auth)

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	req := httptest.NewRequest("GET", "/api/queues", nil)
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want %d", rec.Code, http.StatusOK)
	}

	var resp struct {
		Queues []QueueStatusResponse `json:"queues"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if len(resp.Queues) != 1 {
		t.Fatalf("got queue count %d, want 1", len(resp.Queues))
	}

	mainQueue := resp.Queues[0]
	if mainQueue.MessagesVisible != 10 {
		t.Errorf("got messages visible %d, want 10", mainQueue.MessagesVisible)
	}
	if mainQueue.DLQMessages == nil || *mainQueue.DLQMessages != 5 {
		t.Errorf("got DLQ messages %v, want 5", mainQueue.DLQMessages)
	}
}

func TestQueuesHandler_UnparseableAttribute(t *testing.T) {
	t.Parallel()

	const mainURL = "https://sqs.us-east-1.amazonaws.com/123456789/main"
	config := QueueConfig{MainQueue: mainURL}
	attrs := map[string]map[string]string{
		mainURL: {
			string(sqstypes.QueueAttributeNameApproximateNumberOfMessages): "not-a-number",
			"ApproximateAgeOfOldestMessage":                                "13",
		},
	}

	handler := NewQueuesHandler(&mockSQSAPI{attrs: attrs}, config, NewAuthMiddleware(""))
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	req := httptest.NewRequest("GET", "/api/queues/main", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want %d", rec.Code, http.StatusOK)
	}

	var resp QueueStatusResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if resp.MessagesVisible != 0 {
		t.Errorf("messages_visible = %d, want 0 for unparseable value", resp.MessagesVisible)
	}
	if resp.OldestMessageAgeSeconds != 13 {
		t.Errorf("oldest_message_age_seconds = %d, want 13 (parseable siblings unaffected)", resp.OldestMessageAgeSeconds)
	}
}

func TestQueuesHandler_GetQueue(t *testing.T) {
	t.Parallel()

	const mainURL = "https://sqs.us-east-1.amazonaws.com/123456789/main"
	const dlqURL = "https://sqs.us-east-1.amazonaws.com/123456789/main-dlq"
	const poolURL = "https://sqs.us-east-1.amazonaws.com/123456789/pool"

	config := QueueConfig{MainQueue: mainURL, MainQueueDLQ: dlqURL, PoolQueue: poolURL}
	attrs := map[string]map[string]string{
		mainURL: {
			string(sqstypes.QueueAttributeNameApproximateNumberOfMessages): "7",
			"ApproximateAgeOfOldestMessage":                                "42",
		},
		dlqURL:  {string(sqstypes.QueueAttributeNameApproximateNumberOfMessages): "2"},
		poolURL: {string(sqstypes.QueueAttributeNameApproximateNumberOfMessages): "1"},
	}

	tests := []struct {
		name       string
		queueName  string
		wantStatus int
		wantDLQ    int
		wantAge    int
	}{
		{name: "main with dlq and age", queueName: "main", wantStatus: http.StatusOK, wantDLQ: 2, wantAge: 42},
		{name: "pool", queueName: "pool", wantStatus: http.StatusOK},
		{name: "unknown name", queueName: "bogus", wantStatus: http.StatusNotFound},
		{name: "unconfigured queue", queueName: "events", wantStatus: http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler := NewQueuesHandler(&mockSQSAPI{attrs: attrs}, config, NewAuthMiddleware(""))
			mux := http.NewServeMux()
			handler.RegisterRoutes(mux)

			req := httptest.NewRequest("GET", "/api/queues/"+tt.queueName, nil)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Fatalf("got status %d, want %d", rec.Code, tt.wantStatus)
			}
			if tt.wantStatus != http.StatusOK {
				return
			}

			var resp QueueStatusResponse
			if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
				t.Fatalf("failed to decode response: %v", err)
			}
			if resp.Name != tt.queueName {
				t.Errorf("name = %q, want %q", resp.Name, tt.queueName)
			}
			if (resp.DLQMessages == nil) != (tt.queueName != "main") || (resp.DLQMessages != nil && *resp.DLQMessages != tt.wantDLQ) {
				t.Errorf("dlq_messages = %v, want %d", resp.DLQMessages, tt.wantDLQ)
			}
			if resp.OldestMessageAgeSeconds != tt.wantAge {
				t.Errorf("oldest_message_age_seconds = %d, want %d", resp.OldestMessageAgeSeconds, tt.wantAge)
			}
		})
	}
}

func TestQueueZeroAndUnavailableDLQ(t *testing.T) {
	for _, tc := range []struct {
		dlq      string
		wantZero bool
	}{{"dlq", true}, {"", false}, {"unavailable", false}} {
		mock := &mockSQSAPI{errByURL: map[string]error{"unavailable": errTotalQueueFailure}, attrs: map[string]map[string]string{"dlq": {"ApproximateNumberOfMessages": "0"}}}
		mux := http.NewServeMux()
		NewQueuesHandler(mock, QueueConfig{MainQueue: "main", MainQueueDLQ: tc.dlq}, NewAuthMiddleware("")).RegisterRoutes(mux)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/queues/main", nil))
		if w.Code != 200 || strings.Contains(w.Body.String(), `"dlq_messages":0`) != tc.wantZero {
			t.Fatalf("%q: %s", tc.dlq, w.Body.String())
		}
	}
}

func TestQueueListNamesUnavailableQueues(t *testing.T) {
	h := NewQueuesHandler(&mockSQSAPI{errByURL: map[string]error{"unavailable": errTotalQueueFailure}}, QueueConfig{MainQueue: "main", PoolQueue: "unavailable"}, NewAuthMiddleware(""))
	w := httptest.NewRecorder()
	h.ListQueues(w, httptest.NewRequest("GET", "/api/queues", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"unavailable":["pool"]`) {
		t.Fatal(w.Body.String())
	}
}
