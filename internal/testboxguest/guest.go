// Package testboxguest executes operations in the working directory and environment of one CI job.
package testboxguest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// MaxRequest bounds a serialized workspace update.
const MaxRequest = 8 << 20

// MaxOutput caps retained combined output from one operation.
const MaxOutput = 1 << 20

// RetryUpload asks the orchestrator for a fresh result transfer grant.
const RetryUpload = 75

// Socket returns the workflow socket for a validated box ID on this host.
func Socket(id string) string {
	return filepath.Join("/tmp", "runs-fleet-testbox-"+id[:32], "guest.sock")
}

// Request identifies one immutable operation within a guest lifetime.
type Request struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Command     string `json:"command,omitempty"`
	Base        string `json:"base,omitempty"`
	Patch       string `json:"patch,omitempty"`
	PatchBase64 string `json:"patch_base64,omitempty"`
	Target      string `json:"target,omitempty"`
}

// Result carries the exit status and bounded combined output.
type Result struct {
	Code      int    `json:"exit_code"`
	Output    string `json:"output"`
	Truncated bool   `json:"truncated,omitempty"`
}

type execution struct {
	digest [32]byte
	cancel context.CancelFunc
	done   chan struct{}
	result Result
}

// Guest owns the operation history and workspace of one job.
type Guest struct {
	dir        string
	mu         sync.Mutex
	operations map[string]*execution
	busy       bool
	patch      string
}

// New binds command execution to dir without changing the process working directory.
func New(dir string) *Guest    { return &Guest{dir: dir, operations: make(map[string]*execution)} }
func failure(err error) Result { return Result{Code: 1, Output: err.Error()} }

// Do coalesces identical requests and serializes workspace mutations.
func (g *Guest) Do(ctx context.Context, req Request) Result {
	raw, _ := json.Marshal(req)
	digest := sha256.Sum256(raw)
	g.mu.Lock()
	if op := g.operations[req.ID]; op != nil {
		g.mu.Unlock()
		if op.digest != digest {
			return failure(errors.New("request key already used for a different operation"))
		}
		select {
		case <-op.done:
			return op.result
		case <-ctx.Done():
			return failure(ctx.Err())
		}
	}
	exclusive := req.Kind == "run" || req.Kind == "sync"
	if exclusive && g.busy {
		g.mu.Unlock()
		return failure(errors.New("workspace is busy"))
	}
	if len(g.operations) >= 1024 {
		g.mu.Unlock()
		return failure(errors.New("session operation limit reached"))
	}
	ctx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	op := &execution{digest: digest, cancel: cancel, done: make(chan struct{})}
	g.operations[req.ID] = op
	if exclusive {
		g.busy = true
	}
	g.mu.Unlock()
	r := g.execute(ctx, req)
	g.mu.Lock()
	op.result = r
	if exclusive {
		g.busy = false
	}
	close(op.done)
	g.mu.Unlock()
	return r
}

func (g *Guest) execute(ctx context.Context, req Request) Result {
	switch req.Kind {
	case "run":
		return g.command(ctx, "", "/bin/sh", "-c", req.Command)
	case "sync":
		patch := req.Patch
		if req.PatchBase64 != "" {
			if patch != "" {
				return failure(errors.New("specify one patch encoding"))
			}
			raw, err := base64.StdEncoding.DecodeString(req.PatchBase64)
			if err != nil {
				return failure(err)
			}
			patch = string(raw)
		}
		return g.syncPatch(ctx, req.Base, patch)
	case "host_stats":
		return g.command(ctx, "", "/bin/sh", "-ec", "uptime; df -Pk .; if test -r /proc/meminfo; then head -n 5 /proc/meminfo; fi; ps -A -o pid,pcpu,rss,comm | sort -k2nr | head -n 16")
	case "cancel":
		g.mu.Lock()
		defer g.mu.Unlock()
		op := g.operations[req.Target]
		if op == nil {
			return failure(errors.New("operation unavailable"))
		}
		op.cancel()
		return Result{}
	default:
		return failure(errors.New("unknown guest operation"))
	}
}

func (g *Guest) syncPatch(ctx context.Context, base, patch string) Result {
	head := g.command(ctx, "", "git", "rev-parse", "HEAD")
	if head.Code != 0 || strings.TrimSpace(head.Output) != base {
		return failure(errors.New("workspace commit differs from patch base"))
	}
	apply := func(data string, reverse bool) Result {
		if data == "" {
			return Result{}
		}
		args := []string{"apply", "--binary", "--whitespace=nowarn"}
		if reverse {
			args = append(args, "--reverse")
		}
		return g.command(ctx, data, "git", args...)
	}
	if old := apply(g.patch, true); old.Code != 0 {
		return old
	}
	drift := g.command(ctx, "", "git", "diff", "--quiet", "HEAD", "--")
	if drift.Code != 0 {
		if restored := apply(g.patch, false); restored.Code != 0 {
			return restored
		}
		return failure(errors.New("tracked workspace changed outside sync; restore the changes before syncing"))
	}
	if r := apply(patch, false); r.Code != 0 {
		if restored := apply(g.patch, false); restored.Code != 0 {
			return failure(fmt.Errorf("patch failed and workspace restore failed: %s", restored.Output))
		}
		return r
	}
	g.patch = patch
	return Result{}
}

type limitedOutput struct {
	buffer    bytes.Buffer
	truncated bool
}

func (w *limitedOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := MaxOutput - w.buffer.Len()
	if n > remaining {
		w.truncated = true
		p = p[:remaining]
	}
	_, err := w.buffer.Write(p)
	return n, err
}

func (g *Guest) command(ctx context.Context, input, name string, args ...string) Result {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = g.dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = strings.NewReader(input)
	var out limitedOutput
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	r := Result{Output: out.buffer.String(), Truncated: out.truncated}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			r.Code = exit.ExitCode()
		} else {
			return failure(err)
		}
	}
	return r
}
