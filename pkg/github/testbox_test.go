package github

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestTestboxAPI(t *testing.T) {
	reject := false
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/org/repo/actions/workflows/testbox.yml/dispatches" || r.Header.Get("Authorization") != "Bearer token" {
			t.Error(r.URL.Path)
		}
		if reject {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"workflow_run_id":123}`))
	}))
	defer s.Close()
	c := &Client{httpClient: s.Client(), baseURL: s.URL, tokenCache: map[string]*installationInfo{}}
	c.storeInstallationInfo("org", &installationInfo{Token: "token", expiresAt: time.Now().Add(time.Hour)})
	id, err := c.DispatchTestbox(context.Background(), "org/repo", "main", "key")
	if id != 123 || err != nil {
		t.Fatal(id, err)
	}
	reject = true
	if _, err = c.DispatchTestbox(t.Context(), "org/repo", "main", "key"); !errors.Is(err, ErrDispatchRejected) {
		t.Fatal(err)
	}
}
