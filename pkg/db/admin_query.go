package db

import (
	"cmp"
	"strings"
	"time"
)

func adminStatusGroup(status JobStatus) string {
	switch status {
	case JobStatusCompleted, JobStatusSuccess:
		return string(JobStatusCompleted)
	case JobStatusFailed, JobStatusError, JobStatusAgentFailure, JobStatusAgentTimeout, JobStatusAgentInterrupted:
		return string(JobStatusFailed)
	case JobStatusLaunched, JobStatusRunning, JobStatusClaiming:
		return "active"
	default:
		return string(status)
	}
}

func compareAdminJobs(a, b AdminJobEntry, field string) int {
	switch field {
	case "job_id":
		return cmp.Compare(a.JobID, b.JobID)
	case "repo":
		return strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo))
	case "status":
		return strings.Compare(a.Status, b.Status)
	case "pool":
		return strings.Compare(a.Pool, b.Pool)
	case "duration":
		return cmp.Compare(adminJobSeconds(a), adminJobSeconds(b))
	default:
		return a.CreatedAt.Compare(b.CreatedAt)
	}
}

func adminJobSeconds(j AdminJobEntry) int {
	if !j.CompletedAt.IsZero() || j.DurationSeconds > 0 {
		return j.DurationSeconds
	}
	start := j.StartedAt
	if start.IsZero() {
		start = j.CreatedAt
	}
	if start.IsZero() {
		return 0
	}
	return max(0, int(time.Since(start).Seconds()))
}
