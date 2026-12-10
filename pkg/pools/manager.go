// Package pools manages warm pool operations for maintaining pre-provisioned EC2 instances.
package pools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Shavakan/runs-fleet/pkg/config"
	"github.com/Shavakan/runs-fleet/pkg/db"
	"github.com/Shavakan/runs-fleet/pkg/fleet"
	"github.com/Shavakan/runs-fleet/pkg/github"
	"github.com/Shavakan/runs-fleet/pkg/logging"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"
)

var poolLog = logging.WithComponent(logging.LogTypePool, "ec2-manager")

// Instance state constants
const (
	stateRunning = "running"
	stateStopped = "stopped"
)

const tagInstanceAssigned = fleet.TagInstanceAssigned

// defaultBootstrapGracePeriod is how long after launch a warm-pool spare is left
// alone before it may be stopped. Stopping a spare mid-boot begins an OS shutdown
// that collides with agent-bootstrap's `systemctl start` (systemd "destructive
// transaction"); the boot shim mistakes that for a bootstrap failure and
// self-terminates the spare, churning the pool. This exceeds a baked-AMI boot
// (~60-120s) so the spare finishes bootstrapping first. Held per-Manager (settable
// in tests) rather than as a mutable global.
const defaultBootstrapGracePeriod = 3 * time.Minute

// reconcileInterval is how often ReconcileLoop reconciles every pool.
const reconcileInterval = 60 * time.Second

// reconcileLockTTL bounds a per-pool reconcile lock. It exceeds reconcileInterval
// so a lock left behind by a crashed owner is reclaimable within one interval
// rather than deadlocking the pool; the buffer also absorbs clock skew and a
// reconcile that slightly overruns its interval. Kept derived from
// reconcileInterval so the two can't drift out of that ordering.
const reconcileLockTTL = reconcileInterval + 5*time.Second

// defaultReadyDwellPeriod is how long a running instance must be observed
// continuously not-busy before reconciliation may stop it. It exceeds one
// reconcileInterval so a single missed "busy" observation — a brief pool-status
// GSI consistency lag, or the claiming window before SaveJob writes launched —
// cannot get a live instance stopped mid-job: the instance would have to read as
// not-busy across two consecutive reconciles. This guards the case the busy set
// alone cannot (an instance whose job status is momentarily unqueryable). Held
// per-Manager (settable in tests) rather than as a mutable global.
const defaultReadyDwellPeriod = 90 * time.Second

// maxReconcileResultLen caps the persisted last_reconcile_result string so a
// pathologically long wrapped error can't bloat the pool item.
const maxReconcileResultLen = 300

// DBClient defines DynamoDB operations for pool configuration.
//
//nolint:dupl // Mock struct in test file mirrors this interface - intentional pattern
type DBClient interface {
	GetPoolConfig(ctx context.Context, poolName string) (*db.PoolConfig, error)
	UpdatePoolState(ctx context.Context, poolName string, running, stopped, effectiveDesiredRunning, effectiveDesiredStopped int) error
	ListPools(ctx context.Context) ([]string, error)
	GetPoolP90Concurrency(ctx context.Context, poolName string, windowHours int) (int, error)
	GetPoolBusyInstanceIDs(ctx context.Context, poolName string) ([]string, error)
	AcquirePoolReconcileLock(ctx context.Context, poolName, owner string, ttl time.Duration) error
	ReleasePoolReconcileLock(ctx context.Context, poolName, owner string) error
	UpdatePoolReconcileResult(ctx context.Context, poolName, result string, at time.Time) error
	ClaimInstanceForJob(ctx context.Context, instanceID string, jobID int64, ttl time.Duration) error
	ReleaseInstanceClaim(ctx context.Context, instanceID string, jobID int64) error
}

// FleetAPI defines EC2 fleet operations for instance provisioning.
type FleetAPI interface {
	CreateFleet(ctx context.Context, spec *fleet.LaunchSpec) ([]string, error)
	CreateOnDemandInstance(ctx context.Context, spec *fleet.LaunchSpec) (string, error)
	RankInstanceTypesByPrice(ctx context.Context, instanceTypes []string) []string
}

// MetricsAPI publishes pool scaling metrics.
type MetricsAPI interface {
	PublishPoolAction(ctx context.Context, pool, action, reason string) error
	PublishPoolDesired(ctx context.Context, pool, kind string, n int) error
	PublishPoolInstances(ctx context.Context, pool, state string, n int) error
	PublishPoolReconcileSeconds(ctx context.Context, seconds float64) error
	PublishLockWaitSeconds(ctx context.Context, lock string, seconds float64) error
	PublishInstances(ctx context.Context, state, capacity, pool string, n int) error
}

// Lock labels for PublishLockWaitSeconds.
const (
	lockPoolReconcile = "pool_reconcile"
	lockClaim         = "claim"
)

// Pool instances are on-demand only (warm pools favor stop/start reliability
// over spot savings), so the global instances gauge is dimensioned accordingly.
const capacityOnDemand = "on_demand"

// Pool action labels for PublishPoolAction.
const (
	poolActionCreate    = "create"
	poolActionStop      = "stop"
	poolActionTerminate = "terminate"
	poolActionStart     = "start"
)

// poolActionReasonLinger attributes a scale-up to the hot-pool linger floor
// (rather than an ordinary ready deficit) on the pool_actions metric.
const poolActionReasonLinger = "linger"

// EC2API defines EC2 operations for instance management.
//
//nolint:dupl // Mock struct in test file mirrors this interface - intentional pattern
type EC2API interface {
	DescribeInstances(ctx context.Context, params *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
	StartInstances(ctx context.Context, params *ec2.StartInstancesInput, optFns ...func(*ec2.Options)) (*ec2.StartInstancesOutput, error)
	StopInstances(ctx context.Context, params *ec2.StopInstancesInput, optFns ...func(*ec2.Options)) (*ec2.StopInstancesOutput, error)
	TerminateInstances(ctx context.Context, params *ec2.TerminateInstancesInput, optFns ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error)
	CreateTags(ctx context.Context, params *ec2.CreateTagsInput, optFns ...func(*ec2.Options)) (*ec2.CreateTagsOutput, error)
	DescribeInstanceTypes(ctx context.Context, params *ec2.DescribeInstanceTypesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstanceTypesOutput, error)
}

// PoolInstance represents an EC2 instance in a pool.
type PoolInstance struct {
	InstanceID   string
	State        string
	LaunchTime   time.Time
	InstanceType string
	Spot         bool      // one-time spot instance (cold-start overflow); cannot be stopped
	IdleSince    time.Time // When the instance became idle (no job assigned)
	// Assigned reports that a runner config was written for this instance at least
	// once (tagInstanceAssigned). The agent reads its config only at boot, so a
	// RUNNING instance carrying this can never serve a new assignment.
	Assigned bool

	// Spec from the instance catalog lookup (populated for multi-spec pool matching)
	CPU    int
	RAM    float64
	Arch   string
	Family string
	Gen    int
}

// matchesFlexibleSpec checks if this instance matches the given flexible spec requirements.
// Returns true if spec is nil (legacy behavior: any instance matches).
// Returns false if instance type is not in the instance catalog (CPU=0) when spec is provided.
func (p PoolInstance) matchesFlexibleSpec(spec *fleet.FlexibleSpec) bool {
	if spec == nil {
		return true
	}

	// Instance type must be in catalog for spec matching
	// (instances not in catalog have CPU=0 and would fail any CPUMin check)
	if p.CPU == 0 {
		return false
	}

	instSpec := fleet.InstanceSpec{
		Type:   p.InstanceType,
		CPU:    p.CPU,
		RAM:    p.RAM,
		Arch:   p.Arch,
		Family: p.Family,
		Gen:    p.Gen,
	}
	return instSpec.MatchesFlexibleSpec(*spec)
}

// Manager orchestrates warm pool operations and instance assignment.
//
// Locking model (see pkg/pools for the contention rationale):
//   - idleMu guards only the instanceIdle map. Its critical sections are tiny
//     and never span an AWS or DynamoDB call.
//   - poolLocks holds one *poolLock per pool, serializing local candidate
//     selection for ClaimAndStartPoolInstance so two goroutines in this process
//     never pick the same stopped instance. Different pools use different locks
//     and therefore never block one another.
//   - A poolLock also tracks instances this process has selected but not yet
//     resolved against DynamoDB (inFlight), so concurrent local claims skip a
//     candidate another goroutine is already attempting.
//
// The authoritative cross-process guard against double-claims is the DynamoDB
// conditional write in ClaimInstanceForJob; the in-memory locks only prevent
// redundant work and lost updates within a single process and are never held
// across network calls.
type Manager struct {
	dbClient      DBClient
	fleetManager  FleetAPI
	ec2Client     EC2API
	config        *config.Config
	metrics       MetricsAPI
	configChecker RunnerConfigChecker
	instanceID    string // Unique identifier for this instance (for distributed locking)

	// bootstrapGracePeriod gates how long a warm-pool spare is left running before
	// it may be stopped (see defaultBootstrapGracePeriod). A field, not a global, so
	// tests set it per-Manager without racing.
	bootstrapGracePeriod time.Duration

	// readyDwellPeriod gates how long a running instance must be seen continuously
	// not-busy before it may be stopped (see defaultReadyDwellPeriod). 0 disables
	// the dwell so the instance is stoppable as soon as it is otherwise eligible.
	readyDwellPeriod time.Duration

	idleMu       sync.Mutex           // Guards instanceIdle and readySince
	instanceIdle map[string]time.Time // Tracks when instances became idle
	// readySince tracks, per pool and running instance, when the instance's current
	// continuous not-busy streak began; cleared when the instance reads busy or is
	// forgotten (stopped, terminated, claimed). Keyed by pool because reconcile walks
	// every pool in a single pass — a global map would let one pool's prune wipe
	// another pool's streaks, so the dwell could never be satisfied. Drives the
	// readyDwellPeriod guard.
	readySince map[string]map[string]time.Time

	poolLocks sync.Map // poolName -> *poolLock

	subnetIndex uint64
	randIntn    func(int) int

	demandCh chan string // Pool names requesting immediate reconciliation
}

// poolLock serializes per-pool candidate selection and records which stopped
// instances a local goroutine is currently attempting to claim. It is never
// held across an AWS or DynamoDB call.
type poolLock struct {
	mu       sync.Mutex
	inFlight map[string]struct{} // instance IDs being claimed by a local goroutine
}

// poolLockFor returns the per-pool lock, creating it on first use.
func (m *Manager) poolLockFor(poolName string) *poolLock {
	if v, ok := m.poolLocks.Load(poolName); ok {
		return v.(*poolLock)
	}
	pl := &poolLock{inFlight: make(map[string]struct{})}
	actual, _ := m.poolLocks.LoadOrStore(poolName, pl)
	return actual.(*poolLock)
}

// NewManager creates pool manager with DB and fleet clients.
// Generates a unique instance ID for distributed locking.
func NewManager(dbClient DBClient, fleetManager FleetAPI, cfg *config.Config) *Manager {
	return &Manager{
		dbClient:             dbClient,
		fleetManager:         fleetManager,
		config:               cfg,
		instanceID:           uuid.New().String(),
		instanceIdle:         make(map[string]time.Time),
		readySince:           make(map[string]map[string]time.Time),
		randIntn:             rand.IntN,
		demandCh:             make(chan string, 64),
		bootstrapGracePeriod: defaultBootstrapGracePeriod,
		readyDwellPeriod:     defaultReadyDwellPeriod,
	}
}

// NotifyPoolDemand signals the reconciliation loop to reconcile the given pool
// immediately rather than waiting for the next ticker interval. Non-blocking:
// if the channel is full, the notification is dropped (the ticker will catch up).
func (m *Manager) NotifyPoolDemand(poolName string) {
	select {
	case m.demandCh <- poolName:
	default:
	}
}

// SetEC2Client sets the EC2 client for instance management.
func (m *Manager) SetEC2Client(ec2Client EC2API) {
	m.ec2Client = ec2Client
}

// SetMetrics sets the metrics publisher for the manager.
func (m *Manager) SetMetrics(metrics MetricsAPI) {
	m.metrics = metrics
}

// RunnerConfigChecker reports whether a runner config exists for an instance.
// Config presence is the earliest durable assignment signal: it is written
// before the job record lands in the busy GSI and deleted only when that
// instance's termination is processed, so it protects assigned or
// registered-idle instances the busy set cannot see.
type RunnerConfigChecker interface {
	HasRunnerConfig(ctx context.Context, instanceID string) (bool, error)
}

// SetRunnerConfigChecker enables the config-presence scale-down guard.
// Without it the reconciler relies on the busy set and in-memory guards alone.
func (m *Manager) SetRunnerConfigChecker(c RunnerConfigChecker) {
	m.configChecker = c
}

// selectSubnet returns the next private subnet ID in round-robin fashion.
func (m *Manager) selectSubnet() string {
	if len(m.config.SubnetIDs) == 0 {
		return ""
	}
	idx := atomic.AddUint64(&m.subnetIndex, 1) - 1
	return m.config.SubnetIDs[idx%uint64(len(m.config.SubnetIDs))]
}

// ReconcileLoop runs periodically to maintain pool size.
// In addition to the 60-second ticker, it accepts demand notifications via
// NotifyPoolDemand to reconcile specific pools immediately when webhooks arrive.
func (m *Manager) ReconcileLoop(ctx context.Context) {
	ticker := time.NewTicker(reconcileInterval)
	defer ticker.Stop()

	// Initial reconciliation
	m.reconcile(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.reconcile(ctx)
		case poolName := <-m.demandCh:
			m.reconcileDemand(ctx, poolName)
		}
	}
}

// reconcileDemand handles a demand-driven reconciliation for a specific pool.
// It drains the demand channel to deduplicate concurrent notifications and
// reconciles each unique pool exactly once.
func (m *Manager) reconcileDemand(ctx context.Context, first string) {
	pools := map[string]struct{}{first: {}}
	for {
		select {
		case name := <-m.demandCh:
			pools[name] = struct{}{}
		default:
			goto reconcile
		}
	}
reconcile:
	if m.ec2Client == nil {
		return
	}

	for poolName := range pools {
		if ctx.Err() != nil {
			break
		}
		pctx := logging.ContextWith(ctx, slog.String(logging.KeyPoolName, poolName))
		if err := m.reconcilePool(pctx, poolName); err != nil {
			if isShutdownErr(err) {
				poolLog.Debug(pctx, "reconciliation aborted: shutting down",
					slog.String("error", err.Error()))
				break
			}
			poolLog.Error(pctx, "demand-driven reconciliation failed",
				slog.String("error", err.Error()))
		}
	}
}

// isShutdownErr reports whether err stems from context cancellation or deadline
// expiry, which during graceful shutdown is expected rather than a fault.
func isShutdownErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (m *Manager) reconcile(ctx context.Context) {
	if m.ec2Client == nil {
		return
	}

	pools, err := m.dbClient.ListPools(ctx)
	if err != nil {
		poolLog.Error(ctx, "list pools failed", slog.String("error", err.Error()))
		return
	}

	for _, poolName := range pools {
		if ctx.Err() != nil {
			break
		}
		pctx := logging.ContextWith(ctx, slog.String(logging.KeyPoolName, poolName))
		if err := m.reconcilePool(pctx, poolName); err != nil {
			if isShutdownErr(err) {
				poolLog.Debug(pctx, "reconciliation aborted: shutting down",
					slog.String("error", err.Error()))
				break
			}
			poolLog.Error(pctx, "pool reconciliation failed",
				slog.String("error", err.Error()))
		}
	}
}

//nolint:gocyclo // Core reconciliation logic with multiple scale up/down paths
func (m *Manager) reconcilePool(ctx context.Context, poolName string) (err error) {
	// Time the whole reconcile pass (lock wait + AWS work) so slow passes are
	// observable. The pass only runs when this instance wins the lock; contended
	// passes that skip are captured by the lock-wait histogram below.
	reconcileStart := time.Now()

	// Acquire per-pool lock (TTL > reconcile interval). Time the acquire wait —
	// this is the contention signal that would have surfaced #298.
	lockStart := time.Now()
	// Assign to the named return (not a shadow) so the outcome recorder below sees
	// the real error; the recorder is only registered after this block, so these
	// early returns are never recorded (another instance owns the lock, or the
	// pool is gone).
	if err = m.dbClient.AcquirePoolReconcileLock(ctx, poolName, m.instanceID, reconcileLockTTL); err != nil {
		if m.metrics != nil {
			_ = m.metrics.PublishLockWaitSeconds(ctx, lockPoolReconcile, time.Since(lockStart).Seconds())
		}
		// Lock held by another instance or pool deleted - skip silently
		if errors.Is(err, db.ErrPoolReconcileLockHeld) || errors.Is(err, db.ErrPoolNotFound) {
			return nil
		}
		return fmt.Errorf("failed to acquire pool lock: %w", err)
	}
	if m.metrics != nil {
		_ = m.metrics.PublishLockWaitSeconds(ctx, lockPoolReconcile, time.Since(lockStart).Seconds())
	}
	defer func() {
		if m.metrics != nil {
			_ = m.metrics.PublishPoolReconcileSeconds(ctx, time.Since(reconcileStart).Seconds())
		}
	}()
	defer func() {
		if relErr := m.dbClient.ReleasePoolReconcileLock(ctx, poolName, m.instanceID); relErr != nil {
			if isShutdownErr(relErr) {
				poolLog.Debug(ctx, "pool lock release aborted: shutting down",
					slog.String("error", relErr.Error()))
				return
			}
			poolLog.Error(ctx, "pool lock release failed",
				slog.String("error", relErr.Error()))
		}
	}()
	// Record the reconcile outcome. Registered after (so it runs before, LIFO) the
	// lock release, i.e. while this instance still owns the pool. A failed record
	// is logged and ignored -- a missing reconcile timestamp must never fail the
	// reconcile, and ErrPoolNotFound just means the pool was deleted mid-pass.
	defer func() {
		result := "success"
		if err != nil {
			result = "failed: " + err.Error()
			if r := []rune(result); len(r) > maxReconcileResultLen {
				result = string(r[:maxReconcileResultLen])
			}
		}
		if recErr := m.dbClient.UpdatePoolReconcileResult(ctx, poolName, result, time.Now()); recErr != nil {
			if errors.Is(recErr, db.ErrPoolNotFound) || isShutdownErr(recErr) {
				return
			}
			poolLog.Warn(ctx, "pool reconcile result update failed",
				slog.String("error", recErr.Error()))
		}
	}()

	poolConfig, err := m.dbClient.GetPoolConfig(ctx, poolName)
	if err != nil {
		return fmt.Errorf("failed to get pool config: %w", err)
	}
	if poolConfig == nil {
		return fmt.Errorf("pool config not found")
	}

	// Hoisted so the linger floor and the not-busy-streak refresh below share one
	// timestamp for the whole pass.
	now := time.Now()

	desiredRunning, desiredStopped := m.getScheduledDesiredCounts(poolConfig)

	// For ephemeral pools, override with auto-scaled values based on peak concurrency
	// Ephemeral pools scale stopped instances (not running) for on-demand starts
	if ephRunning, ephStopped, ok := m.getEphemeralAutoScaledCount(ctx, poolName, poolConfig); ok {
		desiredRunning = ephRunning
		desiredStopped = ephStopped
	}

	// Hot-pool linger floor: for a pool with a live effective linger window (recent
	// job activity within its resolved linger), keep maxHot running spares until the
	// window elapses, then decay. This composes with schedules/ephemeral via max() —
	// it only ever raises the running target, never lowers it. Zero (and thus a
	// no-op) unless the master toggle is on and the pool has an effective spec, so
	// the gate-off path is unchanged.
	lingerHot := m.lingerDesiredRunning(poolConfig, now)
	lingerActive := lingerHot > desiredRunning
	if lingerActive {
		desiredRunning = lingerHot
	}

	instances, err := m.getPoolInstances(ctx, poolName)
	if err != nil {
		return fmt.Errorf("failed to get pool instances: %w", err)
	}

	busyIDs, err := m.dbClient.GetPoolBusyInstanceIDs(ctx, poolName)
	if err != nil {
		return fmt.Errorf("failed to get busy instance IDs: %w", err)
	}

	running, stopped, _, _ := countInstanceStates(instances, busyIDs)

	// Busy count = running instances that have jobs assigned (instance-job intersection).
	// Only count actual running instances with matching job records - orphaned job records
	// (from terminated instances) must NOT inflate busy count or they block scale-down.
	runningInstances := m.filterByState(instances, stateRunning)
	// A previously-assigned running instance is neither busy (its job may have been
	// requeued away) nor usable capacity: the claim path skips it because its agent
	// already consumed a config. Excluding it from ready is what makes the
	// reconciler provision a real spare in its place — counted as ready, one such
	// instance would satisfy desiredRunning indefinitely and every job in the pool
	// would silently fall back to a stopped-instance start.
	busySet := make(map[string]struct{}, len(busyIDs))
	for _, id := range busyIDs {
		busySet[id] = struct{}{}
	}
	busy := 0
	assignedIdle := 0
	assignedIdleIDs := make([]string, 0, len(runningInstances))
	for _, inst := range runningInstances {
		if _, isBusy := busySet[inst.InstanceID]; isBusy {
			busy++
			continue
		}
		if inst.Assigned {
			assignedIdle++
			assignedIdleIDs = append(assignedIdleIDs, inst.InstanceID)
		}
	}
	if assignedIdle > 0 {
		poolLog.Info(ctx, "excluding previously-assigned instances from ready capacity",
			slog.String("pool_name", poolName),
			slog.Int(logging.KeyCount, assignedIdle),
			slog.Any("instance_ids", assignedIdleIDs))
	}
	ready := running - busy - assignedIdle

	// Refresh not-busy streaks every pass (both scale directions) so the dwell guard
	// has continuous history when a later pass considers scaling down.
	m.updateReadySince(poolName, runningInstances, busyIDs, now)

	// Track changes for logging
	var started, stoppedCount, created, terminated int

	// Ready spares still within the bootstrap grace: not stopped yet, but pending
	// stopped-spares. Credited against the replenish deficit so the grace doesn't
	// trigger creation of duplicate spares while these finish booting.
	var withinGraceSpares int

	// Scale based on ready count, not total running
	// desiredRunning represents desired READY instances (idle, available for jobs)
	if ready < desiredRunning {
		deficit := desiredRunning - ready

		// Attribute this scale-up to the linger floor when the running target
		// exists only because of it, so pool_actions distinguishes hot-pool warmth
		// from ordinary ready-deficit provisioning. Attribution is best-effort at
		// the margin: if a scheduled/ephemeral target happens to equal MaxHot,
		// lingerActive is false and a genuinely linger-window start is labeled
		// "ready_deficit". This mislabels the metric, never the behavior.
		reason := "ready_deficit"
		if lingerActive {
			reason = poolActionReasonLinger
		}

		stoppedInstances := m.filterByState(instances, stateStopped)
		toStart := min(deficit, len(stoppedInstances))
		if toStart > 0 {
			instanceIDs := make([]string, toStart)
			for i := 0; i < toStart; i++ {
				instanceIDs[i] = stoppedInstances[i].InstanceID
			}
			if err := m.startInstances(ctx, poolName, instanceIDs, reason); err != nil {
				poolLog.Error(ctx, "instances start failed", slog.String("error", err.Error()))
			} else {
				started += toStart
				deficit -= toStart
			}
		}

		if deficit > 0 {
			created += m.createPoolFleetInstances(ctx, poolName, reason, deficit, poolConfig)
		}
	} else if ready > desiredRunning {
		// Too many ready (idle) instances - stop or terminate excess
		// Only scale down idle instances, never busy ones
		excess := ready - desiredRunning
		runningInstances := m.filterByState(instances, stateRunning)

		// For warm pools (desiredRunning=0), stop instances immediately
		// For hot pools, only stop instances that exceeded idle timeout
		var candidateInstances []PoolInstance
		if desiredRunning == 0 && desiredStopped > 0 {
			candidateInstances, withinGraceSpares = m.stopEligibleSpares(ctx, poolName, runningInstances, busyIDs, now)
		} else {
			// Hot pool: the same guards apply before the idle timeout — the
			// per-replica IdleSince map alone counts busy instances as idle (it is
			// seeded for any running instance a replica hasn't observed and only
			// cleared on the assigning replica), which stopped registered runners
			// and killed jobs mid-flight. The idle timeout is applied on top as the
			// stricter hot-pool decay criterion.
			eligible, graceSpares := m.stopEligibleSpares(ctx, poolName, runningInstances, busyIDs, now)
			withinGraceSpares = graceSpares
			candidateInstances = m.filterIdleInstances(eligible, poolConfig.IdleTimeoutMinutes)
		}
		candidateInstances = m.withoutLiveConfig(ctx, poolName, candidateInstances, excess)

		// One-time spot instances (cold-start overflow that got pool-tagged) cannot
		// be stopped — StopInstances rejects them — so only on-demand spares are
		// stoppable. Spot excess falls through to the terminate path below.
		var stoppable, spotExcess []PoolInstance
		for _, ci := range candidateInstances {
			if ci.Spot {
				spotExcess = append(spotExcess, ci)
			} else {
				stoppable = append(stoppable, ci)
			}
		}

		stoppedNow := 0
		toStop := min(excess, len(stoppable))
		if toStop > 0 && stopped < desiredStopped {
			canStop := min(toStop, desiredStopped-stopped)
			instanceIDs := make([]string, canStop)
			for i := 0; i < canStop; i++ {
				instanceIDs[i] = stoppable[i].InstanceID
			}
			if err := m.stopInstances(ctx, poolName, instanceIDs, "excess_ready"); err != nil {
				if isIncorrectInstanceStateError(err) {
					// An instance can leave the running state between the DescribeInstances
					// snapshot and this call — it got claimed for a job and is pending/
					// stopping. EC2 rejects the batch with IncorrectInstanceState; that is a
					// benign race, not an operator-actionable failure.
					poolLog.Info(ctx, "skipped stopping instances not in a stoppable state",
						slog.String("pool_name", poolName),
						slog.Any("instance_ids", instanceIDs))
				} else {
					poolLog.Error(ctx, "instances stop failed", slog.String("error", err.Error()))
				}
				// A failed stop (benign race or a transient/retriable error) must not
				// cascade into terminating these instances: they may be transitioning
				// (claimed for a job) or the error may clear next pass. Mark them handled
				// so the terminate path skips them, but do not credit them as banked stops.
				stoppedNow = canStop
			} else {
				stoppedCount += canStop
				stoppedNow = canStop
			}
			excess -= canStop
		}

		if excess > 0 {
			// Terminate the remaining excess: spot candidates (can't be stopped
			// spares) plus any on-demand not already stopped this pass.
			terminable := append(spotExcess, stoppable[stoppedNow:]...)
			toTerminate := min(excess, len(terminable))
			if toTerminate > 0 {
				instanceIDs := make([]string, toTerminate)
				for i := 0; i < toTerminate; i++ {
					instanceIDs[i] = terminable[i].InstanceID
				}
				if err := m.terminateInstances(ctx, poolName, instanceIDs, "excess_idle"); err != nil {
					poolLog.Error(ctx, "instances terminate failed", slog.String("error", err.Error()))
				} else {
					terminated += toTerminate
				}
			}
		}
	}

	if stopped-started > desiredStopped {
		excess := stopped - started - desiredStopped
		// The snapshot still lists the instances started above as stopped.
		leftStopped := m.filterByState(instances, stateStopped)[started:]
		// Exclude instances a local claim is mid-flight on: the claim has already
		// issued (or is about to issue) StartInstances, but EC2 may still report
		// the instance as stopped, and terminating it here would kill a job's runner.
		stoppedInstances := m.poolLockFor(poolName).filterNotInFlight(leftStopped)
		toTerminate := min(excess, len(stoppedInstances))
		if toTerminate > 0 {
			instanceIDs := make([]string, toTerminate)
			for i := 0; i < toTerminate; i++ {
				instanceIDs[i] = stoppedInstances[i].InstanceID
			}
			if err := m.terminateInstances(ctx, poolName, instanceIDs, "over_desired_stopped"); err != nil {
				poolLog.Error(ctx, "stopped instances terminate failed", slog.String("error", err.Error()))
			} else {
				terminated += toTerminate
			}
		}
	} else if stopped < desiredStopped && desiredRunning == 0 {
		// Need more stopped instances for warm/ephemeral pools (desiredRunning=0, desiredStopped>0).
		// Credit instances stopped into the reserve during this same pass: stoppedCount
		// instances are joining the stopped reserve but EC2 still reports them as running
		// in the snapshot, so creating against the stale stopped count over-provisions.
		// Also credit ready spares still within the bootstrap grace — they are pending
		// stopped-spares, so counting them prevents duplicate creation while they boot.
		deficit := desiredStopped - stopped - stoppedCount - withinGraceSpares
		if deficit > 0 {
			created += m.createPoolFleetInstances(ctx, poolName, "stopped_replenish", deficit, poolConfig)
		}
	}

	// Log reconciliation only when changes occurred
	if started+stoppedCount+created+terminated > 0 {
		poolLog.Info(ctx, "pool reconciled",
			slog.Int("desired_running", desiredRunning),
			slog.Int("desired_stopped", desiredStopped),
			slog.Int("running", running),
			slog.Int("stopped", stopped),
			slog.Int("ready", ready),
			slog.Int("busy", busy),
			slog.Int("started", started),
			slog.Int("stopped_count", stoppedCount),
			slog.Int("created", created),
			slog.Int("terminated", terminated))
	}

	// Publish the post-reconcile pool state gauges every cycle (utilization is
	// derivable from these states).
	if m.metrics != nil {
		_ = m.metrics.PublishPoolInstances(ctx, poolName, "running", running)
		_ = m.metrics.PublishPoolInstances(ctx, poolName, "stopped", stopped)
		_ = m.metrics.PublishPoolInstances(ctx, poolName, "ready", ready)
		_ = m.metrics.PublishPoolInstances(ctx, poolName, "busy", busy)
		// Published every cycle (including zero) so a sustained nonzero value is
		// alertable: an instance stuck assigned-but-not-busy is capacity the pool
		// keeps replacing, and the incident this guards against went unnoticed for
		// days because the only evidence was a log line.
		_ = m.metrics.PublishPoolInstances(ctx, poolName, "assigned_idle", assignedIdle)
		_ = m.metrics.PublishPoolDesired(ctx, poolName, "running", desiredRunning)
		_ = m.metrics.PublishPoolDesired(ctx, poolName, "stopped", desiredStopped)
		// Feed the global instances gauge from the authoritative per-pool counts
		// computed above (real running/stopped totals, not per-event 0/1 deltas
		// that drift and lose state on restart). Pool instances are on-demand.
		_ = m.metrics.PublishInstances(ctx, stateRunning, capacityOnDemand, poolName, running)
		_ = m.metrics.PublishInstances(ctx, stateStopped, capacityOnDemand, poolName, stopped)
	}

	// desiredRunning/desiredStopped here are the resolved targets this pass acted
	// on (ephemeral auto-scaling, then any linger floor), not the configured seed.
	if err := m.dbClient.UpdatePoolState(ctx, poolName, running, stopped, desiredRunning, desiredStopped); err != nil {
		if !errors.Is(err, db.ErrPoolNotFound) && !isShutdownErr(err) {
			poolLog.Error(ctx, "pool state update failed", slog.String("error", err.Error()))
		}
	}

	return nil
}

// ephemeralScaleDownWindow is the time window for keeping at least one instance
// after the last job. This prevents premature scale-to-zero when jobs are infrequent
// but the pool is still actively used.
const ephemeralScaleDownWindow = 4 * time.Hour

// getEphemeralAutoScaledCount returns the auto-scaled desired counts for ephemeral pools.
// Ephemeral pools scale stopped instances (not running) based on peak concurrency,
// since jobs claim and start stopped instances on-demand via ClaimAndStartPoolInstance.
// Returns (desiredRunning, desiredStopped, true) if scaling was applied, or (0, 0, false) for non-ephemeral pools.
func (m *Manager) getEphemeralAutoScaledCount(ctx context.Context, poolName string, poolConfig *db.PoolConfig) (int, int, bool) {
	if !poolConfig.Ephemeral {
		return 0, 0, false
	}

	// Check recent activity first (fast path, no query needed)
	// This also ensures minimum capacity is maintained if peak query fails
	var recentlyActive bool
	var sinceLastJob time.Duration
	if !poolConfig.LastJobTime.IsZero() {
		sinceLastJob = time.Since(poolConfig.LastJobTime)
		recentlyActive = sinceLastJob < ephemeralScaleDownWindow
	}

	p90, err := m.dbClient.GetPoolP90Concurrency(ctx, poolName, 1) // 1 hour window
	if err != nil {
		poolLog.Error(ctx, "p90 concurrency query failed",
			slog.String("error", err.Error()))
		// If recently active, keep minimum capacity despite query failure
		if recentlyActive {
			poolLog.Debug(ctx, "ephemeral pool keeping minimum capacity (query failed)",
				slog.Time("last_job_time", poolConfig.LastJobTime),
				slog.Duration("since_last_job", sinceLastJob))
			return 0, 1, true
		}
		return 0, poolConfig.DesiredStopped, true // Ephemeral pools always have desiredRunning=0
	}

	if p90 > 0 {
		desired := max(1, p90)
		poolLog.Info(ctx, "ephemeral pool auto-scaling",
			slog.Int("p90_concurrency", p90),
			slog.Int("desired_stopped", desired))
		return 0, desired, true
	}

	// P90 is 0, but check if pool was recently active
	if recentlyActive {
		poolLog.Debug(ctx, "ephemeral pool keeping minimum capacity",
			slog.Time("last_job_time", poolConfig.LastJobTime),
			slog.Duration("since_last_job", sinceLastJob))
		return 0, 1, true
	}

	return 0, poolConfig.DesiredStopped, true // Ephemeral pools always have desiredRunning=0
}

// effectiveHotSpec resolves a pool's effective hot spec (lingerMinutes, maxHot)
// from its PoolConfig using the precedence override > auto-recommendation > off,
// clamped to the fleet-wide HotPoolCaps. It returns (0, 0) — fully off, the cold
// path — whenever the master toggle is off, config is absent, or the resolved
// linger is <= 0 (a nil pool, no recommendation, or an operator's &0 force-cold).
// When linger is active but maxHot resolves to <1, maxHot floors to 1 (a lingered
// pool keeps at least one spare, matching the cost-first single-spare default).
func (m *Manager) effectiveHotSpec(pc *db.PoolConfig) (lingerMinutes, maxHot int) {
	if m.config == nil || !m.config.HotPoolsEnabled || pc == nil {
		return 0, 0
	}

	if pc.AutoTune != nil {
		lingerMinutes = pc.AutoTune.RecommendedLingerMinutes
		maxHot = pc.AutoTune.RecommendedMaxHot
	}
	if pc.OverrideLingerMinutes != nil {
		lingerMinutes = *pc.OverrideLingerMinutes
	}
	if pc.OverrideMaxHot != nil {
		maxHot = *pc.OverrideMaxHot
	}

	caps := m.config.HotPoolCaps
	if lingerMinutes < 0 {
		lingerMinutes = 0
	}
	if lingerMinutes > caps.MaxLingerMinutes {
		lingerMinutes = caps.MaxLingerMinutes
	}
	if maxHot > caps.MaxHot {
		maxHot = caps.MaxHot
	}

	if lingerMinutes <= 0 {
		return 0, 0
	}
	if maxHot < 1 {
		maxHot = 1
	}
	return lingerMinutes, maxHot
}

// lingerDesiredRunning returns the hot-pool running floor for this pool: maxHot
// while the pool has had job activity within its effective linger window, else 0.
// It is a floor, not an override — reconcilePool applies it via max() so it only
// raises the running target during a burst tail and never lowers a
// scheduled/admin target.
//
// Returns 0 whenever the master toggle is off or the pool's effective linger is 0
// (no recommendation, or an operator force-cold), so with the feature off this
// reads nothing new and changes no decision. It relies on LastJobTime, which only
// ephemeral pools stamp; persistent pools never activate linger (they use
// desired_running/schedules instead), which is intended: hot pools target the
// label-created ephemeral pools that pay the stopped-boot today.
func (m *Manager) lingerDesiredRunning(poolConfig *db.PoolConfig, now time.Time) int {
	lingerMinutes, maxHot := m.effectiveHotSpec(poolConfig)
	if lingerMinutes <= 0 {
		return 0
	}
	if poolConfig.LastJobTime.IsZero() {
		return 0
	}
	if now.Sub(poolConfig.LastJobTime) >= time.Duration(lingerMinutes)*time.Minute {
		return 0
	}
	return maxHot
}

// getScheduledDesiredCounts returns the desired running and stopped counts based on schedule.
func (m *Manager) getScheduledDesiredCounts(poolConfig *db.PoolConfig) (running, stopped int) {
	if len(poolConfig.Schedules) == 0 {
		return poolConfig.DesiredRunning, poolConfig.DesiredStopped
	}

	now := time.Now()
	currentHour := now.Hour()
	currentDay := now.Weekday()

	// Find matching schedule
	for _, schedule := range poolConfig.Schedules {
		if m.scheduleMatches(schedule, currentHour, currentDay) {
			return schedule.DesiredRunning, schedule.DesiredStopped
		}
	}

	// Fall back to default
	return poolConfig.DesiredRunning, poolConfig.DesiredStopped
}

// scheduleMatches checks if a schedule applies to the current time.
func (m *Manager) scheduleMatches(schedule db.PoolSchedule, hour int, day time.Weekday) bool {
	if len(schedule.DaysOfWeek) > 0 {
		dayMatch := false
		for _, d := range schedule.DaysOfWeek {
			if d == int(day) {
				dayMatch = true
				break
			}
		}
		if !dayMatch {
			return false
		}
	}

	if schedule.StartHour <= schedule.EndHour {
		// Normal range (e.g., 9-17)
		return hour >= schedule.StartHour && hour < schedule.EndHour
	}
	// Overnight range (e.g., 22-6)
	return hour >= schedule.StartHour || hour < schedule.EndHour
}

func (m *Manager) getPoolInstances(ctx context.Context, poolName string) ([]PoolInstance, error) {
	input := &ec2.DescribeInstancesInput{
		Filters: []types.Filter{
			{
				Name:   aws.String("tag:runs-fleet:pool"),
				Values: []string{poolName},
			},
			{
				Name:   aws.String("tag:runs-fleet:managed"),
				Values: []string{"true"},
			},
			{
				Name:   aws.String("instance-state-name"),
				Values: []string{"pending", "running", "stopping", "stopped"},
			},
		},
	}

	output, err := m.ec2Client.DescribeInstances(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("failed to describe instances: %w", err)
	}

	var instanceTypes []string
	for _, reservation := range output.Reservations {
		for _, inst := range reservation.Instances {
			instanceTypes = append(instanceTypes, string(inst.InstanceType))
		}
	}
	if err := fleet.EnsureInstanceTypes(ctx, m.ec2Client, instanceTypes); err != nil {
		poolLog.Warn(ctx, "instance type lookup failed, spec matching may fail",
			slog.String("error", err.Error()))
	}

	var instances []PoolInstance
	for _, reservation := range output.Reservations {
		for _, inst := range reservation.Instances {
			instanceType := string(inst.InstanceType)
			instance := PoolInstance{
				InstanceID:   aws.ToString(inst.InstanceId),
				State:        string(inst.State.Name),
				InstanceType: instanceType,
				Spot:         inst.InstanceLifecycle == types.InstanceLifecycleTypeSpot,
			}
			if inst.LaunchTime != nil {
				instance.LaunchTime = *inst.LaunchTime
			}
			for _, tg := range inst.Tags {
				if aws.ToString(tg.Key) == tagInstanceAssigned && aws.ToString(tg.Value) == "true" {
					instance.Assigned = true
					break
				}
			}

			// Populate spec fields from the instance catalog for multi-spec pool matching
			if spec, ok := fleet.GetInstanceSpec(instanceType); ok {
				instance.CPU = spec.CPU
				instance.RAM = spec.RAM
				instance.Arch = spec.Arch
				instance.Family = spec.Family
				instance.Gen = spec.Gen
			} else {
				poolLog.Warn(ctx, "instance type not in catalog, spec matching may fail",
					slog.String(logging.KeyInstanceID, instance.InstanceID),
					slog.String("instance_type", instanceType))
			}

			// Check idle tracking
			m.idleMu.Lock()
			if idleSince, ok := m.instanceIdle[instance.InstanceID]; ok {
				instance.IdleSince = idleSince
			} else if instance.State == stateRunning {
				// Initialize idle tracking for new running instances
				now := time.Now()
				m.instanceIdle[instance.InstanceID] = now
				instance.IdleSince = now
			}
			m.idleMu.Unlock()

			instances = append(instances, instance)
		}
	}

	return instances, nil
}

func (m *Manager) filterByState(instances []PoolInstance, state string) []PoolInstance {
	var filtered []PoolInstance
	for _, inst := range instances {
		if inst.State == state {
			filtered = append(filtered, inst)
		}
	}
	return filtered
}

// stopEligibleSpares returns the running instances that may safely be scaled
// down this pass: not busy, not reserved by a concurrent local claim, past the
// bootstrap grace window (stopping mid-boot churns the pool; a zero launch
// time counts as still-booting), and continuously not-busy for the dwell
// window (the busy set can momentarily miss a live instance — GSI lag, the
// claiming window — and stopping on a single such observation killed running
// jobs mid-flight). Deferred on-demand spares are returned as withinGrace:
// they are pending stopped-spares, and crediting them against the replenish
// deficit prevents duplicate creation while they finish booting. Spot
// instances are cold-start overflow that gets terminated once aged out, so
// they are never credited.
func (m *Manager) stopEligibleSpares(ctx context.Context, poolName string, runningInstances []PoolInstance, busyIDs []string, now time.Time) (candidates []PoolInstance, withinGrace int) {
	readyInstances := m.poolLockFor(poolName).filterNotInFlight(m.filterReadyInstances(runningInstances, busyIDs))
	candidates = make([]PoolInstance, 0, len(readyInstances))
	var graceDeferred, dwellDeferred int
	for _, inst := range readyInstances {
		if inst.LaunchTime.IsZero() || now.Sub(inst.LaunchTime) < m.bootstrapGracePeriod {
			graceDeferred++
			if !inst.Spot {
				withinGrace++
			}
			continue
		}
		if !m.readyLongEnough(poolName, inst.InstanceID, now) {
			dwellDeferred++
			if !inst.Spot {
				withinGrace++
			}
			continue
		}
		candidates = append(candidates, inst)
	}
	if graceDeferred > 0 {
		poolLog.Info(ctx, "deferring stop of still-bootstrapping spares",
			slog.String("pool_name", poolName),
			slog.Int("within_grace", graceDeferred))
	}
	if dwellDeferred > 0 {
		poolLog.Info(ctx, "deferring stop of recently-active spares",
			slog.String("pool_name", poolName),
			slog.Int("within_dwell", dwellDeferred))
	}
	return candidates, withinGrace
}

// withoutLiveConfig drops scale-down candidates whose runner config still
// exists: their agent has (or is about to consume) a live assignment even if
// the busy set misses it — cross-replica claim races, jobs finalized early by
// housekeeping, or duplicate dispatches whose sibling completed the shared
// record. An unknown state (checker error) also keeps the instance: the worst
// case of keeping is a one-cycle deferral, the worst case of stopping is a
// killed registration. Probing stops once needed clean candidates are found —
// bounded by the scale-down size in the common case, by len(candidates) when
// live-config instances precede the clean ones. Dropped instances are real
// assignments, not deferred spares, so they are deliberately not credited to
// the stopped-replenish deficit the way grace/dwell deferrals are.
func (m *Manager) withoutLiveConfig(ctx context.Context, poolName string, candidates []PoolInstance, needed int) []PoolInstance {
	if m.configChecker == nil || len(candidates) == 0 || needed <= 0 {
		return candidates
	}
	kept := make([]PoolInstance, 0, min(needed, len(candidates)))
	skippedIDs := make([]string, 0, len(candidates))
	for _, inst := range candidates {
		if len(kept) >= needed {
			break
		}
		hasConfig, err := m.configChecker.HasRunnerConfig(ctx, inst.InstanceID)
		if err != nil {
			poolLog.Warn(ctx, "runner config check failed; keeping instance",
				slog.String("pool_name", poolName),
				slog.String(logging.KeyInstanceID, inst.InstanceID),
				slog.String("error", err.Error()))
			skippedIDs = append(skippedIDs, inst.InstanceID)
			continue
		}
		if hasConfig {
			skippedIDs = append(skippedIDs, inst.InstanceID)
			continue
		}
		kept = append(kept, inst)
	}
	if len(skippedIDs) > 0 {
		// Instance IDs, not just a count: a deferral that never clears is the only
		// symptom of an instance whose agent died without its termination message,
		// and a count alone cannot tell a rotating set from a stuck one.
		poolLog.Info(ctx, "deferring scale-down of instances with live runner config",
			slog.String("pool_name", poolName),
			slog.Int(logging.KeyCount, len(skippedIDs)),
			slog.Any("instance_ids", skippedIDs))
	}
	return kept
}

func (m *Manager) filterIdleInstances(instances []PoolInstance, idleTimeoutMinutes int) []PoolInstance {
	if idleTimeoutMinutes <= 0 {
		idleTimeoutMinutes = 10 // Default 10 minutes
	}

	threshold := time.Now().Add(-time.Duration(idleTimeoutMinutes) * time.Minute)
	var idle []PoolInstance
	for _, inst := range instances {
		if !inst.IdleSince.IsZero() && inst.IdleSince.Before(threshold) {
			idle = append(idle, inst)
		}
	}
	return idle
}

// filterReadyInstances returns running instances that are not busy (no running job)
// and have not already been assigned a runner config. Used for warm pools where we
// want to stop instances immediately without idle timeout. Previously-assigned
// instances are excluded because their agent is serving GitHub as surplus and
// self-terminates when it finishes: stopping one would race that shutdown, and
// they are not spare capacity either way (see the ready accounting in reconcilePool).
func (m *Manager) filterReadyInstances(instances []PoolInstance, busyInstanceIDs []string) []PoolInstance {
	busySet := make(map[string]struct{}, len(busyInstanceIDs))
	for _, id := range busyInstanceIDs {
		busySet[id] = struct{}{}
	}

	var ready []PoolInstance
	for _, inst := range instances {
		if inst.State != stateRunning || inst.Assigned {
			continue
		}
		if _, isBusy := busySet[inst.InstanceID]; !isBusy {
			ready = append(ready, inst)
		}
	}
	return ready
}

func (m *Manager) startInstances(ctx context.Context, poolName string, instanceIDs []string, reason string) error {
	if len(instanceIDs) == 0 {
		return nil
	}

	_, err := m.ec2Client.StartInstances(ctx, &ec2.StartInstancesInput{
		InstanceIds: instanceIDs,
	})
	if err != nil {
		return fmt.Errorf("failed to start instances: %w", err)
	}

	m.publishPoolAction(ctx, poolName, poolActionStart, reason, len(instanceIDs))

	poolLog.Info(ctx, "instances started",
		slog.Int(logging.KeyCount, len(instanceIDs)),
		slog.Any("instance_ids", instanceIDs))
	return nil
}

// publishPoolAction emits one pool action metric per affected instance so the
// pool_actions counter reflects instance-level scaling volume.
func (m *Manager) publishPoolAction(ctx context.Context, poolName, action, reason string, count int) {
	if m.metrics == nil {
		return
	}
	for i := 0; i < count; i++ {
		_ = m.metrics.PublishPoolAction(ctx, poolName, action, reason)
	}
}

// isIncorrectInstanceStateError reports whether err is EC2's IncorrectInstanceState,
// returned when an instance is no longer in a state from which it can be stopped
// (already stopping/stopped, or still pending). Modeled on fleet.isCapacityError:
// prefer the typed smithy code, fall back to a substring match.
func isIncorrectInstanceStateError(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode() == "IncorrectInstanceState"
	}
	return strings.Contains(err.Error(), "IncorrectInstanceState")
}

func (m *Manager) stopInstances(ctx context.Context, poolName string, instanceIDs []string, reason string) error {
	if len(instanceIDs) == 0 {
		return nil
	}

	_, err := m.ec2Client.StopInstances(ctx, &ec2.StopInstancesInput{
		InstanceIds: instanceIDs,
	})
	if err != nil {
		return fmt.Errorf("failed to stop instances: %w", err)
	}

	// Remove from idle tracking
	m.forgetInstances(instanceIDs...)

	m.publishPoolAction(ctx, poolName, poolActionStop, reason, len(instanceIDs))

	poolLog.Info(ctx, "instances stopped",
		slog.Int(logging.KeyCount, len(instanceIDs)),
		slog.String("reason", reason),
		slog.Any("instance_ids", instanceIDs))
	return nil
}

func (m *Manager) terminateInstances(ctx context.Context, poolName string, instanceIDs []string, reason string) error {
	if len(instanceIDs) == 0 {
		return nil
	}

	_, err := m.ec2Client.TerminateInstances(ctx, &ec2.TerminateInstancesInput{
		InstanceIds: instanceIDs,
	})
	if err != nil {
		return fmt.Errorf("failed to terminate instances: %w", err)
	}

	// Remove from idle tracking
	m.forgetInstances(instanceIDs...)

	m.publishPoolAction(ctx, poolName, poolActionTerminate, reason, len(instanceIDs))

	poolLog.Info(ctx, "instances terminated",
		slog.Int(logging.KeyCount, len(instanceIDs)),
		slog.String("reason", reason),
		slog.Any("instance_ids", instanceIDs))
	return nil
}

// forgetInstances drops instances from idle tracking under idleMu. It is the one
// place idle entries are deleted outside MarkInstanceIdle, so the stop/terminate/
// claim paths share the same lock discipline instead of hand-rolling it.
func (m *Manager) forgetInstances(instanceIDs ...string) {
	m.idleMu.Lock()
	defer m.idleMu.Unlock()
	for _, id := range instanceIDs {
		delete(m.instanceIdle, id)
		// An instance belongs to a single pool, so clearing it from every pool's
		// streak map is correct and cheap (it exists in at most one).
		for _, streaks := range m.readySince {
			delete(streaks, id)
		}
	}
}

// updateReadySince refreshes a pool's per-instance not-busy streaks: a busy
// instance has its streak cleared; a not-busy instance starts a streak when it has
// none (an existing streak is preserved so the dwell keeps accruing across passes).
// Streaks for instances no longer running in this pool are pruned so the map stays
// bounded. Scoped to poolName so reconciling one pool never disturbs another's
// streaks in the same pass.
func (m *Manager) updateReadySince(poolName string, running []PoolInstance, busyIDs []string, now time.Time) {
	busySet := make(map[string]struct{}, len(busyIDs))
	for _, id := range busyIDs {
		busySet[id] = struct{}{}
	}

	m.idleMu.Lock()
	defer m.idleMu.Unlock()
	streaks := m.readySince[poolName]
	if streaks == nil {
		streaks = make(map[string]time.Time)
		m.readySince[poolName] = streaks
	}
	live := make(map[string]struct{}, len(running))
	for _, inst := range running {
		live[inst.InstanceID] = struct{}{}
		if _, isBusy := busySet[inst.InstanceID]; isBusy {
			delete(streaks, inst.InstanceID)
			continue
		}
		if _, ok := streaks[inst.InstanceID]; !ok {
			streaks[inst.InstanceID] = now
		}
	}
	for id := range streaks {
		if _, ok := live[id]; !ok {
			delete(streaks, id)
		}
	}
}

// readyLongEnough reports whether an instance in the pool has been continuously
// not-busy for at least readyDwellPeriod. A disabled dwell (<=0) always passes; a
// missing streak (never observed not-busy, or just cleared) never passes.
func (m *Manager) readyLongEnough(poolName, instanceID string, now time.Time) bool {
	if m.readyDwellPeriod <= 0 {
		return true
	}
	m.idleMu.Lock()
	defer m.idleMu.Unlock()
	since, ok := m.readySince[poolName][instanceID]
	if !ok {
		return false
	}
	return now.Sub(since) >= m.readyDwellPeriod
}

// MarkInstanceBusy marks an instance as busy (has an assigned job).
func (m *Manager) MarkInstanceBusy(instanceID string) {
	m.forgetInstances(instanceID)
}

// MarkInstanceIdle marks an instance as idle (no assigned job).
func (m *Manager) MarkInstanceIdle(instanceID string) {
	m.idleMu.Lock()
	defer m.idleMu.Unlock()
	m.instanceIdle[instanceID] = time.Now()
}

// ErrNoAvailableInstance is returned when no instance is available in the pool.
var ErrNoAvailableInstance = errors.New("no available instance in pool")

// ErrClaimContextDone is returned when a claim is attempted with an already
// expired or cancelled context. Callers should treat this as retryable (e.g.
// leave the SQS message for redelivery) rather than proceeding to make AWS
// calls that would immediately fail and trigger a DOA cascade.
var ErrClaimContextDone = errors.New("claim aborted: context already done")

// AvailableInstance represents an instance that can be assigned to a job.
type AvailableInstance struct {
	InstanceID   string
	InstanceType string
	State        string // "stopped" or "running"
}

// IsFromRunningSpare reports whether this instance was claimed while already
// running (a hot-pool spare, assigned with no boot) rather than started from
// stopped. Callers use it to mark the job a hot-pool hit.
func (a *AvailableInstance) IsFromRunningSpare() bool {
	return a != nil && a.State == stateRunning
}

// GetAvailableInstance finds a stopped instance in the pool that can be started for a job.
// Returns ErrNoAvailableInstance if no stopped instances are available.
// Running idle instances are not returned - they require agent changes for reuse.
// Note: This method only finds an instance. Use ClaimAndStartPoolInstance for atomic claim+start.
func (m *Manager) GetAvailableInstance(ctx context.Context, poolName string) (*AvailableInstance, error) {
	if m.ec2Client == nil {
		return nil, fmt.Errorf("EC2 client not configured")
	}

	ctx = logging.ContextWith(ctx, slog.String(logging.KeyPoolName, poolName))

	instances, err := m.getPoolInstances(ctx, poolName)
	if err != nil {
		return nil, fmt.Errorf("failed to get pool instances: %w", err)
	}

	// Find stopped instances (can be started with new config)
	for _, inst := range instances {
		if inst.State == stateStopped {
			return &AvailableInstance{
				InstanceID:   inst.InstanceID,
				InstanceType: inst.InstanceType,
				State:        inst.State,
			}, nil
		}
	}

	return nil, ErrNoAvailableInstance
}

// StartInstanceForJob starts a stopped pool instance for a job.
// The caller must have already updated the instance's runner config in SSM.
// The repo parameter is used to tag the instance with the Role tag for cost allocation.
// Returns the instance ID on success.
// Note: Prefer ClaimAndStartPoolInstance for atomic claim+start to avoid race conditions.
func (m *Manager) StartInstanceForJob(ctx context.Context, instanceID, repo string) error {
	if m.ec2Client == nil {
		return fmt.Errorf("EC2 client not configured")
	}

	ctx = logging.ContextWith(ctx, slog.String(logging.KeyInstanceID, instanceID))

	_, err := m.ec2Client.StartInstances(ctx, &ec2.StartInstancesInput{
		InstanceIds: []string{instanceID},
	})
	if err != nil {
		return fmt.Errorf("failed to start instance %s: %w", instanceID, err)
	}

	m.markInstanceAssigned(ctx, instanceID, repo)

	poolLog.Info(ctx, "pool instance started for job")
	return nil
}

// markInstanceAssigned records that an instance has been handed to a job: it
// tags the instance with Role for cost allocation (best-effort — tagging is not
// on the critical path) and drops it from idle/ready tracking so the reconciler
// won't stop or terminate it. Shared by the stopped-instance start path and the
// hot-pool running-instance claim path, which reuses a live spare and therefore
// must NOT call StartInstances.
func (m *Manager) markInstanceAssigned(ctx context.Context, instanceID, repo string) {
	// tagInstanceAssigned is written unconditionally — it is what keeps this
	// instance out of later hot claims once its agent has consumed a config, so
	// it must not depend on the repo being known. Pool instances are created
	// without the Role tag since the repo is unknown at creation time; it is
	// applied here at assignment when available.
	tags := []types.Tag{
		{
			Key:   aws.String(tagInstanceAssigned),
			Value: aws.String("true"),
		},
	}
	if repo != "" {
		tags = append(tags, types.Tag{
			Key:   aws.String("Role"),
			Value: aws.String(repo),
		})
	}
	if _, err := m.ec2Client.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: []string{instanceID},
		Tags:      tags,
	}); err != nil {
		// Best-effort: a lost tag write degrades to the config-presence guards,
		// which catch the same instance one probe later.
		poolLog.Warn(ctx, "failed to tag assigned instance",
			slog.String("error", err.Error()))
	}

	// forgetInstances clears both idle tracking and the not-busy streak so the
	// reconciler treats the instance as busy immediately (own-replica dwell
	// protection); the cross-replica race is seconds-wide and watchdog-covered.
	m.forgetInstances(instanceID)
}

// instanceClaimTTL is the TTL for instance claims in DynamoDB.
// Set to 5 minutes to allow for EC2 start + SSM config + agent boot.
const instanceClaimTTL = 5 * time.Minute

// ClaimAndStartPoolInstance atomically finds, claims, and starts a stopped pool instance.
// Returns the claimed instance on success, ErrNoAvailableInstance if no instance available,
// or ErrClaimContextDone (retryable) if the caller's budget is already spent on entry.
//
// The jobID parameter is used for distributed locking via DynamoDB conditional writes.
// This prevents race conditions in multi-orchestrator deployments where multiple
// orchestrators might try to claim the same stopped instance for different jobs.
//
// The repo parameter is used to tag the instance with the Role tag for cost allocation.
// Pool instances are created without knowing which repo will use them, so the tag is
// applied when the instance is assigned to a job.
//
// The spec parameter is used for multi-spec pool matching. If non-nil, only instances
// that satisfy the spec requirements are considered. Matching instances are sorted
// by CPU ascending (best-fit: smallest instance that meets requirements).
// If nil, any stopped instance is eligible (legacy behavior).
//
// Concurrency: this method never holds an in-memory lock across an AWS or DynamoDB
// call. Candidate selection takes a short per-pool lock to mark the chosen instance
// in-flight (so two local goroutines never attempt the same one), then releases it
// before claiming in DynamoDB and starting the instance. The DynamoDB conditional
// write in ClaimInstanceForJob remains the authoritative cross-process guard against
// double-claims. Different pools use independent locks and do not serialize.
//
// The claim flow is:
//  1. Reject immediately if the context is already done (retryable; avoids DOA AWS calls)
//  2. Find all stopped instances in the pool (DescribeInstances, unlocked)
//  3. Filter by spec requirements (if spec is provided) and sort by CPU ascending
//  4. For each candidate: reserve it locally under a short per-pool lock, then
//     atomically claim it in DynamoDB (unlocked); on conflict, release the local
//     reservation and try the next candidate
//  5. Start the EC2 instance and tag it with the repo (unlocked)
//  6. If start fails, release the DynamoDB claim and return error
//
// The caller is responsible for releasing the claim after job completion or failure
// by calling the DB's ReleaseInstanceClaim method.
func (m *Manager) ClaimAndStartPoolInstance(ctx context.Context, poolName string, jobID int64, repo string, spec *fleet.FlexibleSpec) (*AvailableInstance, error) {
	if m.dbClient == nil {
		return nil, fmt.Errorf("DB client not configured for distributed locking")
	}

	// Dead-context guard: if the budget is already spent, fail fast and retryable
	// instead of issuing AWS calls that would error at 0ms and cascade.
	if err := ctx.Err(); err != nil {
		poolLog.Warn(ctx, "claim aborted: context already done on entry",
			slog.String(logging.KeyPoolName, poolName),
			slog.String("error", err.Error()))
		return nil, fmt.Errorf("%w: %w", ErrClaimContextDone, err)
	}

	ctx = logging.ContextWith(ctx, slog.String(logging.KeyPoolName, poolName))

	// Get all pool instances in the pool (no lock held across this AWS call).
	instances, err := m.getPoolInstances(ctx, poolName)
	if err != nil {
		return nil, fmt.Errorf("failed to get pool instances: %w", err)
	}

	// Candidate order: for a pool with a live effective linger window, prefer a
	// running∧not-busy spare (zero boot — the whole point of hot pools) over a
	// stopped instance; otherwise only stopped instances are eligible, exactly as
	// before. When the master toggle is off (the common case) NO PoolConfig read
	// and NO busy-instance query are issued, so the default path makes zero extra
	// DB reads.
	candidates := m.claimCandidates(ctx, poolName, instances, spec)

	pl := m.poolLockFor(poolName)

	// Time the DynamoDB claim acquire across all candidates: from the first
	// attempt to either a successful claim or exhaustion. This is the cross-
	// instance contention signal (the conditional write is the authoritative
	// guard); emitted once per claim attempt regardless of outcome.
	claimStart := time.Now()
	claimEmitted := false
	emitClaimWait := func() {
		if !claimEmitted && m.metrics != nil {
			_ = m.metrics.PublishLockWaitSeconds(ctx, lockClaim, time.Since(claimStart).Seconds())
		}
		claimEmitted = true
	}
	defer emitClaimWait()

	// Try to claim and start each candidate instance.
	for _, inst := range candidates {
		// Reserve the candidate locally under a short per-pool lock so two
		// goroutines in this process never attempt the same instance. The lock
		// is released before any AWS/DynamoDB call.
		if !pl.reserve(inst.InstanceID) {
			// Another local goroutine is already attempting this instance.
			continue
		}

		instance := &AvailableInstance{
			InstanceID:   inst.InstanceID,
			InstanceType: inst.InstanceType,
			State:        inst.State,
		}

		// Atomically claim this instance in DynamoDB (authoritative guard).
		if err := m.dbClient.ClaimInstanceForJob(ctx, instance.InstanceID, jobID, instanceClaimTTL); err != nil {
			pl.release(instance.InstanceID)
			if errors.Is(err, db.ErrInstanceAlreadyClaimed) {
				continue
			}
			return nil, fmt.Errorf("failed to claim instance in DynamoDB: %w", err)
		}
		// Claim acquired: record the wait now so the subsequent AWS call is not
		// counted as lock-wait time.
		emitClaimWait()

		if inst.State == stateRunning {
			// A running spare with an existing runner config was assigned before
			// and its agent may already hold that config — the agent reads it once
			// at boot and never revalidates, so assigning here would register the
			// old job. Checked AFTER the claim: config presence while holding the
			// claim is by definition stale (the normal flow writes config only
			// after its own claim), whereas check-then-claim races a concurrent
			// assignment's config write. Unknown state skips too (fail-closed).
			if m.configChecker != nil {
				hasConfig, err := m.configChecker.HasRunnerConfig(ctx, instance.InstanceID)
				if err != nil || hasConfig {
					if err != nil {
						poolLog.Warn(ctx, "runner config check failed; skipping hot spare",
							slog.String(logging.KeyInstanceID, instance.InstanceID),
							slog.String("error", err.Error()))
					} else {
						poolLog.Info(ctx, "skipping hot spare with stale runner config",
							slog.String(logging.KeyInstanceID, instance.InstanceID))
					}
					if releaseErr := m.dbClient.ReleaseInstanceClaim(ctx, instance.InstanceID, jobID); releaseErr != nil {
						poolLog.Error(ctx, "instance claim release failed after config check",
							slog.String(logging.KeyInstanceID, instance.InstanceID),
							slog.String("error", releaseErr.Error()))
					}
					pl.release(instance.InstanceID)
					continue
				}
			}
			// Hot spare: the instance is already running with a live standby agent
			// polling for config, so we assign it WITHOUT StartInstances — just tag
			// it and drop it from ready tracking. The agent picks up the config the
			// caller writes next and runs the one job, then self-terminates: the
			// one-shot posture is unchanged (a hot spare serves exactly one job).
			m.markInstanceAssigned(ctx, instance.InstanceID, repo)
			poolLog.Info(ctx, "hot pool spare assigned for job",
				slog.String(logging.KeyInstanceID, instance.InstanceID))
			pl.release(instance.InstanceID)
			return instance, nil
		}

		// Stopped instance: start it. The DynamoDB claim holds the cross-process
		// lock; the local reservation can be dropped now that the claim is
		// authoritative.
		if err := m.StartInstanceForJob(ctx, instance.InstanceID, repo); err != nil {
			// Release the DynamoDB claim since we failed to start.
			if releaseErr := m.dbClient.ReleaseInstanceClaim(ctx, instance.InstanceID, jobID); releaseErr != nil {
				poolLog.Error(ctx, "instance claim release failed after start failure",
					slog.String(logging.KeyInstanceID, instance.InstanceID),
					slog.String("error", releaseErr.Error()))
			}
			pl.release(instance.InstanceID)
			return nil, fmt.Errorf("failed to start claimed instance: %w", err)
		}

		pl.release(instance.InstanceID)
		return instance, nil
	}

	return nil, ErrNoAvailableInstance
}

// claimCandidates returns the ordered list of instances eligible to serve a job.
// For a pool whose effective hot spec has a live linger window it prefers
// running∧not-busy spares (spec-matched, CPU-ascending) so a job lands on a live
// agent with zero boot, then falls back to stopped instances. Whenever the master
// toggle is off, only stopped instances are returned and NO PoolConfig read and
// NO busy query are performed, so the default path is byte-for-byte the prior
// behavior.
//
// Each state group is sorted by CPU-then-RAM ascending (best-fit) and the two
// groups are concatenated running-first, so a hot spare is always tried before a
// stopped instance.
func (m *Manager) claimCandidates(ctx context.Context, poolName string, instances []PoolInstance, spec *fleet.FlexibleSpec) []PoolInstance {
	stopped := make([]PoolInstance, 0, len(instances))
	for _, inst := range instances {
		if inst.State == stateStopped && inst.matchesFlexibleSpec(spec) {
			stopped = append(stopped, inst)
		}
	}
	sortByBestFit(stopped)

	// Free master-off gate: no PoolConfig read, no busy query, no running claim —
	// exactly the prior behavior. This is the cheap path taken on every claim while
	// the feature is off.
	if m.config == nil || !m.config.HotPoolsEnabled {
		return stopped
	}

	// Master on: resolve this pool's effective hot spec. A pool that isn't hot
	// (linger 0 — no recommendation, or an operator force-cold) is stopped-only,
	// the same as the cold path. Degrade to stopped-only if the config read fails.
	poolConfig, err := m.dbClient.GetPoolConfig(ctx, poolName)
	if err != nil || poolConfig == nil {
		return stopped
	}
	if linger, _ := m.effectiveHotSpec(poolConfig); linger <= 0 {
		return stopped
	}

	// GetPoolBusyInstanceIDs is mandatory before reusing a running instance: an
	// instance's claim can expire mid-job (5-min TTL), so "running" alone does not
	// mean idle. On a busy-query error we degrade to stopped-only rather than risk
	// handing out a busy instance.
	busyIDs, err := m.dbClient.GetPoolBusyInstanceIDs(ctx, poolName)
	if err != nil {
		poolLog.Warn(ctx, "busy-instance query failed; hot-pool claim degrading to stopped-only",
			slog.String("error", err.Error()))
		return stopped
	}
	busy := make(map[string]struct{}, len(busyIDs))
	for _, id := range busyIDs {
		busy[id] = struct{}{}
	}

	running := make([]PoolInstance, 0, len(instances))
	for _, inst := range instances {
		if inst.State != stateRunning {
			continue
		}
		// Only reuse on-demand spares: a running spot instance is cold-start
		// overflow that can be interrupted mid-job, so assigning a job to it would
		// forfeit the reliability the warm pool exists to provide. A linger spare
		// is always on-demand (createPoolFleetInstances), so this excludes only
		// stray overflow, never a real hot spare.
		if inst.Spot {
			continue
		}
		// A previously-assigned instance still hosts the agent that consumed that
		// config, and the agent never re-reads it — handing this instance a new
		// job would register a runner for the old one. Filtered here rather than
		// mid-claim so no DynamoDB claim or secrets probe is spent on it.
		if inst.Assigned {
			continue
		}
		if _, isBusy := busy[inst.InstanceID]; isBusy {
			continue
		}
		if !inst.matchesFlexibleSpec(spec) {
			continue
		}
		running = append(running, inst)
	}
	sortByBestFit(running)

	return append(running, stopped...)
}

// sortByBestFit sorts instances CPU-ascending then RAM-ascending in place so the
// smallest instance that meets the spec is tried first.
func sortByBestFit(insts []PoolInstance) {
	sort.Slice(insts, func(i, j int) bool {
		if insts[i].CPU != insts[j].CPU {
			return insts[i].CPU < insts[j].CPU
		}
		return insts[i].RAM < insts[j].RAM
	})
}

// reserve marks an instance as being claimed by a local goroutine. It returns
// false if another local goroutine has already reserved it. The critical section
// is in-memory only and never spans an AWS or DynamoDB call.
func (pl *poolLock) reserve(instanceID string) bool {
	pl.mu.Lock()
	defer pl.mu.Unlock()
	if _, ok := pl.inFlight[instanceID]; ok {
		return false
	}
	pl.inFlight[instanceID] = struct{}{}
	return true
}

// release clears a local reservation for an instance.
func (pl *poolLock) release(instanceID string) {
	pl.mu.Lock()
	delete(pl.inFlight, instanceID)
	pl.mu.Unlock()
}

// filterNotInFlight returns the subset of instances that are not currently
// reserved by a local claim. Used by reconciliation to avoid terminating an
// instance a concurrent claim has selected. The critical section is in-memory
// only.
func (pl *poolLock) filterNotInFlight(instances []PoolInstance) []PoolInstance {
	pl.mu.Lock()
	defer pl.mu.Unlock()
	if len(pl.inFlight) == 0 {
		return instances
	}
	filtered := make([]PoolInstance, 0, len(instances))
	for _, inst := range instances {
		if _, ok := pl.inFlight[inst.InstanceID]; ok {
			continue
		}
		filtered = append(filtered, inst)
	}
	return filtered
}

// StopPoolInstance stops a pool instance (e.g., after failed SSM config).
func (m *Manager) StopPoolInstance(ctx context.Context, instanceID string) error {
	if m.ec2Client == nil {
		return fmt.Errorf("EC2 client not configured")
	}

	ctx = logging.ContextWith(ctx, slog.String(logging.KeyInstanceID, instanceID))

	_, err := m.ec2Client.StopInstances(ctx, &ec2.StopInstancesInput{
		InstanceIds: []string{instanceID},
	})
	if err != nil {
		return fmt.Errorf("failed to stop instance %s: %w", instanceID, err)
	}

	// Remove from busy tracking
	m.forgetInstances(instanceID)

	poolLog.Info(ctx, "pool instance stopped")
	return nil
}

// countInstanceStates counts running, stopped, busy, and ready instances.
// Busy count is intersected with actual pool instances to prevent stale job records
// from inflating the count and triggering runaway scaling.
func countInstanceStates(instances []PoolInstance, busyIDs []string) (running, stopped, busy, ready int) {
	for _, inst := range instances {
		switch inst.State {
		case stateRunning:
			running++
		case stateStopped:
			stopped++
		}
	}

	busySet := make(map[string]struct{}, len(busyIDs))
	for _, id := range busyIDs {
		busySet[id] = struct{}{}
	}
	for _, inst := range instances {
		if inst.State != stateRunning {
			continue
		}
		if _, ok := busySet[inst.InstanceID]; ok {
			busy++
		}
	}
	ready = running - busy
	return
}

// createPoolFleetInstances creates new on-demand instances for a pool.
// Returns the number of instances successfully created.
// Uses on-demand instances for warm pools because stop/start reliability
// matters more than spot savings on short-lived job execution.
func (m *Manager) createPoolFleetInstances(ctx context.Context, poolName, reason string, count int, poolConfig *db.PoolConfig) int {
	instanceTypes, arch := resolvePoolInstanceTypes(ctx, poolConfig)
	if len(instanceTypes) == 0 {
		poolLog.Warn(ctx, "no instance types resolved")
		return 0
	}

	ranked := m.fleetManager.RankInstanceTypesByPrice(ctx, instanceTypes)

	var created int
	for i := 0; i < count; i++ {
		subnetID := m.selectSubnet()
		if subnetID == "" {
			poolLog.Error(ctx, "no subnets configured for pool")
			break
		}
		spec := &fleet.LaunchSpec{
			RunID:        time.Now().UnixNano(),
			InstanceType: ranked[m.randIntn(len(ranked))],
			SubnetID:     subnetID,
			SubnetIDs:    m.config.SubnetIDs,
			Pool:         poolName,
			Arch:         arch,
			Reason:       reason,
		}
		if _, err := m.fleetManager.CreateOnDemandInstance(ctx, spec); err != nil {
			poolLog.Error(ctx, "on-demand instance creation failed",
				slog.String("error", err.Error()))
			continue
		}
		created++
		m.publishPoolAction(ctx, poolName, poolActionCreate, reason, 1)
	}
	return created
}

// resolvePoolInstanceTypes resolves instance types for a pool configuration.
// For ephemeral pools with flexible specs, uses GitHub's resolution logic.
// For legacy pools with a single InstanceType, returns that type.
func resolvePoolInstanceTypes(ctx context.Context, poolConfig *db.PoolConfig) ([]string, string) {
	// If pool has flexible specs, resolve them
	if poolConfig.CPUMin > 0 || poolConfig.CPUMax > 0 {
		jobConfig := &github.JobConfig{
			Arch:     poolConfig.Arch,
			CPUMin:   poolConfig.CPUMin,
			CPUMax:   poolConfig.CPUMax,
			RAMMin:   poolConfig.RAMMin,
			RAMMax:   poolConfig.RAMMax,
			Families: poolConfig.Families,
		}
		if err := github.ResolveFlexibleSpec(jobConfig); err != nil {
			poolLog.Error(ctx, "flexible spec resolution failed", slog.String("error", err.Error()))
			// Fall back to a pinned InstanceType if one exists. Ephemeral pools no
			// longer pin one (they carry only the flexible spec), so this only helps
			// legacy admin-created pools; for ephemeral pools an unsatisfiable spec
			// yields no launch this cycle. The catalog only grows, but the default
			// families follow the newest generations, so a spec that resolved once
			// can stop resolving.
			if poolConfig.InstanceType != "" {
				return []string{poolConfig.InstanceType}, poolConfig.Arch
			}
			return nil, ""
		}
		return jobConfig.InstanceTypes, jobConfig.Arch
	}

	// Legacy pool with single instance type
	if poolConfig.InstanceType != "" {
		return []string{poolConfig.InstanceType}, poolConfig.Arch
	}

	return nil, ""
}
