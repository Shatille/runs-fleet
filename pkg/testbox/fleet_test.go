package testbox

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Shavakan/runs-fleet/pkg/events"
	"github.com/Shavakan/runs-fleet/pkg/fleet"
	gh "github.com/Shavakan/runs-fleet/pkg/github"
	"github.com/Shavakan/runs-fleet/pkg/runner"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
)

func TestActualJobBinding(t *testing.T) {
	b := Box{ID: strings.Repeat("a", 64), Repo: "org/r", RunID: 12}
	label := fleet.TestboxLabel(b.RunID, b.ID)
	row := &events.JobInfo{JobID: 13, RunID: 12, Repo: b.Repo, InstanceID: "i-12345", OriginalLabel: label}
	j := gh.TestboxJob{ID: 13, Runner: "runs-fleet-runner" + runner.NameSuffix("13", row.InstanceID), Labels: []string{label}}
	if !matchesJob(b, j, row) {
		t.Fatal("expected match")
	}
	row.WarmPoolHit = true
	if matchesJob(b, j, row) {
		t.Fatal("accepted pooled instance")
	}
}

func TestReapOnlyPastHardDeadline(t *testing.T) {
	now := time.Now()
	var terminated bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		switch r.Form.Get("Action") {
		case "DescribeInstances":
			if !strings.Contains(r.Form.Encode(), "testbox-table") || !strings.Contains(r.Form.Encode(), "only-this-fleet") {
				t.Error("missing deployment filter")
			}
			_, _ = fmt.Fprintf(w, "<DescribeInstancesResponse><reservationSet><item><instancesSet><item><instanceId>i-old</instanceId><launchTime>%s</launchTime></item><item><instanceId>i-new</instanceId><launchTime>%s</launchTime></item></instancesSet></item></reservationSet></DescribeInstancesResponse>", now.Add(-2*Lifetime).UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
		case "TerminateInstances":
			if r.Form.Get("InstanceId.1") != "i-old" || r.Form.Get("InstanceId.2") != "" {
				t.Error(r.Form)
			}
			terminated = true
			_, _ = fmt.Fprint(w, "<TerminateInstancesResponse/>")
		default:
			t.Error(r.Form)
		}
	}))
	defer api.Close()
	ec := ec2.NewFromConfig(aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("x", "x", "")}, func(o *ec2.Options) { o.BaseEndpoint = &api.URL })
	f := WorkflowFleet{EC2: ec}
	if err := f.ReapExpired(t.Context(), "only-this-fleet", now); err != nil || !terminated {
		t.Fatal(err, terminated)
	}
}

type jobLookup struct{ record *events.JobInfo }

func (j *jobLookup) GetJobByJobID(context.Context, int64) (*events.JobInfo, error) {
	return j.record, nil
}

func TestWorkflowFleetWithProviderAPIs(t *testing.T) {
	ctx := t.Context()
	id := strings.Repeat("f", 64)
	b := Box{ID: id, Repo: "org/repo", Created: time.Now().Unix()}
	label := fleet.TestboxLabel(41, id)
	var pending, running, cancelled, terminated, duplicateCancelled bool
	pending = true
	client := mockWorkflowAPI(t, id, label, &running, &cancelled, &duplicateCancelled)
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e := r.ParseForm(); e != nil {
			t.Error(e)
		}
		switch r.Form.Get("Action") {
		case "DescribeInstances":
			state := "running"
			if terminated {
				state = "terminated"
			}
			_, _ = fmt.Fprintf(w, `<DescribeInstancesResponse><reservationSet><item><instancesSet><item><instanceId>i-12345</instanceId><instanceState><name>%s</name></instanceState></item></instancesSet></item></reservationSet></DescribeInstancesResponse>`, state)
		case "TerminateInstances":
			if r.Form.Get("InstanceId.1") != "i-12345" {
				t.Error("wrong target")
			}
			terminated = true
			_, _ = fmt.Fprint(w, "<TerminateInstancesResponse/>")
		default:
			t.Error(r.Form)
		}
	}))
	defer cloud.Close()
	job := &jobLookup{}
	f := WorkflowFleet{GitHub: client, Jobs: job, EC2: ec2.NewFromConfig(aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("x", "x", "")}, func(o *ec2.Options) { o.BaseEndpoint = &cloud.URL }), Ref: "main", Actor: "app[bot]", Enqueue: func(_ context.Context, repo string, run int64, j gh.TestboxJob) error {
		if repo != b.Repo || run != 41 || j.ID != 42 {
			t.Error(repo, run, j)
		}
		pending = false
		return nil
	}}
	if run, e := f.Dispatch(ctx, b); run != 41 || e != nil {
		t.Fatal(run, e)
	}
	view, e := f.Observe(ctx, b)
	if e != nil || view.RunID != 41 || !pending {
		t.Fatal("recovery provisioned an unbound job", view, e)
	}
	b.RunID = view.RunID
	b.DispatchRetried = true
	view, e = f.Observe(ctx, b)
	if e != nil || view.Ready || pending || !duplicateCancelled {
		t.Fatal(view, e)
	}
	running = true
	job.record = &events.JobInfo{JobID: 42, Repo: b.Repo, RunID: 41, OriginalLabel: label, InstanceID: "i-12345"}
	view, e = f.Observe(ctx, b)
	if e != nil || !view.Ready || view.Instance != job.record.InstanceID {
		t.Fatal(view, e)
	}
	b.Instance = view.Instance
	unavailable := b
	unavailable.RunID = 43
	if _, err := f.Close(ctx, unavailable); err == nil || !terminated {
		t.Fatal("GitHub outage blocked instance termination", err, terminated)
	}
	terminated = false
	done, e := f.Close(ctx, b)
	if e != nil || done || !cancelled || !terminated {
		t.Fatal(done, e)
	}
	done, e = f.Close(ctx, b)
	if e != nil || !done {
		t.Fatal(done, e)
	}
}

func mockWorkflowAPI(t *testing.T, id, label string, running, cancelled, duplicateCancelled *bool) *gh.Client {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orgs/org/installation":
			_, _ = fmt.Fprint(w, `{"id":7,"account":{"type":"Organization"}}`)
		case "/app/installations/7/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"token":"mock"}`)
		case "/repos/org/repo/actions/workflows/testbox.yml/dispatches":
			_, _ = fmt.Fprint(w, `{"workflow_run_id":41}`)
		case "/repos/org/repo/actions/workflows/testbox.yml/runs":
			if r.URL.Query().Get("actor") != "app[bot]" {
				t.Error("recovery not scoped to actor")
			}
			status := workflowQueued
			if *duplicateCancelled {
				status = workflowCompleted
			}
			_, _ = fmt.Fprintf(w, `{"workflow_runs":[{"id":41,"display_title":"TestBox %s","run_attempt":1},{"id":51,"display_title":"TestBox %s","run_attempt":1,"status":%q}]}`, id, id, status)
		case "/repos/org/repo/actions/runs/51/cancel":
			*duplicateCancelled = true
			w.WriteHeader(http.StatusAccepted)
		case "/repos/org/repo/actions/runs/43":
			http.Error(w, "GitHub unavailable", http.StatusServiceUnavailable)
		case "/repos/org/repo/actions/runs/41":
			status := workflowInProgress
			if *cancelled {
				status = workflowCompleted
			}
			_, _ = fmt.Fprintf(w, `{"id":41,"display_title":"TestBox %s","run_attempt":1,"status":%q}`, id, status)
		case "/repos/org/repo/actions/runs/41/attempts/1/jobs":
			if r.URL.Query().Get("page") != "2" {
				_, _ = fmt.Fprint(w, `{"jobs":[`+strings.Repeat(`{},`, 99)+`{}]}`)
				return
			}
			name := ""
			status := workflowQueued
			if *running {
				status = workflowInProgress
				name = "runner" + runner.NameSuffix("42", "i-12345")
			}
			_, _ = fmt.Fprintf(w, `{"jobs":[{"id":42,"name":"TestBox","status":%q,"runner_name":%q,"labels":[%q],"steps":[{"name":"Serve TestBox","status":"in_progress"}]}]}`, status, name, label)
		case "/repos/org/repo/actions/runs/41/cancel":
			*cancelled = true
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Error(r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	raw := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	client, err := gh.NewClient("1", base64.StdEncoding.EncodeToString(raw), gh.WithBaseURL(api.URL))
	if err != nil {
		t.Fatal(err)
	}
	return client
}
