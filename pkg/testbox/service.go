package testbox

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	gh "github.com/Shavakan/runs-fleet/pkg/github"
)

// A box moves from Starting to Ready to Stopping and Closed.
const (
	Starting = "starting"
	Ready    = "ready"
	Stopping = "stopping"
	Closed   = "closed"
	Idle     = 10 * time.Minute
	Lifetime = time.Hour
)

// ErrMissing conceals reservations belonging to another owner.
var (
	ErrMissing  = errors.New("testbox unavailable")
	ErrConflict = errors.New("testbox changed concurrently")
	errOtherRun = errors.New("reservation already has a workflow run")
)

// Box persists the immutable owner and instance binding across MCP connections.
type Box struct {
	NextPoll        int64  `json:"-"`
	MissingSince    int64  `json:"-" dynamodbav:",omitempty"`
	PollState       string `json:"-"`
	EnqueuedJob     int64  `json:"-"`
	ID              string `json:"id" dynamodbav:"id"`
	Owner           string `json:"-" dynamodbav:"owner"`
	Repo            string `json:"repo"`
	State           string `json:"state" dynamodbav:"state"`
	RunID           int64  `json:"run_id,omitempty"`
	Instance        string `json:"instance,omitempty"`
	Version         int64  `json:"-" dynamodbav:"version"`
	Created         int64  `json:"created"`
	ProvisionAt     int64  `json:"-"`
	DispatchRetried bool   `json:"-"`
	DispatchAt      int64  `json:"-"`
	Activity        int64  `json:"-"`
	ActiveOp        string `json:"active_operation,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

// Observation records workflow and runner state from the provisioning backend.
type Observation struct {
	RunID                            int64
	Instance                         string
	InstanceChecked, InstanceMissing bool
	Ready, Done                      bool
	Reason                           string
}

// Store conditionally replaces records at a known version.
type Store interface {
	Get(context.Context, string) (Box, error)
	Put(context.Context, Box, int64) error
	Active(context.Context, func(Box) error) error
}

// Fleet owns external dispatch, discovery and confirmed termination.
type Fleet interface {
	Dispatch(context.Context, Box) (int64, error)
	Observe(context.Context, Box) (Observation, error)
	Close(context.Context, Box) (bool, error)
}

// Service coordinates job lifetimes using conditional writes shared by all orchestrators.
type Service struct {
	Resource string
	Store    Store
	Fleet    Fleet
	Now      func() time.Time
}

// Launch reuses the reservation for the same owner, repository and request key.
func (s *Service) Launch(ctx context.Context, owner, repo, key string) (Box, error) {
	if owner == "" || repo == "" || len(key) == 0 || len(key) > 128 {
		return Box{}, errors.New("expected owner, repository and request key")
	}
	id := fmt.Sprintf("%x", sha256.Sum256([]byte(s.Resource+"\x00"+owner+"\x00"+repo+"\x00"+key)))
	now := s.Now().Unix()
	b := Box{ID: id, Owner: owner, Repo: repo, State: Starting, Version: 1, Created: now, Activity: now, DispatchAt: now}
	if err := s.Store.Put(ctx, b, 0); errors.Is(err, ErrConflict) {
		return s.Owned(ctx, owner, id)
	} else if err != nil {
		return Box{}, err
	}
	return s.dispatch(ctx, b)
}

func (s *Service) dispatch(ctx context.Context, b Box) (Box, error) {
	run, err := s.Fleet.Dispatch(ctx, b)
	if errors.Is(err, gh.ErrDispatchRejected) && !b.DispatchRetried {
		return s.change(ctx, b.ID, func(cur *Box) error {
			if cur.RunID == 0 && !cur.DispatchRetried {
				cur.State = Closed
				cur.Reason = err.Error()
			}
			return nil
		})
	}
	if err != nil {
		return b, fmt.Errorf("dispatch outcome pending reconciliation for %s: %w", b.ID, err)
	}
	saved, err := s.change(ctx, b.ID, func(b *Box) error {
		if b.RunID != 0 && b.RunID != run {
			return errOtherRun
		}
		b.RunID = run
		return nil
	})
	if errors.Is(err, errOtherRun) {
		b.RunID = run
		b.Instance = ""
		b.DispatchRetried = false
		_, closeErr := s.Fleet.Close(ctx, b)
		if closeErr != nil {
			return Box{}, closeErr
		}
		return s.Store.Get(ctx, b.ID)
	}
	return saved, err
}

// Owned returns the reservation only to its original owner.
func (s *Service) Owned(ctx context.Context, owner, id string) (Box, error) {
	b, err := s.Store.Get(ctx, id)
	if err != nil {
		return Box{}, err
	}
	if owner == "" || owner != b.Owner {
		return Box{}, ErrMissing
	}
	return b, nil
}

func (s *Service) change(ctx context.Context, id string, edit func(*Box) error) (Box, error) {
	for range 16 {
		b, err := s.Store.Get(ctx, id)
		if err != nil {
			return Box{}, err
		}
		prev := b
		if err = edit(&b); err != nil {
			return Box{}, err
		}
		if b == prev {
			return b, nil
		}
		b.Version++
		err = s.Store.Put(ctx, b, prev.Version)
		if !errors.Is(err, ErrConflict) {
			return b, err
		}
	}
	return Box{}, ErrConflict
}

// Stop fences new operations before cleanup begins.
func (s *Service) Stop(ctx context.Context, id string) (Box, error) {
	return s.change(ctx, id, func(b *Box) error {
		if b.State != Closed {
			b.State = Stopping
		}
		return nil
	})
}

// Poll shares one reconciliation interval across MCP clients and orchestrator replicas.
func (s *Service) Poll(ctx context.Context, id string) (Box, error) {
	claimed := false
	b, err := s.change(ctx, id, func(cur *Box) error {
		now := s.Now().Unix()
		claimed = cur.State != Closed && (cur.State != cur.PollState || now >= cur.NextPoll)
		if claimed {
			cur.NextPoll = now + 30
			cur.PollState = cur.State
		}
		return nil
	})
	if err != nil || !claimed {
		return b, err
	}
	return s.Refresh(ctx, b)
}

// MarkEnqueued selects one publisher for each logical job after durable enqueue.
func (s *Service) MarkEnqueued(ctx context.Context, id string, job int64) (bool, error) {
	first := false
	_, err := s.change(ctx, id, func(b *Box) error {
		first = b.EnqueuedJob == 0
		if first {
			b.EnqueuedJob = job
		}
		return nil
	})
	return first, err
}

func (b Box) expired(now time.Time) bool {
	return now.Sub(time.Unix(b.Created, 0)) >= Lifetime || (b.State == Ready && b.ActiveOp == "" && now.Sub(time.Unix(b.Activity, 0)) >= Idle)
}

// Refresh reconciles a reservation without replacing its assigned VM.
func (s *Service) Refresh(ctx context.Context, b Box) (Box, error) {
	if b.State == Closed {
		return b, nil
	}
	if b.State == Stopping {
		ended, err := s.Fleet.Close(ctx, b)
		if err != nil || !ended {
			return b, err
		}
		return s.change(ctx, b.ID, func(cur *Box) error {
			if cur.Version != b.Version {
				return ErrConflict
			}
			cur.State = Closed
			cur.ActiveOp = ""
			return nil
		})
	}
	now := s.Now()
	if b.expired(now) {
		return s.change(ctx, b.ID, func(cur *Box) error {
			if cur.Version != b.Version {
				return ErrConflict
			}
			cur.State = Stopping
			cur.Reason = "expired"
			return nil
		})
	}
	view, err := s.Fleet.Observe(ctx, b)
	if err != nil && !view.InstanceChecked {
		return b, err
	}
	if view.RunID == 0 && b.RunID == 0 && b.State == Starting && now.Sub(time.Unix(b.DispatchAt, 0)) >= 2*time.Minute {
		claimed, claimErr := s.change(ctx, b.ID, func(cur *Box) error {
			if cur.Version != b.Version {
				return ErrConflict
			}
			cur.DispatchAt = now.Unix()
			cur.DispatchRetried = true
			return nil
		})
		if errors.Is(claimErr, ErrConflict) {
			return s.Store.Get(ctx, b.ID)
		}
		if claimErr != nil {
			return b, claimErr
		}
		return s.dispatch(ctx, claimed)
	}
	saved, saveErr := s.change(ctx, b.ID, func(cur *Box) error { return cur.observe(view, now) })
	return saved, errors.Join(err, saveErr)
}

func (b *Box) observe(view Observation, now time.Time) error {
	if b.State == Stopping || b.State == Closed {
		return nil
	}
	if view.RunID > 0 {
		if b.RunID != 0 && b.RunID != view.RunID {
			return ErrConflict
		}
		b.RunID = view.RunID
	}
	if view.Instance != "" {
		if b.Instance != "" && b.Instance != view.Instance {
			b.State = Stopping
			b.Reason = "instance binding changed"
			return nil
		}
		b.Instance = view.Instance
	}
	if view.InstanceChecked {
		if !view.InstanceMissing {
			b.MissingSince = 0
		} else if b.MissingSince == 0 {
			b.MissingSince = now.Unix()
		} else if !view.Done && now.Sub(time.Unix(b.MissingSince, 0)) >= 3*time.Minute {
			view.Done = true
			view.Reason = "bound instance no longer exists"
		}
	}
	if view.Done {
		b.State = Stopping
		b.Reason = view.Reason
		if b.Reason == "" {
			b.Reason = "workflow completed"
		}
	} else if view.Ready && b.Instance != "" && b.State == Starting {
		b.State = Ready
		b.Activity = now.Unix()
	}
	return nil
}

// CanProvision fences delayed queue deliveries and records an in-flight provisioning attempt.
func (s *Service) CanProvision(ctx context.Context, id, repo string, run int64, retry int) (bool, error) {
	allowed := false
	_, err := s.change(ctx, id, func(b *Box) error {
		allowed = b.State == Starting && b.Instance == "" && b.RunID == run && b.Repo == repo && s.Now().Unix() < b.Created+int64(Lifetime.Seconds())
		if allowed && retry > 0 {
			b.State = Stopping
			b.Reason = "runner bootstrap failed; launch a new TestBox"
			allowed = false
		}
		if allowed {
			b.ProvisionAt = s.Now().Unix()
		}
		return nil
	})
	if errors.Is(err, ErrMissing) {
		return false, nil
	}
	return allowed, err
}
