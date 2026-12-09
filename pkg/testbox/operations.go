package testbox

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"

	"github.com/Shavakan/runs-fleet/internal/testboxguest"
)

// Operations delivers immutable commands and retrieves their bounded results.
type Operations interface {
	Prepare(context.Context, Box, testboxguest.Request) error
	Deliver(context.Context, Box, string) error
	Result(context.Context, Box, string) (*testboxguest.Result, error)
}

var validOperation = regexp.MustCompile("^[A-Za-z0-9_-]{1,80}$")

// Submit reserves the workspace before sending a mutation to the guest.
func (s *Service) Submit(ctx context.Context, ops Operations, b Box, r testboxguest.Request) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if len(data) > testboxguest.MaxRequest || !validOperation.MatchString(r.ID) {
		return errors.New("invalid operation ID or payload size")
	}
	exclusive := false
	switch r.Kind {
	case "run":
		if r.Command == "" {
			return errors.New("empty command")
		}
		exclusive = true
	case "sync":
		if r.Base == "" {
			return errors.New("missing base commit")
		}
		exclusive = true
	case "cancel":
		if !validOperation.MatchString(r.Target) {
			return errors.New("invalid target")
		}
	case "host_stats":
	default:
		return errors.New("invalid operation")
	}
	admit := func(cur *Box) error {
		if cur.State != Ready || cur.expired(s.Now()) {
			return errors.New("testbox is not ready")
		}
		if exclusive {
			if cur.ActiveOp != "" && cur.ActiveOp != r.ID {
				return errors.New("workspace has an active operation")
			}
			cur.ActiveOp = r.ID
		}
		cur.Activity = s.Now().Unix()
		return nil
	}
	if err = admit(&b); err != nil {
		return err
	}
	if err = ops.Prepare(ctx, b, r); err != nil {
		return err
	}
	b, err = s.change(ctx, b.ID, admit)
	if err != nil {
		return err
	}
	return ops.Deliver(ctx, b, r.ID)
}

// Result releases the active workspace reservation when execution has finished.
func (s *Service) Result(ctx context.Context, ops Operations, b Box, id string) (*testboxguest.Result, error) {
	if !validOperation.MatchString(id) {
		return nil, errors.New("invalid operation ID")
	}
	b, err := s.Store.Get(ctx, b.ID)
	if err != nil {
		return nil, err
	}
	r, err := ops.Result(ctx, b, id)
	if err == nil && r == nil && b.ActiveOp == id && b.State == Ready && s.Now().Unix() < b.Created+int64(Lifetime.Seconds()) {
		return nil, ops.Deliver(ctx, b, id)
	}
	if err != nil || r == nil {
		return r, err
	}
	_, err = s.change(ctx, b.ID, func(cur *Box) error {
		if cur.ActiveOp == id {
			cur.ActiveOp = ""
			cur.Activity = s.Now().Unix()
		}
		return nil
	})
	return r, err
}

// Sweep reconciles active reservations and releases completed operations across replicas.
func (s *Service) Sweep(ctx context.Context, ops Operations) error {
	return s.Store.Active(ctx, func(b Box) error {
		var resultErr error
		if b.State == Ready && b.ActiveOp != "" {
			_, resultErr = s.Result(ctx, ops, b, b.ActiveOp)
		}
		_, err := s.Poll(ctx, b.ID)
		if errors.Is(err, ErrConflict) {
			err = nil
		}
		return errors.Join(err, resultErr)
	})
}
