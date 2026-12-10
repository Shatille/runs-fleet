// Command testbox serves a single workflow workspace and forwards SSM requests into it.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/Shavakan/runs-fleet/internal/testboxguest"
)

var errUpload = errors.New("result upload failed")

var boxID = regexp.MustCompile("^[a-f0-9]{64}$")

type Ticket struct{ Box, Input, Output string }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, errUpload) {
			os.Exit(testboxguest.RetryUpload)
		}
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) != 2 {
		return errors.New("expected serve BOX or relay TICKET")
	}

	switch args[0] {
	case "serve":
		if !boxID.MatchString(args[1]) {
			return errors.New("invalid box")
		}
		socket := testboxguest.Socket(args[1])
		dir := filepath.Dir(socket)
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
		defer func() { _ = os.Remove(dir) }()
		work, err := os.Getwd()
		if err != nil {
			return err
		}
		jobCtx, cancel := context.WithTimeout(ctx, time.Hour)
		defer cancel()
		return serve(jobCtx, socket, work)
	case "relay":
		raw, err := base64.RawURLEncoding.DecodeString(args[1])
		if err != nil {
			return err
		}
		var ticket Ticket
		if err = json.Unmarshal(raw, &ticket); err != nil {
			return err
		}
		if !boxID.MatchString(ticket.Box) {
			return errors.New("invalid box")
		}
		return relay(ctx, testboxguest.Socket(ticket.Box), ticket.Input, ticket.Output)
	default:
		return errors.New("unknown mode")
	}
}

func serve(ctx context.Context, socket, dir string) error {
	l, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer func() { _ = l.Close() }()
	guest := testboxguest.New(dir)
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/operation" {
			http.NotFound(w, r)
			return
		}
		var op testboxguest.Request
		if decodeErr := json.NewDecoder(http.MaxBytesReader(w, r.Body, testboxguest.MaxRequest)).Decode(&op); decodeErr != nil {
			http.Error(w, "invalid operation", 400)
			return
		}
		result := guest.Do(ctx, op)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})}
	stopClose := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stopClose()
	err = srv.Serve(l)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func relay(ctx context.Context, socket, input, output string) error {
	payload, err := exchange(ctx, http.DefaultClient, "GET", input, nil, testboxguest.MaxRequest)
	if err != nil {
		return err
	}
	dialer := net.Dialer{}
	transport := &http.Transport{DialContext: func(c context.Context, _, _ string) (net.Conn, error) { return dialer.DialContext(c, "unix", socket) }}
	defer transport.CloseIdleConnections()
	result, err := exchange(ctx, &http.Client{Transport: transport}, "POST", "http://guest/operation", payload, 8*testboxguest.MaxOutput)
	if err != nil {
		return err
	}
	_, err = exchange(ctx, http.DefaultClient, "PUT", output, result, 1024)
	if err != nil {
		return errors.Join(errUpload, err)
	}
	return nil
}

func exchange(ctx context.Context, c *http.Client, method, url string, body []byte, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid transfer request")
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s transfer failed", method)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%s transfer returned %d", method, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("transfer exceeds size limit")
	}
	if err != nil {
		return nil, fmt.Errorf("%s transfer response read failed: %w", method, err)
	}
	return data, nil
}
