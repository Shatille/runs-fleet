package main

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Shavakan/runs-fleet/pkg/fleet"
	gh "github.com/Shavakan/runs-fleet/pkg/github"
	"github.com/google/go-github/v57/github"
)

func TestTestboxDisabledAndIncomplete(t *testing.T) {
	w := &webhookServer{}
	t.Setenv("RUNS_FLEET_TESTBOX_TABLE", "")
	if err := w.setupTestbox(context.Background(), http.NewServeMux()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUNS_FLEET_TESTBOX_TABLE", "boxes")
	if err := w.setupTestbox(context.Background(), http.NewServeMux()); err == nil {
		t.Fatal("partial enabled config accepted")
	}
}

func TestTestboxQueueAdmission(t *testing.T) {
	q := &mockQueue{}
	ws := webhookServer{jobQueue: q}
	repo := "org/repo"
	job := github.WorkflowJob{ID: github.Int64(6), RunID: github.Int64(7), Labels: []string{fleet.TestboxLabel(7, strings.Repeat("a", 64))}}
	event := &github.WorkflowJobEvent{Action: github.String("queued"), Repo: &github.Repository{FullName: &repo}, WorkflowJob: &job}
	if ok, _, _ := ws.processWebhookEvent(t.Context(), event); ok || len(q.sentMessages) != 0 {
		t.Fatal("unreserved webhook triggered a launch")
	}
	job.RunID = github.Int64(8)
	if ok, _, _ := ws.processWebhookEvent(t.Context(), event); ok || len(q.sentMessages) != 0 {
		t.Fatal("copied reserved label admitted")
	}
	job.Labels[0] = strings.ToUpper(job.Labels[0])
	if ok, _, _ := ws.processWebhookEvent(t.Context(), event); ok {
		t.Fatal("case variation of copied label admitted")
	}
	job.Labels[0] = fleet.TestboxLabel(7, strings.Repeat("a", 64))
	job.RunID = github.Int64(7)
	_, err := ws.enqueueTestbox(t.Context(), repo, 7, gh.TestboxJob{ID: 6, Labels: job.Labels})
	if err != nil || len(q.sentMessages) != 1 {
		t.Fatal(err, q.sentMessages)
	}
	job.Labels = []string{"runs-fleet", "unrelated/testbox=custom"}
	if ok, _, _ := ws.processWebhookEvent(t.Context(), event); !ok || len(q.sentMessages) != 2 {
		t.Fatal("ordinary job lost")
	}
	sent := q.sentMessages[0]
	if sent.Pool != "" || sent.Spot || sent.OriginalLabel != fleet.TestboxLabel(7, strings.Repeat("a", 64)) || sent.Repo != repo {
		t.Fatal(sent)
	}
}
