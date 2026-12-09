package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGuestTransport(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "s")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, sock, t.TempDir()) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("socket unavailable")
		}
		time.Sleep(time.Millisecond * 10)
	}
	var result string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			_, _ = io.WriteString(w, `{"id":"cmd","kind":"run","command":"echo hello"}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		result = string(b)
	}))
	defer server.Close()
	if err := relay(ctx, sock, server.URL, server.URL); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result, "hello") {
		t.Fatal(result)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
