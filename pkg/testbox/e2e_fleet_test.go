package testbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"

	"github.com/Shavakan/runs-fleet/internal/testboxguest"
	"github.com/Shavakan/runs-fleet/pkg/events"
	"github.com/Shavakan/runs-fleet/pkg/fleet"
	gh "github.com/Shavakan/runs-fleet/pkg/github"
	"github.com/Shavakan/runs-fleet/pkg/runner"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
)

type testInstance struct {
	dir                                             string
	cancel                                          context.CancelFunc
	done                                            chan struct{}
	terminated, terminationConfirmed, workflowEnded bool
	num                                             int64
}

type fixtureFleet struct {
	mu                sync.Mutex
	root, bin, source string
	loseDispatchReply bool
	boxes             map[int64]string
	instances         map[string]*testInstance
}

func (f *fixtureFleet) enqueue(_ context.Context, repo string, run int64, job gh.TestboxJob) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.boxes[run]
	if repo != "org/repo" || job.ID != run+100 || len(job.Labels) != 1 || job.Labels[0] != fleet.TestboxLabel(run, id) {
		return errors.New("invalid job admission")
	}
	if f.instances[id] != nil {
		return errors.New("duplicate launch")
	}
	i := &testInstance{dir: filepath.Join(f.root, id[:8]), done: make(chan struct{}), num: run}
	if err := os.Mkdir(i.dir, 0700); err != nil {
		return err
	}
	checkout := filepath.Join(i.dir, "repo")
	if out, err := exec.Command("git", "clone", "-q", f.source, checkout).CombinedOutput(); err != nil {
		return fmt.Errorf("clone: %s: %w", out, err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "setup-complete"), []byte("ok"), 0600); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	i.cancel = cancel
	cmd := exec.CommandContext(ctx, f.bin, "serve", id)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.Dir = checkout
	cmd.Env = append(os.Environ(), "TMPDIR="+i.dir)
	if err := cmd.Start(); err != nil {
		cancel()
		return err
	}
	f.instances[id] = i
	go func() { _ = cmd.Wait(); close(i.done) }()
	return nil
}

func (f *fixtureFleet) GetJobByJobID(_ context.Context, job int64) (*events.JobInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	run := job - 100
	id := f.boxes[run]
	if f.instances[id] == nil {
		return nil, nil
	}
	return &events.JobInfo{RunID: run, JobID: job, Repo: "org/repo", OriginalLabel: fleet.TestboxLabel(run, id), InstanceID: fmt.Sprintf("i-%d", run)}, nil
}

func (f *fixtureFleet) provider(t *testing.T, cfg aws.Config) WorkflowFleet {
	t.Helper()
	mux := http.NewServeMux()
	const prefix = "/repos/org/repo/actions/"
	mux.HandleFunc("POST "+prefix+"workflows/testbox.yml/dispatches", func(w http.ResponseWriter, r *http.Request) {
		var payload struct{ Inputs struct{ Box string } }
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		run := int64(len(f.boxes) + 1)
		f.boxes[run] = payload.Inputs.Box
		if f.loseDispatchReply {
			f.loseDispatchReply = false
			http.Error(w, "dispatch response lost", http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]int64{"workflow_run_id": run})
	})
	mux.HandleFunc("GET "+prefix+"workflows/testbox.yml/runs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("actor") != "app[bot]" || r.URL.Query().Get("branch") != "main" {
			t.Error("unscoped dispatch lookup")
		}
		var runs []gh.TestboxRun
		for run, id := range f.boxes {
			runs = append(runs, gh.TestboxRun{ID: run, Title: "TestBox " + id, Status: workflowInProgress, Attempt: 1})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": runs})
	})
	mux.HandleFunc("GET "+prefix+"runs/{run}", func(w http.ResponseWriter, r *http.Request) {
		run, _ := strconv.ParseInt(r.PathValue("run"), 10, 64)
		id := f.boxes[run]
		state := workflowInProgress
		if i := f.instances[id]; i != nil && i.workflowEnded {
			state = workflowCompleted
		}
		_ = json.NewEncoder(w).Encode(gh.TestboxRun{ID: run, Title: "TestBox " + id, Status: state, Attempt: 1})
	})
	mux.HandleFunc("POST "+prefix+"runs/{run}/cancel", func(w http.ResponseWriter, r *http.Request) {
		run, _ := strconv.ParseInt(r.PathValue("run"), 10, 64)
		f.instances[f.boxes[run]].workflowEnded = true
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("GET "+prefix+"runs/{run}/attempts/1/jobs", func(w http.ResponseWriter, r *http.Request) {
		run, _ := strconv.ParseInt(r.PathValue("run"), 10, 64)
		id := f.boxes[run]
		job := gh.TestboxJob{ID: run + 100, Name: "TestBox", Status: workflowQueued, Labels: []string{fleet.TestboxLabel(run, id)}}
		if i := f.instances[id]; i != nil {
			job.Status = workflowInProgress
			job.Runner = "runner" + runner.NameSuffix(fmt.Sprint(job.ID), fmt.Sprintf("i-%d", run))
			if _, err := os.Stat(testboxguest.Socket(id)); err == nil {
				job.Steps = append(job.Steps, gh.TestboxStep{Name: "Serve TestBox", Status: workflowInProgress})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jobs": []gh.TestboxJob{job}})
	})
	git := mockGitHub(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			return
		}
		var instance *testInstance
		for id, i := range f.instances {
			if r.Form.Get("InstanceId.1") == fmt.Sprintf("i-%d", i.num) || (r.Form.Get("Filter.1.Name") == "tag:"+fleet.TestboxTag && r.Form.Get("Filter.1.Value.1") == id) {
				instance = i
				break
			}
		}
		if instance == nil {
			t.Error("unbound EC2 request", r.Form)
			http.Error(w, "missing", http.StatusBadRequest)
			return
		}
		switch r.Form.Get("Action") {
		case describeInstances:
			state := "running"
			if instance.terminated {
				state = "terminated"
				instance.terminationConfirmed = true
			}
			_, _ = fmt.Fprintf(w, `<DescribeInstancesResponse><reservationSet><item><instancesSet><item><instanceId>i-%d</instanceId><instanceState><name>%s</name></instanceState></item></instancesSet></item></reservationSet></DescribeInstancesResponse>`, instance.num, state)
		case terminateInstances:
			instance.cancel()
			<-instance.done
			instance.terminated = true
			_, _ = fmt.Fprint(w, "<TerminateInstancesResponse/>")
		default:
			t.Error("unexpected EC2 operation", r.Form)
		}
	}))
	t.Cleanup(cloud.Close)
	return WorkflowFleet{GitHub: git, EC2: ec2.NewFromConfig(cfg, func(o *ec2.Options) { o.BaseEndpoint = &cloud.URL }), Jobs: f, Ref: "main", Actor: "app[bot]", Enqueue: f.enqueue}
}

func newFixtureFleet(t *testing.T) *fixtureFleet {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "rf-tbx-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	source := filepath.Join(root, "source")
	gitFixture(t, root, "init", "-q", source)
	file := filepath.Join(source, "value")
	if err = os.WriteFile(file, []byte("broken\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, source, "add", ".")
	gitFixture(t, source, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-qm", "fixture")
	bin := filepath.Join(root, "guest")
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/testbox")
	if out, e := cmd.CombinedOutput(); e != nil {
		t.Fatal(string(out), e)
	}
	f := &fixtureFleet{root: root, bin: bin, source: source, instances: map[string]*testInstance{}, boxes: map[int64]string{}}
	t.Cleanup(func() {
		for _, i := range f.instances {
			i.cancel()
			<-i.done
		}
	})
	return f
}
