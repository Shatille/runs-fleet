package testbox

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPAuthorization(t *testing.T) {
	s := &Service{Store: &memoryStore{boxes: map[string]Box{}}, Fleet: &fakeFleet{}, Now: time.Now}
	h := Handler(s, &fakeOps{}, func(_ context.Context, token string) (Principal, error) {
		return Principal{Owner: token, Repos: []string{"org/repo"}}, nil
	}, "https://fleet.example/mcp", "https://issuer.example")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/mcp", nil))
	if w.Code != 401 || !strings.Contains(w.Header().Get("WWW-Authenticate"), "resource_metadata") {
		t.Fatal(w.Code, w.Header())
	}
	httpServer := httptest.NewServer(h)
	defer httpServer.Close()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	ctx := context.Background()
	session, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpServer.URL + "/mcp", HTTPClient: &http.Client{Transport: authTransport{"alice"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "launch", Arguments: map[string]any{"repo": "unapproved/repo", "key": "k"}})
	if err != nil || !result.IsError {
		t.Fatal(result, err)
	}
}

type authTransport struct{ token string }

func (a authTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+a.token)
	return http.DefaultTransport.RoundTrip(r)
}
