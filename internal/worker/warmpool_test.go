package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Shavakan/runs-fleet/pkg/config"
	"github.com/Shavakan/runs-fleet/pkg/db"
	"github.com/Shavakan/runs-fleet/pkg/fleet"
	"github.com/Shavakan/runs-fleet/pkg/pools"
	"github.com/Shavakan/runs-fleet/pkg/queue"
	"github.com/Shavakan/runs-fleet/pkg/runner"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// Test constants
const (
	testInstanceStopped = "i-stopped1"
	testInstanceRunning = "i-running1"
)

func TestTryAssignToWarmPool_NoPool(t *testing.T) {
	assigner := &WarmPoolAssigner{}

	job := &queue.JobMessage{
		JobID: 123,
		RunID: 456,
		Pool:  "", // No pool specified
	}

	result, err := assigner.TryAssignToWarmPool(context.Background(), job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Assigned {
		t.Error("expected not assigned when no pool specified")
	}
}

func TestTryAssignToWarmPool_NilManagers(t *testing.T) {
	assigner := &WarmPoolAssigner{
		Pool:   nil,
		Runner: nil,
	}

	job := &queue.JobMessage{
		JobID: 123,
		RunID: 456,
		Pool:  "test-pool",
	}

	result, err := assigner.TryAssignToWarmPool(context.Background(), job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Assigned {
		t.Error("expected not assigned when managers are nil")
	}
}

func TestTryAssignToWarmPool_DeadContext_Retryable(t *testing.T) {
	claimCalled := false
	mockPool := &mockPoolManager{
		claimAndStartFunc: func(_ context.Context, _ string, _ int64, _ string, _ *fleet.FlexibleSpec) (*pools.AvailableInstance, error) {
			claimCalled = true
			return nil, pools.ErrNoAvailableInstance
		},
	}
	assigner := &WarmPoolAssigner{
		Pool:   mockPool,
		Runner: &mockRunnerPreparer{},
	}

	job := &queue.JobMessage{JobID: 123, RunID: 456, Pool: "test-pool"}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // budget already spent

	result, err := assigner.TryAssignToWarmPool(ctx, job)
	if err == nil {
		t.Fatal("expected retryable error when context is already done")
	}
	if result != nil {
		t.Errorf("expected nil result on dead context, got %v", result)
	}
	if claimCalled {
		t.Error("ClaimAndStartPoolInstance should not be called when context is already done")
	}
}

// mockEC2API implements pools.EC2API for testing
type mockEC2API struct {
	describeInstancesFunc  func(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
	startInstancesFunc     func(ctx context.Context, params *ec2.StartInstancesInput, optFns ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error)
	stopInstancesFunc      func(ctx context.Context, params *ec2.StopInstancesInput, optFns ...func(*ec2.Options)) (*ec2.StopInstancesOutput, error)
	terminateInstancesFunc func(ctx context.Context, params *ec2.TerminateInstancesInput, optFns ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error)
	createTagsFunc         func(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error)
}

func (m *mockEC2API) DescribeInstanceTypes(context.Context, *ec2.DescribeInstanceTypesInput, ...func(*ec2.Options)) (*ec2.DescribeInstanceTypesOutput, error) {
	return &ec2.DescribeInstanceTypesOutput{}, nil
}

func (m *mockEC2API) DescribeInstances(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	if m.describeInstancesFunc != nil {
		return m.describeInstancesFunc(ctx, params, optFns...)
	}
	return &ec2.DescribeInstancesOutput{}, nil
}

func (m *mockEC2API) StartInstances(ctx context.Context, params *ec2.StartInstancesInput, optFns ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error) {
	if m.startInstancesFunc != nil {
		return m.startInstancesFunc(ctx, params, optFns...)
	}
	return &ec2.StartInstancesOutput{}, nil
}

func (m *mockEC2API) StopInstances(ctx context.Context, params *ec2.StopInstancesInput, optFns ...func(*ec2.Options)) (*ec2.StopInstancesOutput, error) {
	if m.stopInstancesFunc != nil {
		return m.stopInstancesFunc(ctx, params, optFns...)
	}
	return &ec2.StopInstancesOutput{}, nil
}

func (m *mockEC2API) TerminateInstances(ctx context.Context, params *ec2.TerminateInstancesInput, optFns ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error) {
	if m.terminateInstancesFunc != nil {
		return m.terminateInstancesFunc(ctx, params, optFns...)
	}
	return &ec2.TerminateInstancesOutput{}, nil
}

func (m *mockEC2API) CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error) {
	if m.createTagsFunc != nil {
		return m.createTagsFunc(ctx, params, optFns...)
	}
	return &ec2.CreateTagsOutput{}, nil
}

// mockDBClient implements pools.DBClient interface for testing
type mockDBClient struct {
	claimInstanceForJobFunc  func(ctx context.Context, instanceID string, jobID int64, ttl time.Duration) error
	releaseInstanceClaimFunc func(ctx context.Context, instanceID string, jobID int64) error
}

func (m *mockDBClient) GetPoolConfig(_ context.Context, _ string) (*db.PoolConfig, error) {
	return nil, nil
}

func (m *mockDBClient) UpdatePoolState(_ context.Context, _ string, _, _, _, _ int) error {
	return nil
}

func (m *mockDBClient) ListPools(_ context.Context) ([]string, error) {
	return nil, nil
}

func (m *mockDBClient) GetPoolP90Concurrency(_ context.Context, _ string, _ int) (int, error) {
	return 0, nil
}

func (m *mockDBClient) GetPoolBusyInstanceIDs(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

func (m *mockDBClient) AcquirePoolReconcileLock(_ context.Context, _, _ string, _ time.Duration) error {
	return nil
}

func (m *mockDBClient) ReleasePoolReconcileLock(_ context.Context, _, _ string) error {
	return nil
}

func (m *mockDBClient) UpdatePoolReconcileResult(_ context.Context, _, _ string, _ time.Time) error {
	return nil
}

func (m *mockDBClient) ClaimInstanceForJob(ctx context.Context, instanceID string, jobID int64, ttl time.Duration) error {
	if m.claimInstanceForJobFunc != nil {
		return m.claimInstanceForJobFunc(ctx, instanceID, jobID, ttl)
	}
	return nil
}

func (m *mockDBClient) ReleaseInstanceClaim(ctx context.Context, instanceID string, jobID int64) error {
	if m.releaseInstanceClaimFunc != nil {
		return m.releaseInstanceClaimFunc(ctx, instanceID, jobID)
	}
	return nil
}

// createTestAssigner creates a WarmPoolAssigner with mock EC2 for testing
func createTestAssigner(instances []ec2types.Instance) *WarmPoolAssigner {
	mockEC2 := &mockEC2API{
		describeInstancesFunc: func(_ context.Context, _ *ec2.DescribeInstancesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
			return &ec2.DescribeInstancesOutput{
				Reservations: []ec2types.Reservation{{Instances: instances}},
			}, nil
		},
	}

	mockDB := &mockDBClient{}
	poolManager := pools.NewManager(mockDB, nil, &config.Config{})
	poolManager.SetEC2Client(mockEC2)

	return &WarmPoolAssigner{
		Pool:   poolManager,
		Runner: nil,
		DB:     nil,
	}
}

func TestWarmPoolAssigner_NoAvailableInstance(t *testing.T) {
	instances := []ec2types.Instance{
		{
			InstanceId:   aws.String(testInstanceRunning),
			InstanceType: ec2types.InstanceTypeC7gXlarge,
			State:        &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning},
		},
	}
	assigner := createTestAssigner(instances)

	job := &queue.JobMessage{
		JobID: 123,
		RunID: 456,
		Repo:  "owner/repo",
		Pool:  "test-pool",
	}

	result, err := assigner.TryAssignToWarmPool(context.Background(), job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Assigned {
		t.Error("expected job to NOT be assigned when no stopped instances")
	}
}

func TestWarmPoolAssigner_NoRunnerManager(t *testing.T) {
	instances := []ec2types.Instance{
		{
			InstanceId:   aws.String(testInstanceStopped),
			InstanceType: ec2types.InstanceTypeC7gXlarge,
			State:        &ec2types.InstanceState{Name: ec2types.InstanceStateNameStopped},
		},
	}
	assigner := createTestAssigner(instances)

	job := &queue.JobMessage{
		JobID: 123,
		RunID: 456,
		Repo:  "owner/repo",
		Pool:  "test-pool",
	}

	result, err := assigner.TryAssignToWarmPool(context.Background(), job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// With nil Runner, should not assign (early return)
	if result.Assigned {
		t.Error("expected not assigned when Runner is nil")
	}
}

func TestWarmPoolAssigner_EmptyPool(t *testing.T) {
	assigner := createTestAssigner(nil)

	job := &queue.JobMessage{
		JobID: 123,
		RunID: 456,
		Repo:  "owner/repo",
		Pool:  "empty-pool",
	}

	result, err := assigner.TryAssignToWarmPool(context.Background(), job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Assigned {
		t.Error("expected job to NOT be assigned from empty pool")
	}
}

// mockPoolManager implements PoolManager for testing
type mockPoolManager struct {
	claimAndStartFunc func(ctx context.Context, poolName string, jobID int64, repo string, spec *fleet.FlexibleSpec) (*pools.AvailableInstance, error)
	stopFunc          func(ctx context.Context, instanceID string) error
	stopCalled        bool
	stoppedInstanceID string
}

func (m *mockPoolManager) ClaimAndStartPoolInstance(ctx context.Context, poolName string, jobID int64, repo string, spec *fleet.FlexibleSpec) (*pools.AvailableInstance, error) {
	if m.claimAndStartFunc != nil {
		return m.claimAndStartFunc(ctx, poolName, jobID, repo, spec)
	}
	return nil, pools.ErrNoAvailableInstance
}

func (m *mockPoolManager) StopPoolInstance(ctx context.Context, instanceID string) error {
	m.stopCalled = true
	m.stoppedInstanceID = instanceID
	if m.stopFunc != nil {
		return m.stopFunc(ctx, instanceID)
	}
	return nil
}

// mockRunnerPreparer implements RunnerPreparer for testing
type mockRunnerPreparer struct {
	prepareFunc       func(ctx context.Context, req runner.PrepareRunnerRequest) error
	prepareCalled     bool
	lastRequest       runner.PrepareRunnerRequest
	cleanupFunc       func(ctx context.Context, instanceID string) error
	cleanupCalled     bool
	cleanupInstanceID string
}

func (m *mockRunnerPreparer) PrepareRunner(ctx context.Context, req runner.PrepareRunnerRequest) error {
	m.prepareCalled = true
	m.lastRequest = req
	if m.prepareFunc != nil {
		return m.prepareFunc(ctx, req)
	}
	return nil
}

func (m *mockRunnerPreparer) CleanupRunner(ctx context.Context, instanceID string) error {
	m.cleanupCalled = true
	m.cleanupInstanceID = instanceID
	if m.cleanupFunc != nil {
		return m.cleanupFunc(ctx, instanceID)
	}
	return nil
}

// mockJobDBClient implements JobDBClient for testing
type mockJobDBClient struct {
	hasJobsTable       bool
	saveJobFunc        func(ctx context.Context, job *db.JobRecord) error
	releaseClaimFunc   func(ctx context.Context, instanceID string, jobID int64) error
	saveJobCalled      bool
	releaseClaimCalled bool
	lastSavedJob       *db.JobRecord
	releasedInstanceID string
}

func (m *mockJobDBClient) HasJobsTable() bool {
	return m.hasJobsTable
}

func (m *mockJobDBClient) SaveJob(ctx context.Context, job *db.JobRecord) error {
	m.saveJobCalled = true
	m.lastSavedJob = job
	if m.saveJobFunc != nil {
		return m.saveJobFunc(ctx, job)
	}
	return nil
}

func (m *mockJobDBClient) ReleaseInstanceClaim(ctx context.Context, instanceID string, jobID int64) error {
	m.releaseClaimCalled = true
	m.releasedInstanceID = instanceID
	if m.releaseClaimFunc != nil {
		return m.releaseClaimFunc(ctx, instanceID, jobID)
	}
	return nil
}

// TestTryAssignToWarmPool_Success_FullFlow tests the complete success path:
// claim instance -> start -> prepare runner -> save job record
func TestTryAssignToWarmPool_Success_FullFlow(t *testing.T) {
	mockPool := &mockPoolManager{
		claimAndStartFunc: func(_ context.Context, _ string, _ int64, _ string, _ *fleet.FlexibleSpec) (*pools.AvailableInstance, error) {
			return &pools.AvailableInstance{
				InstanceID:   "i-success123",
				InstanceType: "c7g.xlarge",
			}, nil
		},
	}

	mockRunner := &mockRunnerPreparer{}

	mockDB := &mockJobDBClient{
		hasJobsTable: true,
	}

	assigner := &WarmPoolAssigner{
		Pool:   mockPool,
		Runner: mockRunner,
		DB:     mockDB,
	}

	job := &queue.JobMessage{
		JobID: 12345,
		RunID: 67890,
		Repo:  "owner/repo",
		Pool:  "test-pool",
		Spot:  true,
	}

	result, err := assigner.TryAssignToWarmPool(context.Background(), job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify assignment succeeded
	if !result.Assigned {
		t.Error("expected job to be assigned")
	}
	if result.InstanceID != "i-success123" {
		t.Errorf("InstanceID = %s, want i-success123", result.InstanceID)
	}

	// Verify runner was prepared
	if !mockRunner.prepareCalled {
		t.Error("PrepareRunner should be called")
	}
	if mockRunner.lastRequest.InstanceID != "i-success123" {
		t.Errorf("PrepareRunner InstanceID = %s, want i-success123", mockRunner.lastRequest.InstanceID)
	}

	// Verify job was saved
	if !mockDB.saveJobCalled {
		t.Error("SaveJob should be called")
	}
	if mockDB.lastSavedJob.JobID != 12345 {
		t.Errorf("Saved JobID = %d, want 12345", mockDB.lastSavedJob.JobID)
	}
	if !mockDB.lastSavedJob.WarmPoolHit {
		t.Error("WarmPoolHit should be true")
	}

	// Verify instance was NOT stopped (success path)
	if mockPool.stopCalled {
		t.Error("StopPoolInstance should NOT be called on success")
	}
	// A stopped-instance claim (State unset) is a warm-pool hit but NOT a hot-pool hit.
	if mockDB.lastSavedJob.HotPoolHit {
		t.Error("HotPoolHit should be false for a stopped-instance claim")
	}
}

// A claim served by an already-RUNNING spare records HotPoolHit=true so the job
// is attributed to the no-boot cohort; a stopped-instance claim does not.
func TestTryAssignToWarmPool_RunningSpareSetsHotPoolHit(t *testing.T) {
	mockPool := &mockPoolManager{
		claimAndStartFunc: func(_ context.Context, _ string, _ int64, _ string, _ *fleet.FlexibleSpec) (*pools.AvailableInstance, error) {
			return &pools.AvailableInstance{
				InstanceID:   "i-hotspare",
				InstanceType: "c7g.xlarge",
				State:        "running",
			}, nil
		},
	}
	mockDB := &mockJobDBClient{hasJobsTable: true}
	assigner := &WarmPoolAssigner{Pool: mockPool, Runner: &mockRunnerPreparer{}, DB: mockDB}

	result, err := assigner.TryAssignToWarmPool(context.Background(), &queue.JobMessage{
		JobID: 1, RunID: 2, Repo: "owner/repo", Pool: "hot",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.Assigned {
		t.Fatal("expected job to be assigned")
	}
	if !mockDB.lastSavedJob.WarmPoolHit {
		t.Error("WarmPoolHit should be true")
	}
	if !mockDB.lastSavedJob.HotPoolHit {
		t.Error("HotPoolHit should be true for a running-spare claim")
	}
}

// TestTryAssignToWarmPool_SSMPrepFailure_StopsInstance tests that when
// SSM preparation fails, the instance is stopped and claim is released.
func TestTryAssignToWarmPool_SSMPrepFailure_StopsInstance(t *testing.T) {
	mockPool := &mockPoolManager{
		claimAndStartFunc: func(_ context.Context, _ string, _ int64, _ string, _ *fleet.FlexibleSpec) (*pools.AvailableInstance, error) {
			return &pools.AvailableInstance{
				InstanceID:   "i-ssmfail",
				InstanceType: "c7g.xlarge",
			}, nil
		},
	}

	mockRunner := &mockRunnerPreparer{
		prepareFunc: func(_ context.Context, _ runner.PrepareRunnerRequest) error {
			return errors.New("SSM parameter store error")
		},
	}

	mockDB := &mockJobDBClient{
		hasJobsTable: true,
	}

	assigner := &WarmPoolAssigner{
		Pool:   mockPool,
		Runner: mockRunner,
		DB:     mockDB,
	}

	job := &queue.JobMessage{
		JobID: 12345,
		RunID: 67890,
		Repo:  "owner/repo",
		Pool:  "test-pool",
	}

	result, err := assigner.TryAssignToWarmPool(context.Background(), job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify assignment failed gracefully (not an error, just not assigned)
	if result.Assigned {
		t.Error("expected job to NOT be assigned after SSM prep failure")
	}

	// Verify instance was stopped
	if !mockPool.stopCalled {
		t.Error("StopPoolInstance should be called after SSM prep failure")
	}
	if mockPool.stoppedInstanceID != "i-ssmfail" {
		t.Errorf("Stopped instance = %s, want i-ssmfail", mockPool.stoppedInstanceID)
	}

	// Verify claim was released
	if !mockDB.releaseClaimCalled {
		t.Error("ReleaseInstanceClaim should be called after SSM prep failure")
	}

	// Verify job was NOT saved (failure before save)
	if mockDB.saveJobCalled {
		t.Error("SaveJob should NOT be called after SSM prep failure")
	}
}

// TestTryAssignToWarmPool_DBSaveFailure_StopsInstance tests that when
// job record save fails, the claim is released and instance is stopped.
func TestTryAssignToWarmPool_DBSaveFailure_StopsInstance(t *testing.T) {
	mockPool := &mockPoolManager{
		claimAndStartFunc: func(_ context.Context, _ string, _ int64, _ string, _ *fleet.FlexibleSpec) (*pools.AvailableInstance, error) {
			return &pools.AvailableInstance{
				InstanceID:   "i-dbfail",
				InstanceType: "c7g.xlarge",
			}, nil
		},
	}

	mockRunner := &mockRunnerPreparer{} // PrepareRunner succeeds

	mockDB := &mockJobDBClient{
		hasJobsTable: true,
		saveJobFunc: func(_ context.Context, _ *db.JobRecord) error {
			return errors.New("DynamoDB write error")
		},
	}

	assigner := &WarmPoolAssigner{
		Pool:   mockPool,
		Runner: mockRunner,
		DB:     mockDB,
	}

	job := &queue.JobMessage{
		JobID: 12345,
		RunID: 67890,
		Repo:  "owner/repo",
		Pool:  "test-pool",
	}

	result, err := assigner.TryAssignToWarmPool(context.Background(), job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify assignment failed gracefully
	if result.Assigned {
		t.Error("expected job to NOT be assigned after DB save failure")
	}

	// Verify PrepareRunner was called (it succeeded)
	if !mockRunner.prepareCalled {
		t.Error("PrepareRunner should be called before DB save")
	}

	// Verify claim was released BEFORE stopping instance
	if !mockDB.releaseClaimCalled {
		t.Error("ReleaseInstanceClaim should be called after DB save failure")
	}

	// Verify instance was stopped
	if !mockPool.stopCalled {
		t.Error("StopPoolInstance should be called after DB save failure")
	}
	if mockPool.stoppedInstanceID != "i-dbfail" {
		t.Errorf("Stopped instance = %s, want i-dbfail", mockPool.stoppedInstanceID)
	}
}

// TestTryAssignToWarmPool_PrepareFail_CleansUpRunnerConfig tests that a failed
// runner config preparation deletes any partially written config so a restarted
// spare cannot boot with a stale assignment.
func TestTryAssignToWarmPool_PrepareFail_CleansUpRunnerConfig(t *testing.T) {
	mockPool := &mockPoolManager{
		claimAndStartFunc: func(_ context.Context, _ string, _ int64, _ string, _ *fleet.FlexibleSpec) (*pools.AvailableInstance, error) {
			return &pools.AvailableInstance{
				InstanceID:   "i-prepfail",
				InstanceType: "c7g.xlarge",
			}, nil
		},
	}

	mockRunner := &mockRunnerPreparer{
		prepareFunc: func(_ context.Context, _ runner.PrepareRunnerRequest) error {
			return errors.New("SSM parameter store error")
		},
	}

	mockDB := &mockJobDBClient{hasJobsTable: true}

	assigner := &WarmPoolAssigner{
		Pool:   mockPool,
		Runner: mockRunner,
		DB:     mockDB,
	}

	job := &queue.JobMessage{
		JobID: 12345,
		RunID: 67890,
		Repo:  "owner/repo",
		Pool:  "test-pool",
	}

	result, err := assigner.TryAssignToWarmPool(context.Background(), job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Assigned {
		t.Error("expected job to NOT be assigned after prep failure")
	}

	if !mockRunner.cleanupCalled {
		t.Error("CleanupRunner should be called after prep failure")
	}
	if mockRunner.cleanupInstanceID != "i-prepfail" {
		t.Errorf("CleanupRunner instance = %s, want i-prepfail", mockRunner.cleanupInstanceID)
	}
}

// TestTryAssignToWarmPool_DBSaveFailure_CleansUpRunnerConfig tests that a failed
// job record save deletes the already-written runner config before the instance
// is returned to the pool.
func TestTryAssignToWarmPool_DBSaveFailure_CleansUpRunnerConfig(t *testing.T) {
	mockPool := &mockPoolManager{
		claimAndStartFunc: func(_ context.Context, _ string, _ int64, _ string, _ *fleet.FlexibleSpec) (*pools.AvailableInstance, error) {
			return &pools.AvailableInstance{
				InstanceID:   "i-dbfail",
				InstanceType: "c7g.xlarge",
			}, nil
		},
	}

	mockRunner := &mockRunnerPreparer{}

	mockDB := &mockJobDBClient{
		hasJobsTable: true,
		saveJobFunc: func(_ context.Context, _ *db.JobRecord) error {
			return errors.New("DynamoDB write error")
		},
	}

	assigner := &WarmPoolAssigner{
		Pool:   mockPool,
		Runner: mockRunner,
		DB:     mockDB,
	}

	job := &queue.JobMessage{
		JobID: 12345,
		RunID: 67890,
		Repo:  "owner/repo",
		Pool:  "test-pool",
	}

	result, err := assigner.TryAssignToWarmPool(context.Background(), job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Assigned {
		t.Error("expected job to NOT be assigned after DB save failure")
	}

	if !mockRunner.cleanupCalled {
		t.Error("CleanupRunner should be called after DB save failure")
	}
	if mockRunner.cleanupInstanceID != "i-dbfail" {
		t.Errorf("CleanupRunner instance = %s, want i-dbfail", mockRunner.cleanupInstanceID)
	}
}

// TestTryAssignToWarmPool_CleanupErrorDoesNotBlockStop tests that a failed
// config deletion still stops the instance and releases the claim.
func TestTryAssignToWarmPool_CleanupErrorDoesNotBlockStop(t *testing.T) {
	mockPool := &mockPoolManager{
		claimAndStartFunc: func(_ context.Context, _ string, _ int64, _ string, _ *fleet.FlexibleSpec) (*pools.AvailableInstance, error) {
			return &pools.AvailableInstance{
				InstanceID:   "i-cleanupfail",
				InstanceType: "c7g.xlarge",
			}, nil
		},
	}

	mockRunner := &mockRunnerPreparer{
		prepareFunc: func(_ context.Context, _ runner.PrepareRunnerRequest) error {
			return errors.New("SSM parameter store error")
		},
		cleanupFunc: func(_ context.Context, _ string) error {
			return errors.New("SSM delete error")
		},
	}

	mockDB := &mockJobDBClient{hasJobsTable: true}

	assigner := &WarmPoolAssigner{
		Pool:   mockPool,
		Runner: mockRunner,
		DB:     mockDB,
	}

	job := &queue.JobMessage{
		JobID: 12345,
		RunID: 67890,
		Repo:  "owner/repo",
		Pool:  "test-pool",
	}

	result, err := assigner.TryAssignToWarmPool(context.Background(), job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Assigned {
		t.Error("expected job to NOT be assigned")
	}

	if !mockPool.stopCalled {
		t.Error("StopPoolInstance should be called despite cleanup failure")
	}
	if !mockDB.releaseClaimCalled {
		t.Error("ReleaseInstanceClaim should be called despite cleanup failure")
	}
}

// TestTryAssignToWarmPool_FailureStopsBeforeReleasingClaim tests that the
// instance is stopped before the claim is released: a claim released while the
// instance still runs lets a concurrent orchestrator assign it a new job that
// the pending stop would then kill.
func TestTryAssignToWarmPool_FailureStopsBeforeReleasingClaim(t *testing.T) {
	var order []string
	mockPool := &mockPoolManager{
		claimAndStartFunc: func(_ context.Context, _ string, _ int64, _ string, _ *fleet.FlexibleSpec) (*pools.AvailableInstance, error) {
			return &pools.AvailableInstance{
				InstanceID:   "i-order",
				InstanceType: "c7g.xlarge",
			}, nil
		},
		stopFunc: func(_ context.Context, _ string) error {
			order = append(order, "stop")
			return nil
		},
	}

	mockRunner := &mockRunnerPreparer{
		prepareFunc: func(_ context.Context, _ runner.PrepareRunnerRequest) error {
			return errors.New("SSM parameter store error")
		},
	}

	mockDB := &mockJobDBClient{
		hasJobsTable: true,
		releaseClaimFunc: func(_ context.Context, _ string, _ int64) error {
			order = append(order, "release")
			return nil
		},
	}

	assigner := &WarmPoolAssigner{
		Pool:   mockPool,
		Runner: mockRunner,
		DB:     mockDB,
	}

	job := &queue.JobMessage{
		JobID: 12345,
		RunID: 67890,
		Repo:  "owner/repo",
		Pool:  "test-pool",
	}

	result, err := assigner.TryAssignToWarmPool(context.Background(), job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Assigned {
		t.Error("expected job to NOT be assigned after prep failure")
	}

	if len(order) != 2 || order[0] != "stop" || order[1] != "release" {
		t.Errorf("expected stop before release, got order %v", order)
	}
}

// TestTryAssignToWarmPool_StopFailureKeepsClaim tests that a claim is never
// released for an instance that could not be stopped; the claim TTL expiry
// covers recovery instead.
func TestTryAssignToWarmPool_StopFailureKeepsClaim(t *testing.T) {
	mockPool := &mockPoolManager{
		claimAndStartFunc: func(_ context.Context, _ string, _ int64, _ string, _ *fleet.FlexibleSpec) (*pools.AvailableInstance, error) {
			return &pools.AvailableInstance{
				InstanceID:   "i-stuckstop",
				InstanceType: "c7g.xlarge",
			}, nil
		},
		stopFunc: func(_ context.Context, _ string) error {
			return errors.New("EC2 stop error")
		},
	}

	mockRunner := &mockRunnerPreparer{
		prepareFunc: func(_ context.Context, _ runner.PrepareRunnerRequest) error {
			return errors.New("SSM parameter store error")
		},
	}

	mockDB := &mockJobDBClient{hasJobsTable: true}

	assigner := &WarmPoolAssigner{
		Pool:   mockPool,
		Runner: mockRunner,
		DB:     mockDB,
	}

	job := &queue.JobMessage{
		JobID: 12345,
		RunID: 67890,
		Repo:  "owner/repo",
		Pool:  "test-pool",
	}

	result, err := assigner.TryAssignToWarmPool(context.Background(), job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Assigned {
		t.Error("expected job to NOT be assigned after prep failure")
	}

	if mockDB.releaseClaimCalled {
		t.Error("claim must not be released while the instance is still running")
	}
}

// TestTryAssignToWarmPool_Success_NoCleanup tests that a successful assignment
// never deletes the runner config it just wrote.
func TestTryAssignToWarmPool_Success_NoCleanup(t *testing.T) {
	mockPool := &mockPoolManager{
		claimAndStartFunc: func(_ context.Context, _ string, _ int64, _ string, _ *fleet.FlexibleSpec) (*pools.AvailableInstance, error) {
			return &pools.AvailableInstance{
				InstanceID:   "i-clean",
				InstanceType: "c7g.xlarge",
			}, nil
		},
	}

	mockRunner := &mockRunnerPreparer{}
	mockDB := &mockJobDBClient{hasJobsTable: true}

	assigner := &WarmPoolAssigner{
		Pool:   mockPool,
		Runner: mockRunner,
		DB:     mockDB,
	}

	job := &queue.JobMessage{
		JobID: 12345,
		RunID: 67890,
		Repo:  "owner/repo",
		Pool:  "test-pool",
	}

	result, err := assigner.TryAssignToWarmPool(context.Background(), job)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.Assigned {
		t.Fatal("expected job to be assigned")
	}

	if mockRunner.cleanupCalled {
		t.Error("CleanupRunner should NOT be called on success")
	}
}

// TestTryAssignToWarmPool_SpecBuildingFromJobMessage tests that FlexibleSpec
// is correctly built from JobMessage fields and passed to ClaimAndStartPoolInstance.
func TestTryAssignToWarmPool_SpecBuildingFromJobMessage(t *testing.T) {
	tests := []struct {
		name        string
		job         *queue.JobMessage
		wantSpec    *fleet.FlexibleSpec
		wantNilSpec bool
	}{
		{
			name: "full spec from job message",
			job: &queue.JobMessage{
				JobID:    12345,
				RunID:    67890,
				Repo:     "owner/repo",
				Pool:     "test-pool",
				CPUMin:   4,
				CPUMax:   8,
				RAMMin:   16,
				RAMMax:   32,
				Arch:     "arm64",
				Families: []string{"c7g", "m7g"},
				Gen:      7,
			},
			wantSpec: &fleet.FlexibleSpec{
				CPUMin:   4,
				CPUMax:   8,
				RAMMin:   16,
				RAMMax:   32,
				Arch:     "arm64",
				Families: []string{"c7g", "m7g"},
				Gen:      7,
			},
		},
		{
			name: "partial spec - only arch",
			job: &queue.JobMessage{
				JobID: 12345,
				RunID: 67890,
				Repo:  "owner/repo",
				Pool:  "test-pool",
				Arch:  "amd64",
			},
			wantSpec: &fleet.FlexibleSpec{
				Arch: "amd64",
			},
		},
		{
			name: "no spec fields - nil spec",
			job: &queue.JobMessage{
				JobID: 12345,
				RunID: 67890,
				Repo:  "owner/repo",
				Pool:  "test-pool",
			},
			wantNilSpec: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedSpec *fleet.FlexibleSpec

			mockPool := &mockPoolManager{
				claimAndStartFunc: func(_ context.Context, _ string, _ int64, _ string, spec *fleet.FlexibleSpec) (*pools.AvailableInstance, error) {
					capturedSpec = spec
					return &pools.AvailableInstance{
						InstanceID:   "i-test",
						InstanceType: "c7g.xlarge",
					}, nil
				},
			}

			mockRunner := &mockRunnerPreparer{}
			mockDB := &mockJobDBClient{hasJobsTable: true}

			assigner := &WarmPoolAssigner{
				Pool:   mockPool,
				Runner: mockRunner,
				DB:     mockDB,
			}

			result, err := assigner.TryAssignToWarmPool(context.Background(), tt.job)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !result.Assigned {
				t.Fatal("expected job to be assigned")
			}

			if tt.wantNilSpec {
				if capturedSpec != nil {
					t.Errorf("expected nil spec, got %+v", capturedSpec)
				}
				return
			}

			if capturedSpec == nil {
				t.Fatal("expected non-nil spec, got nil")
			}

			if capturedSpec.CPUMin != tt.wantSpec.CPUMin {
				t.Errorf("CPUMin = %d, want %d", capturedSpec.CPUMin, tt.wantSpec.CPUMin)
			}
			if capturedSpec.CPUMax != tt.wantSpec.CPUMax {
				t.Errorf("CPUMax = %d, want %d", capturedSpec.CPUMax, tt.wantSpec.CPUMax)
			}
			if capturedSpec.RAMMin != tt.wantSpec.RAMMin {
				t.Errorf("RAMMin = %f, want %f", capturedSpec.RAMMin, tt.wantSpec.RAMMin)
			}
			if capturedSpec.RAMMax != tt.wantSpec.RAMMax {
				t.Errorf("RAMMax = %f, want %f", capturedSpec.RAMMax, tt.wantSpec.RAMMax)
			}
			if capturedSpec.Arch != tt.wantSpec.Arch {
				t.Errorf("Arch = %s, want %s", capturedSpec.Arch, tt.wantSpec.Arch)
			}
			if capturedSpec.Gen != tt.wantSpec.Gen {
				t.Errorf("Gen = %d, want %d", capturedSpec.Gen, tt.wantSpec.Gen)
			}
			if len(capturedSpec.Families) != len(tt.wantSpec.Families) {
				t.Errorf("Families = %v, want %v", capturedSpec.Families, tt.wantSpec.Families)
			}
		})
	}
}
