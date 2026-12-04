package db

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestAdminSearchAndSortBeforePagination(t *testing.T) {
	items := []map[string]types.AttributeValue{
		{"job_id": &types.AttributeValueMemberN{Value: "1"}, "repo": &types.AttributeValueMemberS{Value: "org/other"}},
		{"job_id": &types.AttributeValueMemberN{Value: "2"}, "repo": &types.AttributeValueMemberS{Value: "org/target"}, "duration_seconds": &types.AttributeValueMemberN{Value: "20"}},
		{"job_id": &types.AttributeValueMemberN{Value: "3"}, "repo": &types.AttributeValueMemberS{Value: "ORG/TARGET"}, "duration_seconds": &types.AttributeValueMemberN{Value: "40"}},
	}
	c := &Client{jobsTable: "jobs", dynamoClient: &MockDynamoDBAPI{ScanFunc: func(context.Context, *dynamodb.ScanInput, ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
		return &dynamodb.ScanOutput{Items: items}, nil
	}}}
	jobs, total, err := c.ListJobsForAdmin(context.Background(), AdminJobFilter{Search: "target", Sort: "duration", Order: "desc", Limit: 1})
	if err != nil || total != 2 || len(jobs) != 1 || jobs[0].JobID != 3 {
		t.Fatalf("jobs=%+v total=%d err=%v", jobs, total, err)
	}
}

func TestAdminStatusGroups(t *testing.T) {
	for _, tc := range []struct {
		status JobStatus
		group  string
	}{
		{JobStatusSuccess, string(JobStatusCompleted)}, {JobStatusCompleted, string(JobStatusCompleted)},
		{JobStatusFailed, string(JobStatusFailed)}, {JobStatusAgentFailure, string(JobStatusFailed)}, {JobStatusAgentTimeout, string(JobStatusFailed)}, {JobStatusAgentInterrupted, string(JobStatusFailed)},
		{JobStatusLaunched, "active"}, {JobStatusRunning, "active"}, {JobStatusClaiming, "active"},
	} {
		if got := adminStatusGroup(tc.status); got != tc.group {
			t.Errorf("%s: got %s, want %s", tc.status, got, tc.group)
		}
	}
}

func TestAdminJobPreservesRecordedZeroExitCode(t *testing.T) {
	zero := parseJobItem(map[string]types.AttributeValue{"exit_code": &types.AttributeValueMemberN{Value: "0"}})
	if zero.ExitCode == nil || *zero.ExitCode != 0 || parseJobItem(nil).ExitCode != nil {
		t.Fatal("missing and recorded exit codes must remain distinct")
	}
}
