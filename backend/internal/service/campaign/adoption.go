package campaign

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Adopted fleets retain existing ownership. Only witnessed active goals can recover their original native controller.
type AdoptedThreadRecovery interface {
	RecoverExisting(context.Context, Binding) error
}
type AdoptionRuntime interface {
	AuthorizeAdoption(context.Context) error
	ObserveExisting(context.Context, Binding) (Observation, error)
	ActiveExistingWorkers(context.Context) (int, error)
	NudgeExisting(context.Context, Binding, string, int) (NudgeResult, error)
}

func validateAdoptionPlan(p *Plan) error {
	if strings.TrimSpace(p.ProjectID) == "" || strings.TrimSpace(p.CampaignID) == "" {
		return errors.New("adoption identity required")
	}
	if p.MaxConcurrentWorkers < 1 || p.MaxConcurrentWorkers > 8 || p.PoolLimit < 1 || p.PoolLimit > 40 || len(p.Workers) > p.PoolLimit || len(p.Workers) == 0 || p.MinActiveWorkers < 1 || p.MinActiveWorkers > p.MaxConcurrentWorkers {
		return errors.New("invalid adoption capacity")
	}
	if len(p.ReadinessAlternatives) != 0 {
		return errors.New("legacy acceptance alternatives not supported in adoption")
	}
	issues := map[string]bool{}
	workers := map[string]bool{}
	sessions := map[string]bool{}
	threads := map[string]bool{}
	for _, i := range p.Issues {
		if i.ID == "" || issues[i.ID] || i.JourneyAcceptanceIssue || i.ConnectedAccepted || strings.TrimSpace(i.Objective) == "" {
			return errors.New("invalid adopted issue")
		}
		issues[i.ID] = true
	}
	for _, w := range p.Workers {
		if w.WorkerID == "" || w.SessionID == "" || w.ThreadID == "" || workers[w.WorkerID] || sessions[w.SessionID] || threads[w.ThreadID] || w.Role != "existing" || !issues[w.IssueID] || strings.TrimSpace(w.AdoptionObjective) == "" || w.DispatchToken != "" || w.DispatchConfirmed {
			return fmt.Errorf("invalid adopted worker %q", w.WorkerID)
		}
		workers[w.WorkerID] = true
		sessions[w.SessionID] = true
		threads[w.ThreadID] = true
	}
	return nil
}
func (s *Service) adoptionTickLocked(ctx context.Context, manual bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.status.Mode != Running || s.pauseIntent.Load() {
		if manual {
			return 0, errors.New("start the adopted campaign before nudging")
		}
		return 0, nil
	}
	rt, ok := s.runtime.(AdoptionRuntime)
	if !ok {
		return 0, errors.New("existing-fleet runtime unavailable")
	}
	if err := s.fleetTickLocked(ctx, false); err != nil {
		return 0, err
	}
	if err := rt.AuthorizeAdoption(ctx); err != nil {
		return 0, fmt.Errorf("adoption policy hold: %w", err)
	}
	if err := s.refreshLimitsLocked(ctx); err != nil {
		return 0, err
	}
	limit := s.plan.MaxConcurrentWorkers
	if s.status.LimitsUnrestricted {
		limit = 0
	}
	prior := cloneStatus(s.status)
	ops := 0
	due := manual || (s.status.NudgeIntervalMinutes > 0 && (s.status.LastNudgeAt.IsZero() || s.clock().Sub(s.status.LastNudgeAt) >= time.Duration(s.status.NudgeIntervalMinutes)*time.Minute))
	report := NudgeReport{At: s.clock().UTC(), Results: []NudgeOutcome{}}
	for i := range s.status.Workers {
		if ctx.Err() != nil || s.pauseIntent.Load() {
			break
		}
		w := &s.status.Workers[i]
		o, e := rt.ObserveExisting(ctx, w.Binding)
		if e != nil && o.RecoveryEligible && due && !s.pauseIntent.Load() && w.AdoptionGoalID != "" {
			if recovery, ok := s.runtime.(AdoptedThreadRecovery); ok {
				attempt, cancel := context.WithTimeout(ctx, 60*time.Second)
				recoverErr := recovery.RecoverExisting(attempt, w.Binding)
				cancel()
				if recoverErr == nil {
					o, e = rt.ObserveExisting(ctx, w.Binding)
				} else {
					e = recoverErr
				}
			}
		}
		ops++
		out := NudgeOutcome{WorkerID: w.WorkerID, IssueID: w.IssueID, Role: w.Role, SessionID: w.SessionID, ThreadID: w.ThreadID}
		if e != nil || o.SessionID != w.SessionID || o.ThreadID != w.ThreadID || o.IssueID != w.IssueID {
			w.State = Blocked
			w.Detail = "existing session/thread/issue not verified"
			if e != nil && (due || w.LastError == "") {
				w.LastError = e.Error()
			}
			if due {
				out.Unavailable = true
				out.Detail = w.Detail
				if w.LastError != "" {
					out.Detail += ": " + w.LastError
				}
				report.Unavailable++
				report.Results = append(report.Results, out)
			}
			continue
		}
		w.State = o.State
		w.Detail = o.Detail
		w.LastError = ""
		if !due {
			continue
		}
		if o.AdoptedGoalID != "" && o.AdoptedGoalStatus != "active" {
			out.GoalID = o.AdoptedGoalID
			out.State = o.AdoptedGoalStatus
			out.Preserved = true
			out.Detail = o.Detail
			report.Preserved++
			report.Results = append(report.Results, out)
			continue
		}
		count, err := rt.ActiveExistingWorkers(ctx)
		pinnedActive := o.AdoptedGoalID != "" && o.AdoptedGoalStatus == "active"
		if (w.State != Working && !pinnedActive) || err != nil || (count < 1 && !pinnedActive) || (limit > 0 && count > limit) || s.pauseIntent.Load() {
			out.Unavailable = true
			out.Detail = "hold: worker not active or project capacity unavailable/exceeded"
			report.Unavailable++
			report.Results = append(report.Results, out)
			continue
		}
		result, err := rt.NudgeExisting(ctx, w.Binding, w.AdoptionObjective, limit)
		ops++
		if err != nil || result.State == "unavailable" || result.State == "error" {
			out.Unavailable = true
			report.Unavailable++
			if err != nil {
				out.Detail = err.Error()
			} else {
				out.Detail = result.Detail
			}
		} else {
			out.Changed = result.Changed
			out.Preserved = !result.Changed
			out.State = result.State
			out.Goal = result.Goal
			out.GoalID = result.GoalID
			out.Detail = result.Detail
			if out.Changed {
				report.Changed++
			} else {
				report.Preserved++
			}
		}
		report.Results = append(report.Results, out)
	}
	if due {
		if rt, ok := s.runtime.(interface {
			ReconcileFleetGoals(context.Context, map[string]bool) ([]NudgeOutcome, error)
		}); ok && !s.pauseIntent.Load() {
			excluded := map[string]bool{}
			for _, w := range s.status.Workers {
				excluded[w.SessionID] = true
			}
			outcomes, e := rt.ReconcileFleetGoals(ctx, excluded)
			if e != nil {
				s.status.Fleet.Error = "Full fleet goal reconciliation: " + e.Error()
			}
			for _, out := range outcomes {
				report.Results = append(report.Results, out)
				if out.Unavailable {
					report.Unavailable++
				} else if out.Preserved {
					report.Preserved++
				}
			}
		}
		s.status.LastNudgeAt = report.At
		s.status.LastNudgeReport = report
		s.status.Revision++
		s.status.UpdatedAt = s.clock().UTC()
	}
	s.status.Shortfall = calculateShortfall(s.status, s.plan.MinActiveWorkers)
	if err := s.persistLocked(); err != nil {
		s.status = prior
		return ops, err
	}
	return ops, ctx.Err()
}
