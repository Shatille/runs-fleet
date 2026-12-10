package testbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Shavakan/runs-fleet/pkg/events"
	"github.com/Shavakan/runs-fleet/pkg/fleet"
	gh "github.com/Shavakan/runs-fleet/pkg/github"
	"github.com/Shavakan/runs-fleet/pkg/runner"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

const (
	workflowQueued     = "queued"
	workflowCompleted  = "completed"
	workflowInProgress = "in_progress"
)

// Jobs resolves a GitHub job ID to its recorded EC2 assignment.
type Jobs interface {
	GetJobByJobID(context.Context, int64) (*events.JobInfo, error)
}

// WorkflowFleet reconciles workflow state with actual runner assignments.
type WorkflowFleet struct {
	GitHub  *gh.Client
	EC2     *ec2.Client
	Jobs    Jobs
	Ref     string
	Actor   string
	Enqueue func(context.Context, string, int64, gh.TestboxJob) error
}

// Dispatch requests one workflow on the configured branch.
func (f WorkflowFleet) Dispatch(ctx context.Context, b Box) (int64, error) {
	return f.GitHub.DispatchTestbox(ctx, b.Repo, f.Ref, b.ID)
}

func (f WorkflowFleet) workflow(ctx context.Context, b Box) (gh.TestboxRun, error) {
	if b.RunID == 0 {
		runs, err := f.GitHub.FindTestboxes(ctx, b.Repo, f.Ref, b.ID, b.Created, f.Actor)
		if err != nil || len(runs) == 0 {
			return gh.TestboxRun{}, err
		}
		return runs[0], nil
	}
	return f.GitHub.TestboxRun(ctx, b.Repo, b.RunID)
}

func (f WorkflowFleet) cancelDuplicates(ctx context.Context, b Box) (bool, error) {
	if !b.DispatchRetried {
		return true, nil
	}
	runs, err := f.GitHub.FindTestboxes(ctx, b.Repo, f.Ref, b.ID, b.Created, f.Actor)
	if err != nil {
		return false, err
	}
	done := true
	var failures error
	for _, run := range runs {
		if run.ID != b.RunID && run.Status != workflowCompleted {
			done = false
			failures = errors.Join(failures, f.GitHub.CancelTestbox(ctx, b.Repo, run.ID))
		}
	}
	return done, failures
}

func matchesJob(b Box, job gh.TestboxJob, row *events.JobInfo) bool {
	if row == nil || row.RunID != b.RunID || row.JobID != job.ID || !strings.EqualFold(row.Repo, b.Repo) || row.Pool != "" || row.WarmPoolHit || row.InstanceID == "" {
		return false
	}
	label := fleet.TestboxLabel(b.RunID, b.ID)
	return slices.Contains(job.Labels, label) && row.OriginalLabel == label && strings.HasSuffix(job.Runner, runner.NameSuffix(strconv.FormatInt(job.ID, 10), row.InstanceID))
}

// Observe provisions the selected run and confirms the actual runner before declaring readiness.
func (f WorkflowFleet) Observe(ctx context.Context, b Box) (Observation, error) {
	run, err := f.workflow(ctx, b)
	if err != nil || run.ID == 0 {
		return Observation{}, err
	}
	view := Observation{RunID: run.ID, Done: run.Status == workflowCompleted || run.Attempt != 1}
	if run.Title != "TestBox "+b.ID {
		return Observation{}, errors.New("unexpected TestBox workflow title")
	}
	if b.RunID != 0 {
		if _, err = f.cancelDuplicates(ctx, b); err != nil {
			return view, err
		}
	}
	if run.Conclusion != "" {
		view.Reason = "workflow " + run.Conclusion
	}
	if (b.RunID == 0 && !view.Done) || run.Attempt != 1 || (view.Done && (b.State != Starting || run.Conclusion == "success")) {
		return view, nil
	}
	return f.observeJob(ctx, b, view)
}

func (f WorkflowFleet) observeJob(ctx context.Context, b Box, view Observation) (Observation, error) {
	if !view.Done && b.Instance != "" {
		err := f.observeInstance(ctx, b.Instance, &view)
		if err != nil || (view.Done && b.State != Starting) {
			return view, err
		}
	}
	job, err := f.GitHub.TestboxJob(ctx, b.Repo, view.RunID)
	if view.Done && err != nil {
		return view, nil
	}
	if err != nil || job.ID == 0 {
		return view, err
	}
	if job.Status == workflowCompleted || view.Done {
		view.Done = true
		if job.Conclusion != "" {
			view.Reason = "TestBox job " + job.Conclusion
		}
		for _, step := range job.Steps {
			if step.Conclusion == "failure" || step.Conclusion == "timed_out" {
				view.Reason = fmt.Sprintf("TestBox step %q: %s", step.Name, step.Conclusion)
				break
			}
		}
		return view, nil
	}
	row, err := f.Jobs.GetJobByJobID(ctx, job.ID)
	if err != nil {
		return view, err
	}
	if job.Status == workflowQueued && row == nil && len(job.Labels) == 1 && job.Labels[0] == fleet.TestboxLabel(b.RunID, b.ID) {
		return view, f.Enqueue(ctx, b.Repo, b.RunID, job)
	}
	if job.Runner == "" {
		return view, nil
	}
	if !matchesJob(b, job, row) {
		return view, nil
	}
	view.Instance = row.InstanceID
	for _, step := range job.Steps {
		if step.Name == "Serve TestBox" && step.Status == workflowInProgress {
			view.Ready = true
		}
	}
	return view, nil
}

func (f WorkflowFleet) observeInstance(ctx context.Context, id string, view *Observation) error {
	out, err := f.EC2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{id}})
	if awsCode(err, "InvalidInstanceID.NotFound") {
		view.InstanceChecked = true
		view.InstanceMissing = true
		return nil
	}
	if err != nil {
		return err
	}
	for _, reservation := range out.Reservations {
		for _, instance := range reservation.Instances {
			if aws.ToString(instance.InstanceId) != id || instance.State == nil {
				continue
			}
			view.InstanceChecked = true
			switch instance.State.Name {
			case types.InstanceStateNameStopping, types.InstanceStateNameStopped, types.InstanceStateNameShuttingDown, types.InstanceStateNameTerminated:
				view.Done = true
				view.Reason = "bound instance " + string(instance.State.Name)
			}
			return nil
		}
	}
	return nil
}

// Close confirms both workflow completion and EC2 termination before reporting success.
func (f WorkflowFleet) Close(ctx context.Context, b Box) (bool, error) {
	instancesDone, instancesErr := f.closeInstances(ctx, b)
	workflowDone, workflowErr := f.closeWorkflows(ctx, b)
	return instancesDone && workflowDone, errors.Join(instancesErr, workflowErr)
}

func (f WorkflowFleet) closeWorkflows(ctx context.Context, b Box) (bool, error) {
	run, err := f.workflow(ctx, b)
	if err != nil {
		return false, err
	}
	if run.ID == 0 {
		return time.Since(time.Unix(b.Created, 0)) >= Lifetime, nil
	}
	if run.Title != "TestBox "+b.ID {
		return false, errors.New("unexpected TestBox workflow title")
	}
	b.RunID = run.ID
	othersDone, err := f.cancelDuplicates(ctx, b)
	if run.Status != workflowCompleted {
		return false, errors.Join(err, f.GitHub.CancelTestbox(ctx, b.Repo, run.ID))
	}
	return othersDone && (!b.DispatchRetried || time.Since(time.Unix(b.DispatchAt, 0)) >= 2*time.Minute), err
}

func (f WorkflowFleet) closeInstances(ctx context.Context, b Box) (bool, error) {
	filters := []types.Filter{{Name: aws.String("tag:" + fleet.TestboxTag), Values: []string{b.ID}}, {Name: aws.String("tag:Role"), Values: []string{b.Repo}}}
	if b.RunID != 0 {
		filters = append(filters, types.Filter{Name: aws.String("tag:runs-fleet:run-id"), Values: []string{fmt.Sprint(b.RunID)}})
	}
	pages := ec2.NewDescribeInstancesPaginator(f.EC2, &ec2.DescribeInstancesInput{Filters: filters})
	var terminate []string
	pending := false
	seenBound := b.Instance == ""
	observe := func(instances []types.Instance) error {
		for _, instance := range instances {
			id := aws.ToString(instance.InstanceId)
			if id == "" || instance.State == nil {
				return errors.New("missing EC2 identity or state")
			}
			if id == b.Instance {
				seenBound = true
			}
			switch instance.State.Name {
			case types.InstanceStateNameTerminated:
			case types.InstanceStateNameShuttingDown:
				pending = true
			default:
				pending = true
				terminate = append(terminate, id)
			}
		}
		return nil
	}
	for pages.HasMorePages() {
		page, e := pages.NextPage(ctx)
		if e != nil {
			return false, e
		}
		for _, r := range page.Reservations {
			if err := observe(r.Instances); err != nil {
				return false, err
			}
		}
	}
	if !seenBound {
		out, err := f.EC2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{b.Instance}})
		if awsCode(err, "InvalidInstanceID.NotFound") {
			seenBound = true
		} else if err != nil {
			return false, err
		} else {
			for _, r := range out.Reservations {
				if err = observe(r.Instances); err != nil {
					return false, err
				}
			}
		}
	}
	var err error
	if len(terminate) > 0 {
		_, err = f.EC2.TerminateInstances(ctx, &ec2.TerminateInstancesInput{InstanceIds: terminate})
	}
	if b.Instance == "" && b.ProvisionAt != 0 && time.Since(time.Unix(b.ProvisionAt, 0)) < 3*time.Minute {
		return false, err
	}
	return seenBound && !pending, err
}

// ReapExpired enforces the maximum VM age even if the reservation or workflow is unavailable.
func (f WorkflowFleet) ReapExpired(ctx context.Context, table string, now time.Time) error {
	pages := ec2.NewDescribeInstancesPaginator(f.EC2, &ec2.DescribeInstancesInput{Filters: []types.Filter{
		{Name: aws.String("tag:runs-fleet:testbox-table"), Values: []string{table}},
		{Name: aws.String("tag:runs-fleet:managed"), Values: []string{"true"}},
		{Name: aws.String("instance-state-name"), Values: []string{"pending", "running", "stopped", "stopping"}},
	}})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return err
		}
		var expired []string
		for _, r := range page.Reservations {
			for _, i := range r.Instances {
				if i.LaunchTime != nil && now.Sub(*i.LaunchTime) > Lifetime+time.Minute {
					expired = append(expired, aws.ToString(i.InstanceId))
				}
			}
		}
		if len(expired) > 0 {
			if _, err = f.EC2.TerminateInstances(ctx, &ec2.TerminateInstancesInput{InstanceIds: expired}); err != nil {
				return err
			}
		}
	}
	return nil
}
