package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// TestboxRun contains the dispatch identity and workflow lifecycle reported by GitHub.
type TestboxRun struct {
	ID         int64  `json:"id"`
	Title      string `json:"display_title"`
	Status     string `json:"status"`
	Attempt    int    `json:"run_attempt"`
	Conclusion string `json:"conclusion"`
}

// TestboxJob carries the actual runner and setup-step status for the selected job.
type TestboxJob struct {
	ID                       int64
	Name, Status, Conclusion string
	Labels                   []string
	Runner                   string `json:"runner_name"`
	Steps                    []TestboxStep
}

// TestboxStep describes a workflow step as reported by the Actions jobs API.
type TestboxStep struct{ Name, Status, Conclusion string }

func (c *Client) testboxRequest(ctx context.Context, method, repo, path string, payload, out any) (int, error) {
	owner, _, err := splitRepo(repo)
	if err != nil {
		return 0, err
	}
	token, err := c.getInstallationToken(ctx, owner)
	if err != nil {
		return 0, err
	}
	var body bytes.Buffer
	if payload != nil {
		if err = json.NewEncoder(&body).Encode(payload); err != nil {
			return 0, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+"/repos/"+repo+"/actions/"+path, &body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, fmt.Errorf("GitHub TestBox %s: HTTP %d", method, resp.StatusCode)
	}
	if out != nil {
		err = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode, err
}

// ErrDispatchRejected identifies a dispatch that GitHub definitively declined.
var ErrDispatchRejected = errors.New("GitHub rejected TestBox dispatch")

// DispatchTestbox starts the installed workflow on the operator-selected branch.
func (c *Client) DispatchTestbox(ctx context.Context, repo, ref, id string) (int64, error) {
	var out struct {
		ID int64 `json:"workflow_run_id"`
	}
	status, err := c.testboxRequest(ctx, "POST", repo, "workflows/testbox.yml/dispatches", map[string]any{"ref": ref, "inputs": map[string]string{"box": id}}, &out)
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusUnprocessableEntity:
		return 0, errors.Join(ErrDispatchRejected, err)
	}
	if err == nil && out.ID <= 0 {
		return 0, fmt.Errorf("dispatch response missing run ID")
	}
	return out.ID, err
}

// FindTestboxes lists matching dispatches, scoped to workflow, branch and actor.
func (c *Client) FindTestboxes(ctx context.Context, repo, ref, id string, created int64, actor string) ([]TestboxRun, error) {
	var matches []TestboxRun
	q := url.Values{"event": {"workflow_dispatch"}, "branch": {ref}, "per_page": {"100"}, "created": {">=" + time.Unix(created-60, 0).UTC().Format(time.RFC3339)}}
	q.Set("actor", actor)
	for page := 1; ; page++ {
		q.Set("page", fmt.Sprint(page))
		var list struct {
			Runs []TestboxRun `json:"workflow_runs"`
		}
		_, err := c.testboxRequest(ctx, "GET", repo, "workflows/testbox.yml/runs?"+q.Encode(), nil, &list)
		if err != nil {
			return nil, err
		}
		for _, r := range list.Runs {
			if r.Title == "TestBox "+id {
				matches = append(matches, r)
			}
		}
		if len(list.Runs) < 100 {
			return matches, nil
		}
	}
}

// TestboxRun reads the authoritative status of a dispatched workflow.
func (c *Client) TestboxRun(ctx context.Context, repo string, id int64) (TestboxRun, error) {
	var out TestboxRun
	_, err := c.testboxRequest(ctx, "GET", repo, fmt.Sprintf("runs/%d", id), nil, &out)
	return out, err
}

// TestboxJob reads the TestBox job from the first attempt of a workflow run.
func (c *Client) TestboxJob(ctx context.Context, repo string, run int64) (TestboxJob, error) {
	for page := 1; ; page++ {
		var out struct{ Jobs []TestboxJob }
		_, err := c.testboxRequest(ctx, "GET", repo, fmt.Sprintf("runs/%d/attempts/1/jobs?per_page=100&page=%d", run, page), nil, &out)
		if err != nil {
			return TestboxJob{}, err
		}
		for _, job := range out.Jobs {
			if strings.EqualFold(job.Name, "TestBox") {
				return job, nil
			}
		}
		if len(out.Jobs) < 100 {
			return TestboxJob{}, nil
		}
	}
}

// CancelTestbox tolerates a run completing concurrently with cancellation.
func (c *Client) CancelTestbox(ctx context.Context, repo string, run int64) error {
	status, err := c.testboxRequest(ctx, "POST", repo, fmt.Sprintf("runs/%d/cancel", run), nil, nil)
	if status == http.StatusConflict {
		return nil
	}
	return err
}
