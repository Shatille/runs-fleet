package testbox

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gh "github.com/Shavakan/runs-fleet/pkg/github"
)

type memoryStore struct {
	mu    sync.Mutex
	boxes map[string]Box
}

func (m *memoryStore) Get(_ context.Context, id string) (Box, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.boxes[id]
	if !ok {
		return Box{}, ErrMissing
	}
	return b, nil
}

func (m *memoryStore) Put(_ context.Context, b Box, previous int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.boxes[b.ID].Version != previous {
		return ErrConflict
	}
	m.boxes[b.ID] = b
	return nil
}

func (m *memoryStore) Active(_ context.Context, visit func(Box) error) error {
	m.mu.Lock()
	var boxes []Box
	for _, b := range m.boxes {
		if b.State != Closed {
			boxes = append(boxes, b)
		}
	}
	m.mu.Unlock()
	for _, b := range boxes {
		if err := visit(b); err != nil {
			return err
		}
	}
	return nil
}

type fakeFleet struct {
	observations atomic.Int64
	dispatchErr  error
	launches     atomic.Int64
	view         Observation
	ended        bool
}

func (f *fakeFleet) Dispatch(context.Context, Box) (int64, error) {
	f.launches.Add(1)
	return 123, f.dispatchErr
}
func (f *fakeFleet) Observe(context.Context, Box) (Observation, error) {
	f.observations.Add(1)
	return f.view, nil
}
func (f *fakeFleet) Close(context.Context, Box) (bool, error) { return f.ended, nil }

func TestLifecycle(t *testing.T) {
	ctx := context.Background()
	storage := &memoryStore{boxes: map[string]Box{}}
	fleet := &fakeFleet{}
	s := Service{Store: storage, Fleet: fleet, Now: time.Now}
	var group sync.WaitGroup
	for range 10 {
		group.Go(func() {
			if _, err := s.Launch(ctx, "alice", "org/repo", "task"); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	if fleet.launches.Load() != 1 {
		t.Fatal("duplicate dispatch")
	}
	b, err := s.Launch(ctx, "alice", "org/repo", "task")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Owned(ctx, "bob", b.ID); !errors.Is(err, ErrMissing) {
		t.Fatal("cross-owner access", err)
	}
	fleet.view = Observation{RunID: 123, Instance: "i-first", Ready: true}
	b, err = s.Refresh(ctx, b)
	if err != nil || b.State != Ready || b.Instance != "i-first" {
		t.Fatal(b, err)
	}
	fleet.view.Instance = "i-second"
	b, err = s.Refresh(ctx, b)
	if err != nil || b.State != Stopping || b.Instance != "i-first" {
		t.Fatal("binding replaced", b, err)
	}
	b, err = s.Refresh(ctx, b)
	if err != nil || b.State != Stopping {
		t.Fatal("closed before termination", b, err)
	}
	fleet.ended = true
	b, err = s.Refresh(ctx, b)
	if err != nil || b.State != Closed {
		t.Fatal(b, err)
	}
}

func TestRecoverBeforeDispatch(t *testing.T) {
	clock := time.Now()
	ctx := context.Background()
	m := &memoryStore{boxes: map[string]Box{}}
	f := &fakeFleet{}
	s := Service{Store: m, Fleet: f, Now: func() time.Time { return clock }}
	b := Box{ID: "reserved", Version: 1, State: Starting, Created: clock.Add(-5 * time.Minute).Unix()}
	if err := m.Put(ctx, b, 0); err != nil {
		t.Fatal(err)
	}
	b, err := s.Refresh(ctx, b)
	if err != nil || f.launches.Load() != 1 || b.RunID != 123 {
		t.Fatal(b, err)
	}
}

func TestInterruptedDispatchIsAdopted(t *testing.T) {
	now := time.Now()
	m := &memoryStore{boxes: map[string]Box{}}
	b := Box{ID: "reserved", Version: 1, State: Starting, Created: now.Unix()}
	if err := m.Put(t.Context(), b, 0); err != nil {
		t.Fatal(err)
	}
	f := &fakeFleet{view: Observation{RunID: 12}}
	s := Service{Store: m, Fleet: f, Now: time.Now}
	got, err := s.Refresh(t.Context(), b)
	if err != nil || got.RunID != 12 || f.launches.Load() != 0 {
		t.Fatal(got, err)
	}
}

func TestCanProvisionOnlyBoundStartingRun(t *testing.T) {
	ctx := t.Context()
	clock := time.Now()
	b := Box{ID: "box", Repo: "org/r", RunID: 5, Created: clock.Unix(), State: Starting, Version: 1}
	store := &memoryStore{boxes: map[string]Box{"box": b}}
	s := Service{Store: store, Now: func() time.Time { return clock }}
	for _, tc := range []struct {
		repo string
		run  int64
		want bool
	}{{"org/r", 5, true}, {"wrong/r", 5, false}, {"org/r", 3, false}} {
		ok, err := s.CanProvision(ctx, "box", tc.repo, tc.run, 0)
		if err != nil || ok != tc.want {
			t.Fatal(ok, err)
		}
	}
	if ok, err := s.CanProvision(ctx, "box", "org/r", 5, 1); err != nil || ok {
		t.Fatal("replacement admitted", ok, err)
	}
	cur, _ := store.Get(ctx, "box")
	if cur.State != Stopping {
		t.Fatal(cur)
	}
	if _, err := s.Stop(ctx, "box"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.CanProvision(ctx, "box", "org/r", 5, 0); err != nil || ok {
		t.Fatal(ok, err)
	}
}

func TestDeploymentScopedLaunch(t *testing.T) {
	store := &memoryStore{boxes: map[string]Box{}}
	s := Service{Store: store, Fleet: &fakeFleet{}, Now: time.Now, Resource: "one"}
	first, err := s.Launch(t.Context(), "owner", "org/r", "key")
	if err != nil {
		t.Fatal(err)
	}
	s.Resource = "two"
	second, err := s.Launch(t.Context(), "owner", "org/r", "key")
	if err != nil || first.ID == second.ID {
		t.Fatal("deployment collision", err)
	}
}

func TestDefinitiveDispatchRejectionClosesBox(t *testing.T) {
	store := &memoryStore{boxes: map[string]Box{}}
	s := Service{Store: store, Fleet: &fakeFleet{dispatchErr: gh.ErrDispatchRejected}, Now: time.Now}
	b, err := s.Launch(t.Context(), "owner", "org/r", "key")
	if err != nil || b.State != Closed || b.Reason == "" {
		t.Fatal(b, err)
	}
	if err = store.Active(t.Context(), func(Box) error { return errors.New("rejected box still active") }); err != nil {
		t.Fatal(err)
	}
}

func TestReplicasSharePollAndMetricClaims(t *testing.T) {
	now := time.Now()
	f := &fakeFleet{}
	store := &memoryStore{boxes: map[string]Box{}}
	s := Service{Store: store, Fleet: f, Now: func() time.Time { return now }}
	b, err := s.Launch(t.Context(), "owner", "org/r", "key")
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	var publishers atomic.Int64
	for range 10 {
		group.Go(func() {
			replica := s
			if _, e := replica.Poll(t.Context(), b.ID); e != nil {
				t.Error(e)
			}
			first, e := replica.MarkEnqueued(t.Context(), b.ID, 123)
			if e != nil {
				t.Error(e)
			}
			if first {
				publishers.Add(1)
			}
		})
	}
	group.Wait()
	if publishers.Load() != 1 || f.observations.Load() != 1 {
		t.Fatal(publishers.Load(), f.observations.Load())
	}
	now = now.Add(30 * time.Second)
	if _, err = s.Poll(t.Context(), b.ID); err != nil || f.observations.Load() != 2 {
		t.Fatal(err, f.observations.Load())
	}
}

func TestHardExpiryWithActiveOperation(t *testing.T) {
	now := time.Now()
	b := Box{ID: "box", Version: 1, State: Ready, Instance: "i-first", Created: now.Add(-Lifetime).Unix(), Activity: now.Unix(), ActiveOp: "running"}
	store := &memoryStore{boxes: map[string]Box{b.ID: b}}
	f := &fakeFleet{ended: true}
	s := Service{Store: store, Fleet: f, Now: func() time.Time { return now }}
	for _, state := range []string{Stopping, Closed} {
		if err := s.Sweep(t.Context(), &fakeOps{}); err != nil {
			t.Fatal(err)
		}
		got, err := store.Get(t.Context(), b.ID)
		if err != nil || got.State != state || got.Reason != "expired" || got.Instance != b.Instance {
			t.Fatal(got, err)
		}
	}
}

func TestTransientlyMissingInstance(t *testing.T) {
	now := time.Now()
	for _, state := range []string{Starting, Ready} {
		b := Box{State: state, Instance: "i-1"}
		missing := Observation{Instance: "i-1", InstanceMissing: true, InstanceChecked: true}
		present := Observation{Instance: "i-1", InstanceChecked: true}
		for _, sample := range []struct {
			after time.Duration
			view  Observation
			want  string
		}{
			{0, missing, state}, {30 * time.Second, present, state}, {3 * time.Minute, missing, state}, {4 * time.Minute, missing, state}, {6 * time.Minute, missing, Stopping},
		} {
			if err := b.observe(sample.view, now.Add(sample.after)); err != nil || b.State != sample.want {
				t.Fatalf("after %v: %+v, %v", sample.after, b, err)
			}
		}
	}
}
