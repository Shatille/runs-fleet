// Package worker provides queue message processing for the runs-fleet server.
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/Shavakan/runs-fleet/internal/handler"
	"github.com/Shavakan/runs-fleet/pkg/config"
	"github.com/Shavakan/runs-fleet/pkg/db"
	"github.com/Shavakan/runs-fleet/pkg/fleet"
	gh "github.com/Shavakan/runs-fleet/pkg/github"
	"github.com/Shavakan/runs-fleet/pkg/logging"
	"github.com/Shavakan/runs-fleet/pkg/metrics"
	"github.com/Shavakan/runs-fleet/pkg/pools"
	"github.com/Shavakan/runs-fleet/pkg/queue"
	"github.com/Shavakan/runs-fleet/pkg/runner"
	"github.com/Shavakan/runs-fleet/pkg/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var ec2Log = logging.WithComponent(logging.LogTypeQueue, "ec2-worker")

const (
	maxDeleteRetries      = 3
	maxFleetCreateRetries = 3
	maxJobRetries         = 2
)

// onDemandFallbackEligible reports whether a fleet-creation failure for this job
// will be recovered by an on-demand requeue (a transient, self-healing condition)
// rather than being terminal. Shared by the direct and ec2-worker paths so their
// failure-log level and their recovery branch stay in lockstep.
func onDemandFallbackEligible(job *queue.JobMessage) bool {
	return job.Spot && !job.ForceOnDemand && job.RetryCount < maxJobRetries
}

// Metric label constants for the job-assignment and queue families.
const (
	queueMain                 = "main"
	sourceWarmPool            = "warm_pool"
	sourceColdStart           = "cold_start"
	schedulingFailureJobClaim = "job_claim"
	// schedulingFailureFleetCreate is emitted when fleet creation fails and the
	// job is not eligible for an on-demand fallback requeue (already on-demand, or
	// the retry cap is reached): we have given up on assigning a runner, so the
	// failure side of the fulfillment SLA must record it.
	schedulingFailureFleetCreate = "fleet_create"

	// requeueReasonOnDemandFallback is emitted when the ec2-worker re-enqueues a
	// spot job as on-demand after fleet creation fails.
	requeueReasonOnDemandFallback = "on_demand_fallback"
	// requeueReasonDirectFleetFailure is emitted when the direct (webhook) path
	// hands a job back to the durable queue after fleet creation fails, so the
	// ec2-worker can retry it with its on-demand fallback.
	requeueReasonDirectFleetFailure = "direct_fleet_failure"
	// discardReasonAlreadyClaimed labels the log line when the ec2-worker drops an
	// SQS message whose job was already claimed by a concurrent processor (typically
	// the direct path).
	discardReasonAlreadyClaimed = "already_claimed"
	// dedupPathQueue is the jobs_deduplicated path label for the durable-queue path
	// dropping its copy after the fast direct path won the claim. This dedup is a
	// success, not a fulfillment failure, so it is intentionally NOT a scheduling
	// failure.
	dedupPathQueue = "queue"
)

var (
	// RetryDelay is the delay between retry attempts for queue operations.
	RetryDelay = 1 * time.Second
	// FleetRetryBaseDelay is the base delay for exponential backoff in fleet creation.
	FleetRetryBaseDelay = 2 * time.Second
)

// WarmPoolAssignerInterface defines warm pool assignment operations for testing.
type WarmPoolAssignerInterface interface {
	TryAssignToWarmPool(ctx context.Context, job *queue.JobMessage) (*WarmPoolResult, error)
}

// EC2WorkerDeps holds dependencies for the EC2 worker.
type EC2WorkerDeps struct {
	TestboxCanProvision func(context.Context, string, string, int64, int) (bool, error)
	Queue               queue.Queue
	Fleet               *fleet.Manager
	Pool                *pools.Manager
	Metrics             metrics.Publisher
	Runner              *runner.Manager
	DB                  *db.Client
	Config              *config.Config
	SubnetIndex         *uint64

	// LabelAliases re-resolves custom-label retries, whose requeue messages carry
	// only the registration label. Nil leaves alias retries unrecoverable.
	LabelAliases *gh.AliasResolver

	// WarmPoolAssigner allows injection of custom assigner for testing.
	// If nil, creates default WarmPoolAssigner from Pool, Runner, DB.
	WarmPoolAssigner WarmPoolAssignerInterface

	// CreateFleetFn allows injection of a custom fleet creator for testing.
	// If nil, defaults to CreateFleetWithRetry against the embedded Fleet manager.
	CreateFleetFn func(ctx context.Context, spec *fleet.LaunchSpec) ([]string, error)

	// PrepareRunnersFn allows injection of a custom runner preparer for testing.
	// If nil, defaults to PrepareRunners against the embedded Runner manager.
	PrepareRunnersFn func(ctx context.Context, job *queue.JobMessage, instanceIDs []string) []string
}

func (d EC2WorkerDeps) createFleet(ctx context.Context, spec *fleet.LaunchSpec) ([]string, error) {
	if d.CreateFleetFn != nil {
		return d.CreateFleetFn(ctx, spec)
	}
	return CreateFleetWithRetry(ctx, d.Fleet, spec)
}

func (d EC2WorkerDeps) prepareRunners(ctx context.Context, job *queue.JobMessage, instanceIDs []string) []string {
	if d.PrepareRunnersFn != nil {
		return d.PrepareRunnersFn(ctx, job, instanceIDs)
	}
	if d.Runner == nil {
		return nil
	}
	return PrepareRunners(ctx, d.Runner, job, instanceIDs)
}

// RunEC2Worker starts the EC2 queue processing loop.
func RunEC2Worker(ctx context.Context, deps EC2WorkerDeps) {
	var observe ReceiveObserver
	var observeProcess ProcessObserver
	if deps.Metrics != nil {
		observe = func(c context.Context, result string) {
			_ = deps.Metrics.PublishQueueReceive(c, queueMain, result)
		}
		observeProcess = func(c context.Context, result string, seconds float64) {
			_ = deps.Metrics.PublishMessageProcessingSeconds(c, queueMain, result, seconds)
		}
	}
	RunWorkerLoopWithObservers(ctx, "EC2", deps.Queue, func(ctx context.Context, msg queue.Message) {
		processEC2Message(ctx, deps, msg)
	}, observe, observeProcess)
}

//nolint:gocyclo // Core message processing with warm pool + cold start paths
func processEC2Message(ctx context.Context, deps EC2WorkerDeps, msg queue.Message) {
	jobProcessed := false
	poisonMessage := false
	alreadyClaimed := false
	claimExhausted := false
	// Captured for the discard log below, which runs in a defer declared before
	// the message body is unmarshalled.
	var retryCount int

	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), config.CleanupTimeout)
		defer cleanupCancel()

		if jobProcessed {
			if err := deleteMessageWithRetry(cleanupCtx, deps.Queue, msg.Handle); err != nil {
				ec2Log.Error(cleanupCtx, "message delete failed", slog.String("error", err.Error()))
			}
			if deps.Metrics != nil {
				if err := deps.Metrics.PublishQueueDepth(cleanupCtx, queueMain, -1); err != nil {
					ec2Log.Error(cleanupCtx, "queue depth metric failed", slog.String("error", err.Error()))
				}
			}
		}

		if alreadyClaimed {
			// The SQS copy of a job that a concurrent processor (typically the
			// direct/webhook path) already claimed. Dropping it is correct dedup,
			// the load-bearing half of the dual-path race. Count it as a dedup, NOT
			// a scheduling failure: the job did get a runner via the winning path,
			// so it must not deflate the fulfillment SLA.
			//
			// A discarded RE-DISPATCH is different and is logged at info: the
			// message existed to recover a job that had no runner, so dropping it
			// means the recovery silently failed and the job starves. Leaving that
			// case at debug hid exactly such a regression in production.
			if retryCount > 0 {
				ec2Log.Info(cleanupCtx, "discarding already-claimed re-dispatch",
					slog.String("reason", discardReasonAlreadyClaimed),
					slog.Int("retry_count", retryCount))
			} else {
				ec2Log.Debug(cleanupCtx, "discarding already-claimed message",
					slog.String("reason", discardReasonAlreadyClaimed))
			}
			if err := deleteMessageWithRetry(cleanupCtx, deps.Queue, msg.Handle); err != nil {
				ec2Log.Error(cleanupCtx, "already claimed message delete failed", slog.String("error", err.Error()))
			}
			if deps.Metrics != nil {
				if err := deps.Metrics.PublishJobDeduplicated(cleanupCtx, dedupPathQueue); err != nil {
					ec2Log.Error(cleanupCtx, "already-claimed dedup metric failed", slog.String("error", err.Error()))
				}
				if err := deps.Metrics.PublishQueueDepth(cleanupCtx, queueMain, -1); err != nil {
					ec2Log.Error(cleanupCtx, "queue depth metric failed", slog.String("error", err.Error()))
				}
			}
		}

		if claimExhausted {
			// The claim lease was exhausted and the job marked terminal;
			// failJobClaimExhausted already emitted the scheduling failure. Just drop
			// the message and decrement depth — this is a failure, NOT a dedup, so it
			// must not emit jobs_deduplicated.
			if err := deleteMessageWithRetry(cleanupCtx, deps.Queue, msg.Handle); err != nil {
				ec2Log.Error(cleanupCtx, "claim-exhausted message delete failed", slog.String("error", err.Error()))
			}
			if deps.Metrics != nil {
				if err := deps.Metrics.PublishQueueDepth(cleanupCtx, queueMain, -1); err != nil {
					ec2Log.Error(cleanupCtx, "queue depth metric failed", slog.String("error", err.Error()))
				}
			}
		}

		if poisonMessage && deps.Metrics != nil {
			if err := deps.Metrics.PublishQueueDepth(cleanupCtx, queueMain, -1); err != nil {
				ec2Log.Error(cleanupCtx, "queue depth metric failed", slog.String("error", err.Error()))
			}
		}
	}()

	var job queue.JobMessage
	if err := json.Unmarshal([]byte(msg.Body), &job); err != nil {
		ec2Log.Warn(ctx, "poison message", slog.String("error", err.Error()))
		poisonMessage = true
		_ = deleteMessageWithRetry(ctx, deps.Queue, msg.Handle)
		if deps.Metrics != nil {
			metricCtx, metricCancel := context.WithTimeout(ctx, config.ShortTimeout)
			defer metricCancel()
			_ = deps.Metrics.PublishMessageDeletionFailure(metricCtx, queueMain)
		}
		return
	}

	if box := fleet.TestboxID(job.RunID, job.OriginalLabel); box != "" {
		if deps.TestboxCanProvision == nil {
			jobProcessed = true
			return
		}
		allowed, checkErr := deps.TestboxCanProvision(ctx, box, job.Repo, job.RunID, job.RetryCount)
		if checkErr != nil {
			ec2Log.Error(ctx, "testbox reservation lookup failed", "error", checkErr)
			return
		}
		if !allowed {
			jobProcessed = true
			return
		}
	}
	retryCount = job.RetryCount

	if tp := job.Traceparent; tp != "" {
		ctx = tracing.ExtractTraceContext(tp)
	}
	// Stash task identity so all downstream logs (including deep AWS calls)
	// carry job_id/run_id/repo without restating them at each site.
	ctx = logging.ContextWithJob(ctx, job.JobID, job.RunID, job.Repo)
	ctx, span := tracing.Tracer().Start(ctx, "worker.process_job",
		trace.WithAttributes(
			attribute.Int64("job.id", job.JobID),
			attribute.String("job.pool", job.Pool),
			attribute.String("job.instance_type", job.InstanceType),
			attribute.Bool("job.spot", job.Spot),
		))
	defer span.End()

	if err := recoverJobPlacement(&job, deps.LabelAliases); err != nil {
		ec2Log.Error(ctx, "job placement recovery failed", slog.String("error", err.Error()))
		return
	}

	if deps.DB != nil && deps.DB.HasJobsTable() {
		if err := deps.DB.ClaimJob(ctx, job.JobID, job.RunID, job.Repo); err != nil {
			if errors.Is(err, db.ErrJobAlreadyClaimed) {
				alreadyClaimed = true
				return
			}
			if errors.Is(err, db.ErrJobClaimExhausted) {
				// The lease has been re-claimed claimMaxAttempts times without ever
				// provisioning. Mark the job terminal and drop the message so it
				// surfaces as a hard failure instead of re-claiming forever. If the
				// terminal write fails, leave the message for redelivery rather than
				// deleting it: dropping it here would strand the job in claiming.
				if ferr := failJobClaimExhausted(ctx, deps, &job); ferr == nil {
					claimExhausted = true
				}
				return
			}
			if deps.Metrics != nil {
				_ = deps.Metrics.PublishSchedulingFailure(ctx, schedulingFailureJobClaim)
			}
			return
		}
	}

	if job.Pool != "" {
		var assigner WarmPoolAssignerInterface
		if deps.WarmPoolAssigner != nil {
			assigner = deps.WarmPoolAssigner
		} else {
			assigner = &WarmPoolAssigner{
				Pool:         deps.Pool,
				Runner:       deps.Runner,
				DB:           deps.DB,
				LabelAliases: deps.LabelAliases,
			}
		}
		result, err := assigner.TryAssignToWarmPool(ctx, &job)
		if err != nil {
			// Non-terminal: a cold-start fleet creation follows below. Reserve ERROR
			// for that terminal path so warm-pool capacity blips don't page.
			ec2Log.Warn(ctx, "warm pool assignment failed; falling back to cold start",
				slog.String(logging.KeyPoolName, job.Pool),
				slog.String("error", err.Error()))
		} else if result.Assigned {
			jobProcessed = true
			if deps.Metrics != nil {
				_ = deps.Metrics.PublishJobAssigned(ctx, job.Pool, sourceWarmPool, job.Repo)
				publishJobWait(ctx, deps.Metrics, job.Pool, sourceWarmPool, msg.SentAt)
			}
			ec2Log.Info(ctx, "job assigned to warm pool",
				slog.String(logging.KeyInstanceID, result.InstanceID))
			return
		}
	}

	if deps.Fleet == nil {
		ec2Log.Error(ctx, "fleet manager nil")
		return
	}

	spec := &fleet.LaunchSpec{
		OriginalLabel:   job.OriginalLabel,
		RunID:           job.RunID,
		InstanceType:    job.InstanceType,
		InstanceTypes:   job.InstanceTypes,
		SubnetID:        SelectSubnet(deps.Config, deps.SubnetIndex),
		SubnetIDs:       deps.Config.SubnetIDs,
		Spot:            job.Spot,
		Pool:            job.Pool,
		Repo:            job.Repo,
		ForceOnDemand:   job.ForceOnDemand,
		RetryCount:      job.RetryCount,
		Arch:            job.Arch,
		StorageGiB:      job.StorageGiB,
		ThroughputMiBps: job.ThroughputMiBps,
		Conditions:      BuildRunnerConditions(&job),
	}

	instanceIDs, err := deps.createFleet(ctx, spec)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		// When the job can fall back to on-demand, this is a transient, self-healing
		// condition (WARN); reserve ERROR for the terminal give-up below.
		if onDemandFallbackEligible(&job) {
			ec2Log.Warn(ctx, "fleet creation failed; retrying on-demand",
				slog.String("error", err.Error()))
		} else {
			ec2Log.Error(ctx, "fleet creation failed; no fallback available",
				slog.String("error", err.Error()))
		}
		if deps.DB != nil && deps.DB.HasJobsTable() {
			// Release the claim on a fresh context; the job ctx may already be
			// expired on a wedged connection, and a leaked claim would block the
			// on-demand fallback requeue below from re-claiming the job.
			cleanupCtx, cancel := context.WithTimeout(context.Background(), config.CleanupTimeout)
			cleanupCtx = logging.ContextWithJob(cleanupCtx, job.JobID, job.RunID, job.Repo)
			if err := deps.DB.DeleteJobClaim(cleanupCtx, job.JobID); err != nil {
				ec2Log.Error(cleanupCtx, "job claim delete failed",
					slog.String("error", err.Error()))
			}
			cancel()
		}

		if onDemandFallbackEligible(&job) {
			handleOnDemandFallback(ctx, deps, &job, msg.Handle)
			return
		}

		// Not eligible for an on-demand fallback (already on-demand, or the retry
		// cap is reached): we are giving up on assigning a runner for this request.
		// Record the failure side of the fulfillment SLA. The SQS message is left
		// for redelivery / DLQ as before; this only makes the give-up observable.
		if deps.Metrics != nil {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), config.CleanupTimeout)
			cleanupCtx = logging.ContextWithJob(cleanupCtx, job.JobID, job.RunID, job.Repo)
			if err := deps.Metrics.PublishSchedulingFailure(cleanupCtx, schedulingFailureFleetCreate); err != nil {
				ec2Log.Error(cleanupCtx, "scheduling failure metric failed", slog.String("error", err.Error()))
			}
			cancel()
		}
		return
	}

	jobProcessed = true

	SaveJobRecords(ctx, deps.DB, &job, instanceIDs)

	if failed := deps.prepareRunners(ctx, &job, instanceIDs); len(failed) > 0 {
		// Runner config could not be written (e.g. SSM throttled). The launched
		// instances would boot without config and never register, so do not mark
		// the job done: release the claim and leave the SQS message for redelivery
		// so the job is retried on a fresh instance. The config-less instances are
		// reaped by housekeeping.
		span.SetStatus(codes.Error, "runner preparation failed")
		jobProcessed = false
		if deps.DB != nil && deps.DB.HasJobsTable() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), config.CleanupTimeout)
			cleanupCtx = logging.ContextWithJob(cleanupCtx, job.JobID, job.RunID, job.Repo)
			if err := deps.DB.DeleteJobClaim(cleanupCtx, job.JobID); err != nil {
				ec2Log.Error(cleanupCtx, "job claim delete failed after prep failure",
					slog.String("error", err.Error()))
			}
			cancel()
		}
		ec2Log.Error(ctx, "runner preparation failed; job left for redelivery",
			slog.Int("failed_instances", len(failed)))
		return
	}

	if deps.Pool != nil {
		for _, instanceID := range instanceIDs {
			deps.Pool.MarkInstanceBusy(instanceID)
		}
	}

	if deps.Metrics != nil {
		_ = deps.Metrics.PublishJobAssigned(ctx, job.Pool, sourceColdStart, job.Repo)
		publishJobWait(ctx, deps.Metrics, job.Pool, sourceColdStart, msg.SentAt)
	}

	ec2Log.Info(ctx, "instances launched",
		slog.Int(logging.KeyCount, len(instanceIDs)))
}

// SelectSubnet returns the next private subnet ID in round-robin fashion.
// Returns empty string if no private subnets are configured.
func SelectSubnet(cfg *config.Config, subnetIndex *uint64) string {
	if len(cfg.SubnetIDs) == 0 {
		return ""
	}
	idx := atomic.AddUint64(subnetIndex, 1) - 1
	return cfg.SubnetIDs[idx%uint64(len(cfg.SubnetIDs))]
}

// fleetManagerInterface is the subset of *fleet.Manager used by CreateFleetWithRetry.
type fleetManagerInterface interface {
	CreateFleet(ctx context.Context, spec *fleet.LaunchSpec) ([]string, error)
}

// CreateFleetWithRetry attempts to create a fleet with exponential backoff.
func CreateFleetWithRetry(ctx context.Context, f fleetManagerInterface, spec *fleet.LaunchSpec) ([]string, error) {
	var instanceIDs []string
	var err error
	for attempt := 0; attempt < maxFleetCreateRetries; attempt++ {
		if attempt > 0 {
			backoff := FleetRetryBaseDelay * time.Duration(1<<uint(attempt-1))
			time.Sleep(backoff)
		}

		instanceIDs, err = f.CreateFleet(ctx, spec)
		if err == nil {
			return instanceIDs, nil
		}
	}
	return nil, fmt.Errorf("failed after %d attempts: %w", maxFleetCreateRetries, err)
}

// SaveJobRecords saves job records to DynamoDB.
func SaveJobRecords(ctx context.Context, dbc *db.Client, job *queue.JobMessage, instanceIDs []string) {
	if dbc == nil || !dbc.HasJobsTable() {
		return
	}
	for _, instanceID := range instanceIDs {
		jobRecord := &db.JobRecord{
			JobID:         job.JobID,
			RunID:         job.RunID,
			Repo:          job.Repo,
			InstanceID:    instanceID,
			InstanceType:  job.InstanceType,
			Pool:          job.Pool,
			Spot:          job.Spot,
			RetryCount:    job.RetryCount,
			Traceparent:   job.Traceparent,
			OriginalLabel: job.OriginalLabel,
		}
		var saveErr error
		for attempt := 0; attempt < 3; attempt++ {
			if saveErr = dbc.SaveJob(ctx, jobRecord); saveErr == nil {
				break
			}
			if attempt < 2 {
				time.Sleep(time.Duration(1<<attempt) * 100 * time.Millisecond)
			}
		}
		if saveErr != nil {
			ec2Log.Error(ctx, "job record save failed",
				slog.String(logging.KeyInstanceID, instanceID),
				slog.String("error", saveErr.Error()))
		}
	}
}

// PrepareRunners writes runner configurations (to SSM) for each instance and
// returns the IDs of instances whose preparation failed. A non-empty result is
// fatal for the job: a launched instance with no config never registers, so the
// caller must fail the job rather than mark it done.
func PrepareRunners(ctx context.Context, preparer RunnerPreparer, job *queue.JobMessage, instanceIDs []string) []string {
	if preparer == nil {
		return nil
	}
	var failed []string
	for _, instanceID := range instanceIDs {
		// Stash instance_id so the runner manager's config logs (fetching token,
		// storing config, config stored) carry it on the direct/cold-start path,
		// matching the warm-pool path which stashes it before PrepareRunner.
		instanceCtx := logging.ContextWith(ctx, slog.String(logging.KeyInstanceID, instanceID))
		label := handler.BuildRunnerLabel(instanceCtx, job)
		prepareReq := runner.PrepareRunnerRequest{
			InstanceID: instanceID,
			JobID:      fmt.Sprintf("%d", job.JobID),
			RunID:      fmt.Sprintf("%d", job.RunID),
			Repo:       job.Repo,
			Labels:     []string{label},
			Pool:       job.Pool,
			Conditions: BuildRunnerConditions(job),
		}
		if err := preparer.PrepareRunner(instanceCtx, prepareReq); err != nil {
			ec2Log.Error(instanceCtx, "runner config preparation failed",
				slog.String("error", err.Error()))
			failed = append(failed, instanceID)
		}
	}
	return failed
}

// BuildOnDemandFallbackJob constructs the requeue message used by both cold-start
// paths when fleet creation fails on spot capacity: it forces on-demand and bumps
// RetryCount so the FIFO dedup id (job_id-retry_count) changes and SQS does not
// drop the requeue as a duplicate of the original. It is the single source of
// truth for the fallback message so the ec2-worker and the direct path cannot
// diverge in what they re-enqueue.
func BuildOnDemandFallbackJob(job *queue.JobMessage) *queue.JobMessage {
	fallback := *job
	fallback.Spot = false
	fallback.ForceOnDemand = true
	fallback.RetryCount++
	return &fallback
}

func handleOnDemandFallback(_ context.Context, deps EC2WorkerDeps, job *queue.JobMessage, msgHandle string) {
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), config.CleanupTimeout)
	defer cleanupCancel()
	cleanupCtx = logging.ContextWithJob(cleanupCtx, job.JobID, job.RunID, job.Repo)

	fallbackJob := BuildOnDemandFallbackJob(job)

	// Send before delete so a failed requeue leaves the original for redelivery.
	if sendErr := sendMessageWithRetry(cleanupCtx, deps.Queue, fallbackJob); sendErr != nil {
		ec2Log.Error(cleanupCtx, "on-demand fallback requeue failed, leaving original message for redelivery",
			slog.String("error", sendErr.Error()))
		return
	}

	ec2Log.Info(cleanupCtx, "job requeued with on-demand fallback",
		slog.Int("retry_count", fallbackJob.RetryCount))
	if deps.Metrics != nil {
		if err := deps.Metrics.PublishJobRequeued(cleanupCtx, requeueReasonOnDemandFallback); err != nil {
			ec2Log.Error(cleanupCtx, "job requeued metric failed", slog.String("error", err.Error()))
		}
	}

	// Delete only after a successful send. A failed delete is non-fatal: any
	// redelivered duplicate is deduped by ClaimJob's job-id claim.
	if delErr := deleteMessageWithRetry(cleanupCtx, deps.Queue, msgHandle); delErr != nil {
		ec2Log.Error(cleanupCtx, "original message delete failed after fallback requeue (duplicate possible, deduped by claim)",
			slog.String("error", delErr.Error()))
	}
}

// publishJobWait emits the enqueue->assignment latency for the current
// assignment. sentAt is the SQS SentTimestamp surfaced on the message; it is the
// zero value when unavailable (non-SQS backend or missing attribute), in which
// case the metric is skipped. A negative elapsed (clock skew) is clamped to 0.
func publishJobWait(ctx context.Context, m metrics.Publisher, pool, source string, sentAt time.Time) {
	if m == nil || sentAt.IsZero() {
		return
	}
	waited := time.Since(sentAt).Seconds()
	if waited < 0 {
		waited = 0
	}
	_ = m.PublishJobWaitSeconds(ctx, pool, source, waited)
}

func deleteMessageWithRetry(ctx context.Context, q queue.Queue, receiptHandle string) error {
	err := q.DeleteMessage(ctx, receiptHandle)
	for attempts := 1; attempts < maxDeleteRetries && err != nil; attempts++ {
		time.Sleep(RetryDelay)
		err = q.DeleteMessage(ctx, receiptHandle)
	}
	return err
}

func sendMessageWithRetry(ctx context.Context, q queue.Queue, job *queue.JobMessage) error {
	err := q.SendMessage(ctx, job)
	for attempts := 1; attempts < maxDeleteRetries && err != nil; attempts++ {
		time.Sleep(RetryDelay)
		err = q.SendMessage(ctx, job)
	}
	return err
}

// failJobClaimExhausted marks a job terminal after its claim lease has been
// re-claimed claimMaxAttempts times without ever provisioning. The job record
// now carries identity (run_id, repo) from the lease, so the error status is
// observable in the admin UI and stale-job recovery instead of looping. It
// returns the terminal-write error so the caller can keep the SQS message for
// redelivery instead of deleting it on a failed transition.
func failJobClaimExhausted(ctx context.Context, deps EC2WorkerDeps, job *queue.JobMessage) error {
	ec2Log.Error(ctx, "job claim attempts exhausted; marking terminal",
		slog.Int64(logging.KeyJobID, job.JobID))
	if deps.DB == nil || !deps.DB.HasJobsTable() {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), config.CleanupTimeout)
	defer cancel()
	cleanupCtx = logging.ContextWithJob(cleanupCtx, job.JobID, job.RunID, job.Repo)
	if err := deps.DB.FailExhaustedClaim(cleanupCtx, job.JobID); err != nil {
		ec2Log.Error(cleanupCtx, "mark job terminal failed after claim exhaustion",
			slog.String("error", err.Error()))
		return err
	}
	if deps.Metrics != nil {
		_ = deps.Metrics.PublishSchedulingFailure(cleanupCtx, schedulingFailureJobClaim)
	}
	return nil
}
