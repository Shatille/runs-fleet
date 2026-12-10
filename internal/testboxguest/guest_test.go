package testboxguest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWorkspace(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--allow-empty", "-qm", "base"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatal(string(out), err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "tracked"), []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "tracked"}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "tracked"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
	}
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(string(out))
	g := New(dir)
	patch := "diff --git a/f b/f\nnew file mode 100644\n--- /dev/null\n+++ b/f\n@@ -0,0 +1 @@\n+ok\n"
	call := func(id, kind, command, patch string) Result {
		return g.Do(context.Background(), Request{ID: id, Kind: kind, Command: command, Base: base, Patch: patch})
	}
	if r := call("one", "sync", "", patch); r.Code != 0 {
		t.Fatal(r)
	}
	for range 2 {
		if r := call("two", "run", "cat f >> count", ""); r.Code != 0 {
			t.Fatal(r)
		}
	}
	if b, e := os.ReadFile(filepath.Join(dir, "count")); e != nil || string(b) != "ok\n" {
		t.Fatal(string(b), e)
	}
	if r := call("format", "run", "echo drift >tracked", ""); r.Code != 0 {
		t.Fatal(r)
	}
	if r := call("drift", "sync", "", ""); r.Code == 0 {
		t.Fatal("accepted drift in tracked file")
	}
	if r := call("restore", "run", "git restore tracked", ""); r.Code != 0 {
		t.Fatal(r)
	}
	if r := call("three", "sync", "", ""); r.Code != 0 {
		t.Fatal(r)
	}
	if _, e := os.Stat(filepath.Join(dir, "f")); !os.IsNotExist(e) {
		t.Fatal(e)
	}
	if r := call("bad", "sync", "", "diff --git a/../outside b/../outside\nnew file mode 100644\n--- /dev/null\n+++ b/../outside\n@@ -0,0 +1 @@\n+bad\n"); r.Code == 0 {
		t.Fatal("unsafe patch accepted")
	}
}

func TestCancelWhileBusy(t *testing.T) {
	tools := t.TempDir()
	row := "98 42.5 guest"
	if linuxGuest {
		row = "98 42.5 1024 guest"
	}
	if err := os.WriteFile(filepath.Join(tools, "ps"), []byte("#!/bin/sh\nprintf '%s\\n' '"+row+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	g := New(t.TempDir())
	done := make(chan Result, 1)
	go func() {
		done <- g.Do(context.Background(), Request{ID: "job", Kind: "run", Command: "touch started; sleep 30"})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(g.dir, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not start")
		}
		time.Sleep(time.Millisecond * 10)
	}
	r := g.Do(t.Context(), Request{ID: "obs", Kind: "host_stats"})
	if r.Code != 0 || r.HostStats == nil {
		t.Fatalf("host snapshot unavailable: %s", r.Output)
	}
	stats := r.HostStats
	if stats.DiskAvailableBytes == 0 || len(stats.Processes) == 0 || len(stats.Processes) > 16 {
		t.Fatal(stats)
	}
	for n, p := range stats.Processes {
		if p.PID <= 0 || p.Command == "" || (n > 0 && p.CPUPercent > stats.Processes[n-1].CPUPercent) {
			t.Fatal(p)
		}
		if linuxGuest && p.RSSKiB == nil {
			t.Fatalf("missing RSS for process %d", p.PID)
		}
	}
	if linuxGuest && (stats.MemoryAvailableBytes == nil || len(stats.LoadAverage) != 3) {
		t.Fatal(stats)
	}
	if r := g.Do(context.Background(), Request{ID: "stop", Kind: "cancel", Target: "job"}); r.Code != 0 {
		t.Fatal(r)
	}
	select {
	case r := <-done:
		if r.Code == 0 {
			t.Fatal(r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel timed out")
	}
}

func TestLimitsCombinedOutput(t *testing.T) {
	g := New(t.TempDir())
	r := g.Do(t.Context(), Request{ID: "large", Kind: "run", Command: "head -c 1500000 /dev/zero"})
	if !r.Truncated || len(r.Output) != MaxOutput {
		t.Fatalf("captured %d bytes, truncated=%v", len(r.Output), r.Truncated)
	}
}

func TestRankedProcessesOnLargeHost(t *testing.T) {
	rows := strings.Repeat("1 0.0 300 background\n", 65000) + "99 98.5 4096 last busy process\n"
	procs, err := rankProcesses(strings.NewReader(rows), true)
	if err != nil || len(procs) != 16 || cap(procs) != 16 || procs[0].PID != 99 || procs[0].Command != "last busy process" || *procs[0].RSSKiB != 4096 {
		t.Fatal(procs, err)
	}
}
