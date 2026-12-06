package campaign

import (
	"context"
	"errors"
)

type limitsRuntime interface {
	LimitsUnrestricted(context.Context) (bool, error)
	SetLimitsUnrestricted(context.Context, bool) error
}

func (s *Service) refreshLimitsLocked(ctx context.Context) error {
	if !s.plan.AdoptExisting {
		return nil
	}
	if rt, ok := s.runtime.(limitsRuntime); ok {
		v, e := rt.LimitsUnrestricted(ctx)
		if e != nil {
			return e
		}
		s.status.LimitsUnrestricted = v
	}
	return nil
}
func (s *Service) SetLimitsUnrestricted(ctx context.Context, project string, enable bool) (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.plan.AdoptExisting || s.plan.ProjectID != project {
		return Status{}, errors.New("local adopted campaign required")
	}
	rt, ok := s.runtime.(limitsRuntime)
	if !ok {
		return Status{}, errors.New("local limit control unavailable")
	}
	if e := rt.SetLimitsUnrestricted(ctx, enable); e != nil {
		return Status{}, e
	}
	if e := s.refreshLimitsLocked(ctx); e != nil {
		return Status{}, e
	}
	s.status.Revision++
	s.status.UpdatedAt = s.clock().UTC()
	if e := s.persistLocked(); e != nil {
		return Status{}, e
	}
	return cloneStatus(s.status), nil
}
