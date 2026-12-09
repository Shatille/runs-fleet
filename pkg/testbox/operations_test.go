package testbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Shavakan/runs-fleet/internal/testboxguest"
)

type fakeOps struct {
	req                    testboxguest.Request
	out                    *testboxguest.Result
	prepareErr, deliverErr error
	delivered              int
}

func (f *fakeOps) Prepare(_ context.Context, _ Box, r testboxguest.Request) error {
	f.req = r
	return f.prepareErr
}
func (f *fakeOps) Deliver(context.Context, Box, string) error {
	f.delivered++
	return f.deliverErr
}

func (f *fakeOps) Result(context.Context, Box, string) (*testboxguest.Result, error) {
	return f.out, nil
}

func TestOperations(t *testing.T) {
	ctx := context.Background()
	b := Box{ID: "box", Owner: "a", State: Ready, Instance: "i-1", Version: 1, Activity: time.Now().Unix(), Created: time.Now().Unix()}
	s := Service{Store: &memoryStore{boxes: map[string]Box{"box": b}}, Now: time.Now}
	ops := &fakeOps{}
	r := testboxguest.Request{ID: "build", Kind: "run", Command: "make test"}
	if err := s.Submit(ctx, ops, b, r); err != nil {
		t.Fatal(err)
	}
	if ops.req != r {
		t.Fatal(ops.req)
	}
	r.ID = "other"
	if err := s.Submit(ctx, ops, b, r); err == nil {
		t.Fatal("concurrent mutation")
	}
	r.Kind = "host_stats"
	if err := s.Submit(ctx, ops, b, r); err != nil {
		t.Fatal(err)
	}
	ops.out = &testboxguest.Result{Code: 3}
	res, err := s.Result(ctx, ops, b, "build")
	if err != nil || res.Code != 3 {
		t.Fatal(res, err)
	}
	b, _ = s.Owned(ctx, "a", b.ID)
	if b.ActiveOp != "" {
		t.Fatal(b)
	}
}

func TestRecoverInterruptedSubmission(t *testing.T) {
	b := Box{ID: "box", State: Ready, Version: 1, Activity: time.Now().Unix(), Created: time.Now().Unix()}
	store := &memoryStore{boxes: map[string]Box{"box": b}}
	s := Service{Store: store, Fleet: &fakeFleet{}, Now: time.Now}
	op := testboxguest.Request{ID: "test", Kind: "run", Command: "true"}
	ops := &fakeOps{prepareErr: errors.New("object store unavailable")}
	if s.Submit(t.Context(), ops, b, op) == nil {
		t.Fatal("expected staging error")
	}
	cur, _ := store.Get(t.Context(), b.ID)
	if cur.ActiveOp != "" {
		t.Fatal("staging failure stranded workspace")
	}
	ops.prepareErr = nil
	ops.deliverErr = errors.New("SSM unavailable")
	if s.Submit(t.Context(), ops, b, op) == nil {
		t.Fatal("expected delivery error")
	}
	ops.deliverErr = nil
	if err := s.Sweep(t.Context(), ops); err != nil || ops.delivered != 2 {
		t.Fatal("delivery was not recovered", err, ops.delivered)
	}
}

func TestIdleBoxRejectsNewWork(t *testing.T) {
	now := time.Now()
	b := Box{ID: "box", State: Ready, Created: now.Add(-Idle).Unix(), Activity: now.Add(-Idle).Unix()}
	s := Service{Store: &memoryStore{boxes: map[string]Box{"box": b}}, Now: func() time.Time { return now }}
	if err := s.Submit(t.Context(), &fakeOps{}, b, testboxguest.Request{ID: "late", Kind: "host_stats"}); err == nil {
		t.Fatal("revived expired box")
	}
}
