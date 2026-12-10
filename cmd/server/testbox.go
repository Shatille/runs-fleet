package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/Shavakan/runs-fleet/internal/handler"
	"github.com/Shavakan/runs-fleet/pkg/fleet"
	gh "github.com/Shavakan/runs-fleet/pkg/github"
	"github.com/Shavakan/runs-fleet/pkg/queue"
	"github.com/Shavakan/runs-fleet/pkg/testbox"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/google/go-github/v57/github"
)

func (ws *webhookServer) setupTestbox(ctx context.Context, mux *http.ServeMux) error {
	table := os.Getenv("RUNS_FLEET_TESTBOX_TABLE")
	if table == "" {
		return nil
	}
	resource := os.Getenv("RUNS_FLEET_TESTBOX_RESOURCE")
	issuer := os.Getenv("RUNS_FLEET_TESTBOX_ISSUER")
	bucket := os.Getenv("RUNS_FLEET_TESTBOX_BUCKET")
	document := os.Getenv("RUNS_FLEET_TESTBOX_DOCUMENT")
	actor := os.Getenv("RUNS_FLEET_TESTBOX_DISPATCH_ACTOR")
	ref := os.Getenv("RUNS_FLEET_TESTBOX_REF")
	u, err := url.Parse(resource)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "/mcp" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return errors.New("TestBox resource must be the public HTTPS /mcp URL")
	}
	i, err := url.Parse(issuer)
	if err != nil || i.Scheme != "https" || i.Host == "" || bucket == "" || document == "" || actor == "" || ref == "" || ws.githubClient == nil {
		return errors.New("TestBox requires an HTTPS issuer, bucket, SSM document, workflow branch, dispatch actor and GitHub App")
	}
	if ws.dbClient == nil || !ws.dbClient.HasJobsTable() {
		return errors.New("TestBox requires the jobs table")
	}
	discover, cancel := context.WithTimeout(ctx, oidcDiscoveryTimeout)
	defer cancel()
	verify, err := testbox.NewVerifier(discover, issuer, resource)
	if err != nil {
		return fmt.Errorf("TestBox OAuth discovery: %w", err)
	}
	storage := testbox.DynamoStore{Client: dynamodb.NewFromConfig(ws.awsCfg), Table: table}
	service := &testbox.Service{Store: storage, Now: time.Now, Resource: resource}
	workflowFleet := testbox.WorkflowFleet{GitHub: ws.githubClient, Jobs: ws.dbClient, EC2: ec2.NewFromConfig(ws.awsCfg), Ref: ref, Actor: actor, Enqueue: func(ctx context.Context, repo string, run int64, j gh.TestboxJob) error {
		msg, err := ws.enqueueTestbox(ctx, repo, run, j)
		if err != nil || ws.metricsPublisher == nil {
			return err
		}
		first, err := service.MarkEnqueued(ctx, fleet.TestboxID(run, msg.OriginalLabel), j.ID)
		if first && err == nil {
			handler.PublishJobQueuedMetrics(ctx, ws.metricsPublisher, msg)
		}
		return err
	}}
	ops := testbox.AWSOperations{Objects: s3.NewFromConfig(ws.awsCfg), SSM: ssm.NewFromConfig(ws.awsCfg), Bucket: bucket, Document: document}
	service.Fleet = workflowFleet
	ws.testboxCanProvision = service.CanProvision
	handler := testbox.Handler(service, ops, verify, resource, issuer)
	mux.Handle("/mcp", handler)
	mux.Handle("/.well-known/oauth-protected-resource/mcp", handler)
	ws.testboxSweep = func(ctx context.Context) {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := errors.Join(service.Sweep(ctx, ops), workflowFleet.ReapExpired(ctx, table, time.Now())); err != nil && ctx.Err() == nil {
					slog.ErrorContext(ctx, "TestBox reconciliation failed", "error", err)
				}
			}
		}
	}
	return nil
}

func (ws *webhookServer) enqueueTestbox(ctx context.Context, repo string, run int64, job gh.TestboxJob) (*queue.JobMessage, error) {
	event := &github.WorkflowJobEvent{Repo: &github.Repository{FullName: &repo}, WorkflowJob: &github.WorkflowJob{ID: &job.ID, RunID: &run, Labels: job.Labels}}
	msg, err := handler.HandleWorkflowJobQueued(ctx, event, ws.jobQueue, ws.dbClient, nil)
	if err != nil {
		return nil, err
	}
	if msg == nil {
		return nil, errors.New("invalid TestBox runner label")
	}
	return msg, nil
}
