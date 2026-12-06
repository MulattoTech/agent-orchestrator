package campaign

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ErrFleetNotDelivered is only returned when the send was never attempted.
var ErrFleetNotDelivered = errors.New("fleet release was not delivered")

type FleetDemand struct {
	Leader                                                                           string
	LeaderReady                                                                      bool
	Registered, Working, Idle, Blocked, Exited, OpenIssues, OpenPRs, ModelViolations int
	UncoveredIssues                                                                  []int
	RecoveryCandidates                                                               []string
	NativeGoals, NativeActive, NativeBlocked, NativeMissing                          int
	FailedPRs, ReviewPRs                                                             []string
}
type FleetScaling struct {
	Mode               string    `json:"mode"`
	ObservedAt         time.Time `json:"observed_at"`
	Leader             string    `json:"leader"`
	Registered         int       `json:"registered"`
	Working            int       `json:"working"`
	Idle               int       `json:"idle"`
	Blocked            int       `json:"blocked"`
	Exited             int       `json:"exited"`
	OpenIssues         int       `json:"open_issues"`
	OpenPRs            int       `json:"open_prs"`
	Uncovered          int       `json:"uncovered"`
	FailedCI           int       `json:"failed_ci"`
	AwaitingReview     int       `json:"awaiting_review"`
	ModelViolations    int       `json:"model_violations"`
	NativeGoals        int       `json:"native_goals"`
	NativeActive       int       `json:"native_active"`
	NativeBlocked      int       `json:"native_blocked"`
	NativeMissing      int       `json:"native_missing"`
	RecoveryCandidates int       `json:"recovery_candidates"`

	Target         int       `json:"target"`
	Gap            int       `json:"gap"`
	DemandKey      string    `json:"demand_key"`
	ApprovedKey    string    `json:"approved_key,omitempty"`
	ReleasedKeys   []string  `json:"released_keys,omitempty"`
	LastReleaseKey string    `json:"last_release_key"`
	LastReleaseAt  time.Time `json:"last_release_at"`
	LastRelease    string    `json:"last_release"`
	Error          string    `json:"error"`
}
type FleetRuntime interface {
	ObserveFleet(context.Context) (FleetDemand, error)
	ReleaseFleet(context.Context, FleetDemand, string) error
}

func (s *Service) SetFleetMode(ctx context.Context, project, mode string) (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.plan.AdoptExisting || project != s.plan.ProjectID {
		return Status{}, errors.New("adopted campaign required")
	}
	if mode != "automatic" && mode != "approval" && mode != "off" {
		return Status{}, errors.New("invalid fleet scaling mode")
	}
	if _, ok := s.runtime.(FleetRuntime); !ok {
		return Status{}, errors.New("project-wide fleet runtime unavailable")
	}
	s.status.Fleet.Mode = mode
	if mode == "off" {
		s.status.Fleet.ApprovedKey = ""
	}
	s.status.Revision++
	s.status.UpdatedAt = s.clock().UTC()
	if err := s.persistLocked(); err != nil {
		return Status{}, err
	}
	return cloneStatus(s.status), nil
}
func (s *Service) ReleaseFleet(ctx context.Context, project string) (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.plan.AdoptExisting || project != s.plan.ProjectID || s.status.Mode != Running || s.pauseIntent.Load() {
		return Status{}, errors.New("running adopted campaign required")
	}
	if err := s.fleetTickLocked(ctx, true); err != nil {
		return Status{}, err
	}
	return cloneStatus(s.status), nil
}
func (s *Service) fleetTickLocked(ctx context.Context, manual bool) error {
	rt, ok := s.runtime.(FleetRuntime)
	if !ok {
		return nil
	}
	f := &s.status.Fleet
	now := s.clock().UTC()
	if f.Mode == "" {
		f.Mode = "approval"
	}
	if !manual && !f.ObservedAt.IsZero() && now.Sub(f.ObservedAt) < time.Minute {
		return nil
	}
	if s.status.Mode != Running || s.pauseIntent.Load() {
		return nil
	}
	probe, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	d, err := rt.ObserveFleet(probe)
	f.ObservedAt = now
	if err != nil {
		f.Error = err.Error()
		return s.persistLocked()
	}
	f.Error = ""
	f.Leader = d.Leader
	f.Registered = d.Registered
	f.Working = d.Working
	f.Idle = d.Idle
	f.Blocked = d.Blocked
	f.Exited = d.Exited
	f.OpenIssues = d.OpenIssues
	f.OpenPRs = d.OpenPRs
	f.Uncovered = len(d.UncoveredIssues)
	f.FailedCI = len(d.FailedPRs)
	f.AwaitingReview = len(d.ReviewPRs)
	f.ModelViolations = d.ModelViolations
	f.NativeGoals = d.NativeGoals
	f.NativeActive = d.NativeActive
	f.NativeBlocked = d.NativeBlocked
	f.NativeMissing = d.NativeMissing
	f.RecoveryCandidates = len(d.RecoveryCandidates)
	f.Gap = f.Uncovered + f.FailedCI + f.AwaitingReview
	f.Target = f.Working + f.Gap
	if !s.status.LimitsUnrestricted && f.Target > s.plan.MaxConcurrentWorkers {
		f.Target = s.plan.MaxConcurrentWorkers
		if f.Target < f.Working {
			f.Target = f.Working
		}
		f.Gap = f.Target - f.Working
	}
	raw, _ := json.Marshal([]any{d.Leader, d.UncoveredIssues, d.FailedPRs, d.ReviewPRs, d.RecoveryCandidates})
	digest := sha256.Sum256(raw)
	f.DemandKey = hex.EncodeToString(digest[:])
	// A pre-v2 specific busy refusal came from the runtime before the send.
	// Do not treat that exact legacy receipt as delivered.
	if f.LastRelease == "Delivery uncertain or refused: Hydrogen leader changed or is not idle; do not blindly retry" {
		f.LastReleaseKey = ""
		f.LastRelease = "Previous release was held before delivery; eligible to retry."
	}
	// Preserve historical delivery fingerprints. Ambiguous sends are also
	// fenced; only a definitely unsent operation may remove its fingerprint.
	if f.LastReleaseKey != "" && !containsFleetKey(f.ReleasedKeys, f.LastReleaseKey) {
		f.ReleasedKeys = append(f.ReleasedKeys, f.LastReleaseKey)
	}
	if manual && f.Mode != "off" {
		f.ApprovedKey = f.DemandKey
	}
	if !manual && f.Mode != "automatic" && !(f.Mode == "approval" && f.ApprovedKey == f.DemandKey) {
		return s.persistLocked()
	}
	if manual && f.Mode == "off" {
		return errors.New("enable automatic or approval scaling first")
	}
	if f.Gap == 0 && f.RecoveryCandidates == 0 {
		f.LastRelease = "No uncovered demand to release."
		return s.persistLocked()
	}
	if d.ModelViolations > 0 {
		f.Error = "Non-Luna worker model detected; release held."
		return s.persistLocked()
	}
	if !d.LeaderReady {
		f.Error = "Hydrogen orchestrator is busy or unavailable; release held until idle."
		return s.persistLocked()
	}
	if containsFleetKey(f.ReleasedKeys, f.DemandKey) {
		f.Error = "This demand batch was already released; awaiting changed demand or operator review."
		return s.persistLocked()
	}
	if ad, ok := s.runtime.(AdoptionRuntime); ok {
		if e := ad.AuthorizeAdoption(probe); e != nil {
			f.Error = e.Error()
			return s.persistLocked()
		}
	} else {
		return errors.New("admission policy unavailable")
	}
	previousKey := f.LastReleaseKey
	f.LastReleaseKey = f.DemandKey
	f.ReleasedKeys = append(f.ReleasedKeys, f.DemandKey)
	f.LastReleaseAt = now
	f.LastRelease = "Release intent persisted; delivery not yet confirmed."
	if err = s.persistLocked(); err != nil {
		return err
	}
	if s.pauseIntent.Load() {
		err = ErrFleetNotDelivered
	} else {
		err = rt.ReleaseFleet(probe, d, f.DemandKey)
	}
	if errors.Is(err, ErrFleetNotDelivered) {
		f.LastReleaseKey = previousKey
		f.ReleasedKeys = f.ReleasedKeys[:len(f.ReleasedKeys)-1]
		f.LastRelease = fmt.Sprintf("Held before send: %v; eligible for retry when ready.", err)
	} else if err != nil {
		f.ApprovedKey = ""
		f.LastRelease = fmt.Sprintf("Delivery uncertain or refused: %v; do not blindly retry", err)
	} else {
		f.ApprovedKey = ""
		f.LastRelease = "Delivered to Hydrogen; provisioning awaits independent fleet observation."
	}
	s.status.Revision++
	s.status.UpdatedAt = now
	return s.persistLocked()
}

func containsFleetKey(keys []string, key string) bool {
	for _, k := range keys {
		if k == key {
			return true
		}
	}
	return false
}
