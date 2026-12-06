package campaign

import (
	"context"
	"errors"
	"fmt"
	"time"
)

type blockedRecoveryRuntime interface {
	AttemptBlockedRecovery(context.Context, Binding) error
}

func (s *Service) AttemptBlockedRecovery(ctx context.Context, project, worker string) (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.plan.AdoptExisting || project != s.plan.ProjectID || s.status.Mode != Running || s.pauseIntent.Load() {
		return Status{}, errors.New("running adopted campaign required")
	}
	rt, ok := s.runtime.(blockedRecoveryRuntime)
	if !ok {
		return Status{}, errors.New("guarded blocked recovery unavailable")
	}
	ad, ok := s.runtime.(AdoptionRuntime)
	if !ok {
		return Status{}, errors.New("adoption policy unavailable")
	}
	for i := range s.status.Workers {
		w := &s.status.Workers[i]
		if w.WorkerID != worker {
			continue
		}
		if w.State != Blocked {
			return Status{}, errors.New("worker is not blocked; refresh first")
		}
		if w.AdoptionGoalID == "" {
			return Status{}, errors.New("original goal UUID required")
		}
		attempt, cancel := context.WithTimeout(ctx, 45*time.Second)
		err := ad.AuthorizeAdoption(attempt)
		if err == nil {
			err = rt.AttemptBlockedRecovery(attempt, w.Binding)
		}
		cancel()
		if err != nil {
			w.LastRecovery = "Held: " + err.Error()
		} else {
			w.LastRecovery = "Recovery accepted; original native goal preserved. Awaiting live worker observation."
		}
		// Never fabricate a working state. Observe independently.
		if o, e := ad.ObserveExisting(ctx, w.Binding); e == nil && o.SessionID == w.SessionID && o.ThreadID == w.ThreadID && o.IssueID == w.IssueID {
			w.State = o.State
			w.Detail = o.Detail
			w.LastError = ""
		}
		s.status.Shortfall = calculateShortfall(s.status, s.plan.MinActiveWorkers)
		s.status.Revision++
		s.status.UpdatedAt = s.clock().UTC()
		if e := s.persistLocked(); e != nil {
			return Status{}, fmt.Errorf("recovery result persistence failed; inspect before retry: %w", e)
		}
		return cloneStatus(s.status), nil
	}
	return Status{}, errors.New("worker is not in the adopted campaign")
}
