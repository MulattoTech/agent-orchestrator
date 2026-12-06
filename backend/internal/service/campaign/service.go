package campaign

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const maxProviderOperations = 128

var roleOrder = []string{"scope", "implementation", "test", "review"}

type Service struct {
	mu             sync.Mutex
	pauseIntent    atomic.Bool
	dir            string
	plan           Plan
	status         Status
	runtime        Runtime
	clock          func() time.Time
	lifetime       context.Context
	recovery       *controllerRecovery
	recoveryErrors map[string]error
}

func New(dataDir string, rt Runtime) (*Service, error) {
	return NewWithLifecycle(context.Background(), dataDir, rt)
}

func NewWithLifecycle(lifetime context.Context, dataDir string, rt Runtime) (*Service, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("campaign data directory is required")
	}
	base := filepath.Join(dataDir, "campaign")
	planBytes, err := os.ReadFile(filepath.Join(base, "plan.json"))
	if err != nil {
		return nil, fmt.Errorf("read campaign plan: %w", err)
	}
	var plan Plan
	if err := json.Unmarshal(planBytes, &plan); err != nil {
		return nil, fmt.Errorf("decode campaign plan: %w", err)
	}
	for i := range plan.Workers {
		if plan.Workers[i].ProjectID != "" && plan.Workers[i].ProjectID != plan.ProjectID || plan.Workers[i].CampaignID != "" && plan.Workers[i].CampaignID != plan.CampaignID {
			return nil, fmt.Errorf("worker %q binding belongs to a different project or campaign", plan.Workers[i].WorkerID)
		}
		plan.Workers[i].ProjectID = plan.ProjectID
		plan.Workers[i].CampaignID = plan.CampaignID
	}
	identifyLegacyJourney(&plan)
	if err := validateReadinessAlternatives(plan); err != nil {
		return nil, err
	}
	if err := validatePlan(&plan); err != nil {
		return nil, err
	}
	planDigest := sha256.Sum256(planBytes)
	planHash := hex.EncodeToString(planDigest[:])
	statusBytes, err := os.ReadFile(filepath.Join(base, "status.json"))
	if err == nil {
		var status Status
		if err := json.Unmarshal(statusBytes, &status); err != nil {
			return nil, fmt.Errorf("decode campaign status: %w", err)
		}
		if status.ProjectID != plan.ProjectID || status.CampaignID != plan.CampaignID {
			return nil, errors.New("campaign status does not match plan")
		}
		plan, err = applyPlanExtensions(plan, planHash, status.PlanExtensions)
		if err != nil {
			return nil, fmt.Errorf("apply retained campaign extensions: %w", err)
		}
		if err := validatePlan(&plan); err != nil {
			return nil, err
		}
		s := &Service{dir: base, plan: plan, status: status, runtime: rt, clock: time.Now, lifetime: lifetime}
		if err := reconcileStatus(&s.status, plan, planHash); err != nil {
			return nil, err
		}
		if err := s.finishStartup(); err != nil {
			return nil, err
		}
		return s, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read campaign status: %w", err)
	}
	s := &Service{dir: base, plan: plan, runtime: rt, clock: time.Now, lifetime: lifetime}
	s.status = initialStatus(plan)
	s.status.PlanSHA256 = planHash
	if err := s.finishStartup(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Service) finishStartup() error {
	s.assignReadyQuartets()
	// A process restart is never consent to resume dispatch. Keep all durable
	// assignments and tokens, but require a user action to start again.
	if s.status.Mode != Completed {
		s.status.Mode = Paused
	}
	for i := range s.status.Workers {
		if s.status.Workers[i].State == Working {
			s.status.Workers[i].State = Standby
			s.status.Workers[i].Detail = "awaiting provider confirmation after restart"
		}
	}
	s.status.Shortfall = calculateShortfall(s.status, s.plan.MinActiveWorkers)
	if err := s.persistLocked(); err != nil {
		return err
	}
	return nil
}

func (s *Service) View(ctx context.Context, projectID string) (Status, error) {
	if err := ctx.Err(); err != nil {
		return Status{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.plan.ProjectID {
		return Status{}, fmt.Errorf("campaign not found for project %q", projectID)
	}
	if err := s.refreshLimitsLocked(ctx); err != nil {
		return Status{}, err
	}
	return cloneStatus(s.status), nil
}

func (s *Service) Action(ctx context.Context, projectID, action string, minutes int) (Status, error) {
	if err := ctx.Err(); err != nil {
		return Status{}, err
	}
	if projectID != s.plan.ProjectID {
		return Status{}, fmt.Errorf("campaign not found for project %q", projectID)
	}
	action = strings.ToUpper(strings.TrimSpace(action))
	if action == "PAUSE" {
		s.pauseIntent.Store(true)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.plan.ProjectID {
		return Status{}, fmt.Errorf("campaign not found for project %q", projectID)
	}
	if s.plan.AdoptExisting && (action == "START" || action == "RESUME") {
		rt, ok := s.runtime.(AdoptionRuntime)
		if !ok {
			return Status{}, errors.New("existing-fleet runtime unavailable")
		}
		if err := rt.AuthorizeAdoption(ctx); err != nil {
			return Status{}, fmt.Errorf("adoption policy hold: %w", err)
		}
	}
	previous := cloneStatus(s.status)
	switch action {
	case "START":
		if s.pauseIntent.Load() {
			return Status{}, errors.New("a pause request is still being applied")
		}
		if s.status.Mode == Completed {
			return cloneStatus(s.status), nil
		}
		s.status.Mode = Running
		s.status.EverStarted = true
	case "RESUME":
		if s.pauseIntent.Load() {
			return Status{}, errors.New("a pause request is still being applied")
		}
		if s.status.Mode == Completed {
			return cloneStatus(s.status), nil
		}
		s.status.Mode = Running
		s.status.EverStarted = true
	case "PAUSE":
		s.status.Mode = Paused
	case "NUDGE_INTERVAL":
		if minutes != 0 && minutes != 5 && minutes != 10 && minutes != 15 {
			return Status{}, errors.New("nudge interval must be Off, 5, 10, or 15 minutes")
		}
		s.status.NudgeIntervalMinutes = minutes
	default:
		return Status{}, fmt.Errorf("unknown campaign action %q", action)
	}
	s.status.Revision++
	s.status.UpdatedAt = s.clock().UTC()
	if !s.plan.AdoptExisting && allAccepted(s.status.Issues, s.status.Steps, s.status.CampaignID, s.plan.ReadinessAlternatives) {
		s.status.Mode = Completed
	}
	if err := s.persistLocked(); err != nil {
		s.status = previous
		return Status{}, err
	}
	if action == "PAUSE" {
		s.cancelControllerRecoveryLocked()
		s.pauseIntent.Store(false)
	} else if !s.plan.AdoptExisting && previous.Mode == Paused && s.status.Mode == Running {
		s.startControllerRecoveryLocked()
	}
	return cloneStatus(s.status), nil
}

// Nudge fills missing native goals for currently assigned workers. The runtime
// receives the exact session/thread binding and remains responsible for
// preserving existing, paused, and completed provider goals.
func (s *Service) Nudge(ctx context.Context, projectID string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != s.plan.ProjectID {
		return 0, fmt.Errorf("campaign not found for project %q", projectID)
	}
	if s.runtime == nil {
		return 0, errors.New("campaign runtime is unavailable")
	}
	if s.plan.AdoptExisting {
		return s.adoptionTickLocked(ctx, true)
	}
	previous := cloneStatus(s.status)
	ops := 0
	report := NudgeReport{At: s.clock().UTC(), Results: []NudgeOutcome{}}
	for i := range s.status.Workers {
		w := &s.status.Workers[i]
		if w.IssueID == "" {
			continue
		}
		if ops >= maxProviderOperations {
			break
		}
		issue, ok := findIssue(s.status.Issues, w.IssueID)
		if !ok {
			continue
		}
		result, err := s.runtime.Nudge(ctx, w.Binding, s.roleObjective(issue, w.Role), s.status.Mode == Paused || w.State == Finished)
		ops++
		out := NudgeOutcome{WorkerID: w.WorkerID, IssueID: w.IssueID, Role: w.Role, SessionID: w.SessionID, ThreadID: w.ThreadID}
		if err != nil {
			w.LastError = err.Error()
			out.Unavailable = true
			out.Detail = err.Error()
			report.Unavailable++
		} else if strings.EqualFold(result.State, "unavailable") || strings.EqualFold(result.State, "error") {
			w.LastError = result.Detail
			out.Unavailable = true
			out.State = result.State
			out.Goal = result.Goal
			out.Detail = result.Detail
			report.Unavailable++
		} else {
			w.LastError = ""
			out.Changed = result.Changed
			out.Preserved = !result.Changed
			out.Goal = result.Goal
			out.State = result.State
			out.Detail = result.Detail
			if result.Changed {
				report.Changed++
			} else {
				report.Preserved++
			}
		}
		report.Results = append(report.Results, out)
	}
	s.status.LastNudgeReport = report
	s.status.LastNudgeAt = report.At
	if err := s.persistLocked(); err != nil {
		s.status = previous
		return ops, err
	}
	return ops, ctx.Err()
}

// RecordVerifiedIssueResult imports a root-verified local or connected receipt.
// It refuses provider/chat claims and stale assignments. LOCAL_ISSUE can finish
// scoped work but never promotes journey steps; only CONNECTED_RUN does that.
func (s *Service) RecordVerifiedIssueResult(ctx context.Context, projectID string, result VerifiedIssueResult) (Status, error) {
	if err := ctx.Err(); err != nil {
		return Status{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.plan.AdoptExisting {
		return Status{}, errors.New("existing-fleet adoption does not assert journey acceptance")
	}
	if projectID != s.plan.ProjectID || result.CampaignID != s.plan.CampaignID {
		return Status{}, errors.New("verified result belongs to a different project or campaign")
	}
	previous := cloneStatus(s.status)
	idx := findIssueIndex(s.status.Issues, result.IssueID)
	if idx < 0 {
		return Status{}, fmt.Errorf("campaign issue %q not found", result.IssueID)
	}
	issue := &s.status.Issues[idx]
	if result.IssueRunToken == "" || result.IssueRunToken != issue.RunToken {
		return Status{}, errors.New("verified result issue-run token is stale or missing")
	}
	if strings.TrimSpace(result.SourceRevision) == "" || len(result.IndependentArtifacts) == 0 {
		return Status{}, errors.New("verified result requires source revision and independent review artifacts")
	}
	for _, artifact := range result.IndependentArtifacts {
		if strings.TrimSpace(artifact) == "" {
			return Status{}, errors.New("verified result has a blank independent artifact reference")
		}
	}
	if result.Scope != "LOCAL_ISSUE" && result.Scope != "CONNECTED_RUN" {
		return Status{}, errors.New("verified result scope must be LOCAL_ISSUE or CONNECTED_RUN")
	}
	if result.Scope == "CONNECTED_RUN" && result.ConnectedRunID == "" {
		return Status{}, errors.New("connected result requires a connected run ID")
	}
	if result.Scope == "CONNECTED_RUN" && !issue.JourneyAcceptanceIssue {
		return Status{}, errors.New("only the designated journey acceptance issue may promote steps")
	}
	if result.Scope == "LOCAL_ISSUE" && issue.JourneyAcceptanceIssue {
		return Status{}, errors.New("journey acceptance issue requires a connected-run result")
	}
	if issue.ConnectedAccepted {
		return cloneStatus(s.status), nil
	}
	if len(issue.RunBindings) != 4 {
		return Status{}, errors.New("verified result requires the persisted four-worker issue-run bindings")
	}
	reviewerID := ""
	expected := map[string]Binding{}
	for _, binding := range issue.RunBindings {
		if binding.DispatchToken == "" || !binding.DispatchConfirmed || binding.IssueID != issue.ID || binding.ProjectID != s.plan.ProjectID || binding.CampaignID != s.plan.CampaignID {
			return Status{}, fmt.Errorf("worker %q has no valid persisted issue-run binding", binding.WorkerID)
		}
		if _, exists := expected[binding.WorkerID]; exists {
			return Status{}, fmt.Errorf("duplicate persisted issue-run binding %q", binding.WorkerID)
		}
		if binding.Role == "review" {
			reviewerID = binding.WorkerID
		}
		expected[binding.WorkerID] = binding
	}
	if result.ReviewerWorkerID == "" || result.ReviewerWorkerID != reviewerID {
		return Status{}, errors.New("verified result reviewer is not the assigned independent reviewer")
	}
	if len(result.CurrentBindings) != 4 {
		return Status{}, errors.New("verified result must name all four current worker bindings")
	}
	seen := map[string]bool{}
	for _, got := range result.CurrentBindings {
		want, ok := expected[got.WorkerID]
		if !ok || seen[got.WorkerID] || got.ProjectID != want.ProjectID || got.CampaignID != want.CampaignID || got.Role != want.Role || got.SessionID != want.SessionID || got.ThreadID != want.ThreadID || got.IssueID != want.IssueID || got.DispatchToken != want.DispatchToken || got.DispatchConfirmed != want.DispatchConfirmed {
			return Status{}, fmt.Errorf("verified result binding mismatch for worker %q", got.WorkerID)
		}
		seen[got.WorkerID] = true
	}
	roles := map[string]bool{}
	for _, b := range issue.RunBindings {
		if roles[b.Role] {
			return Status{}, fmt.Errorf("duplicate persisted issue-run role %q", b.Role)
		}
		roles[b.Role] = true
	}
	for _, role := range roleOrder {
		if !roles[role] {
			return Status{}, fmt.Errorf("issue-run quartet is missing role %q", role)
		}
	}
	if len(issue.Steps) == 0 {
		return Status{}, errors.New("issue has no linked acceptance steps")
	}
	byStep := map[int]Evidence{}
	for _, e := range result.Evidence {
		if e.StepNumber <= 0 || strings.TrimSpace(e.Source) == "" || strings.TrimSpace(e.Summary) == "" {
			return Status{}, errors.New("verified evidence requires step number, source, and summary")
		}
		if !containsInt(issue.Steps, e.StepNumber) {
			return Status{}, fmt.Errorf("evidence step %d is outside issue scope", e.StepNumber)
		}
		if _, exists := byStep[e.StepNumber]; exists {
			return Status{}, fmt.Errorf("duplicate evidence for step %d", e.StepNumber)
		}
		e.Kind = result.Scope
		e.CampaignID = result.CampaignID
		e.IssueRunToken = result.IssueRunToken
		e.ReviewerWorkerID = result.ReviewerWorkerID
		e.SourceRevision = result.SourceRevision
		e.ConnectedRunID = result.ConnectedRunID
		byStep[e.StepNumber] = e
	}
	if result.Scope == "CONNECTED_RUN" {
		for _, n := range issue.Steps {
			if _, ok := byStep[n]; !ok {
				return Status{}, fmt.Errorf("connected result is missing evidence for linked step %d", n)
			}
		}
	}
	issue.SourceRevision = result.SourceRevision
	issue.ConnectedRunID = result.ConnectedRunID
	issue.ReviewerWorkerID = result.ReviewerWorkerID
	issue.IndependentArtifacts = append([]string(nil), result.IndependentArtifacts...)
	issue.AcceptanceScope = result.Scope
	issue.State = Accepted
	issue.BlockReason = ""
	for n, e := range byStep {
		issue.Evidence = appendUniqueEvidence(issue.Evidence, e)
		for si := range s.status.Steps {
			if s.status.Steps[si].Number == n {
				s.status.Steps[si].Evidence = appendUniqueEvidence(s.status.Steps[si].Evidence, e)
			}
		}
	}
	if result.Scope == "CONNECTED_RUN" {
		issue.ConnectedAccepted = true
		for i := range s.status.Steps {
			if _, ok := byStep[s.status.Steps[i].Number]; ok {
				s.status.Steps[i].Status = "ACCEPTED"
			}
		}
	}
	for i := range s.status.Workers {
		if s.status.Workers[i].IssueID == issue.ID {
			s.status.Workers[i].State = Finished
		}
	}
	if !s.plan.AdoptExisting && allAccepted(s.status.Issues, s.status.Steps, s.status.CampaignID, s.plan.ReadinessAlternatives) {
		s.status.Mode = Completed
	}
	s.status.Revision++
	s.status.UpdatedAt = s.clock().UTC()
	if err := s.persistLocked(); err != nil {
		s.status = previous
		return Status{}, err
	}
	return cloneStatus(s.status), nil
}

// Tick makes one bounded provider reconciliation and dispatch pass. Calls are
// serialized with Pause so no new turn can begin after a durable pause returns.
func (s *Service) Tick(ctx context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.plan.AdoptExisting {
		return s.adoptionTickLocked(ctx, false)
	}
	if s.runtime == nil {
		return 0, errors.New("campaign runtime is unavailable")
	}
	if s.status.Mode == Completed {
		return 0, nil
	}
	if s.status.Mode == Paused && !s.status.EverStarted {
		return 0, nil
	}
	ops := 0
	for i := range s.status.Workers {
		if ops >= maxProviderOperations || ctx.Err() != nil {
			break
		}
		w := &s.status.Workers[i]
		binding := w.Binding
		binding.DispatchToken = w.DispatchToken
		obs, err := s.runtime.Observe(ctx, binding)
		ops++
		if err != nil {
			w.State = Blocked
			w.Detail = "provider observation unavailable"
			w.LastError = err.Error()
			continue
		}
		if obs.SessionID != "" && obs.SessionID != w.SessionID || obs.ThreadID != "" && obs.ThreadID != w.ThreadID {
			w.State = Blocked
			w.Detail = "runtime binding mismatch"
			w.LastError = "provider observation did not match assigned session/thread"
			continue
		}
		if w.DispatchToken != "" && obs.DispatchToken != "" && obs.DispatchToken != w.DispatchToken {
			w.State = Blocked
			w.Detail = "provider observation did not confirm the assigned dispatch token"
			continue
		}
		if w.DispatchToken != "" && obs.DispatchToken == "" && (obs.State == Working || obs.State == Finished) {
			w.State = Blocked
			w.Detail = "provider omitted the dispatch token for active work"
			continue
		}
		if w.DispatchToken == "" && obs.DispatchToken != "" {
			w.State = Blocked
			w.Detail = "provider reports an unassigned prior dispatch token"
			continue
		}
		w.LastError = ""
		w.Detail = obs.Detail
		switch obs.State {
		case Working, Blocked, Finished, Standby:
			w.State = obs.State
		default:
			w.State = Blocked
			w.Detail = "runtime returned an unknown worker state"
		}
		if !obs.ControllerUnavailable {
			delete(s.recoveryErrors, w.WorkerID)
		} else if s.recoveryErrors[w.WorkerID] != nil {
			w.LastError = s.recoveryErrors[w.WorkerID].Error()
			w.Detail = "The original provider controller could not be recovered."
		}
		if obs.IssueID != "" && obs.IssueID != w.IssueID {
			w.State = Blocked
			w.Detail = "provider reports a different issue than the assignment"
			continue
		}
		if w.State == Working || w.State == Finished {
			w.DispatchConfirmed = true
			s.syncRunBinding(w)
		}
		// Provider chat state and claims never promote scoped acceptance. Only
		// RecordVerifiedIssueResult can consume a root-verified receipt.
	}
	for i := range s.status.Issues {
		issue := &s.status.Issues[i]
		if issue.State != Active {
			continue
		}
		quartet := s.quartetFor(issue.ID)
		if len(quartet) != 4 {
			continue
		}
		allFinished := true
		for _, wi := range quartet {
			if s.status.Workers[wi].State != Finished {
				allFinished = false
				break
			}
		}
		if allFinished {
			issue.State = IssueBlocked
			issue.BlockReason = "all four provider turns finished; awaiting a verified issue result"
		}
	}
	if !s.plan.AdoptExisting && allAccepted(s.status.Issues, s.status.Steps, s.status.CampaignID, s.plan.ReadinessAlternatives) {
		s.status.Mode = Completed
		s.cancelControllerRecoveryLocked()
	}
	if s.status.Mode == Running && s.recovery == nil && !s.pauseIntent.Load() && ops < maxProviderOperations && ctx.Err() == nil {
		s.assignReadyQuartets()
		for ii := range s.status.Issues {
			if ops >= maxProviderOperations || ctx.Err() != nil || s.pauseIntent.Load() {
				break
			}
			issue := &s.status.Issues[ii]
			if issue.State == Accepted || issue.State == IssueBlocked || !s.dependenciesAccepted(*issue) {
				continue
			}
			workers := s.quartetFor(issue.ID)
			if len(workers) != 4 {
				continue
			}
			issue.State = Active
			issue.WorkerIDs = issue.WorkerIDs[:0]
			issue.RunBindings = issue.RunBindings[:0]
			for _, wi := range workers {
				w := &s.status.Workers[wi]
				if w.DispatchToken == "" {
					w.DispatchToken = dispatchToken(s.plan.CampaignID, issue.ID, w.WorkerID)
				}
				binding := w.Binding
				binding.DispatchToken = w.DispatchToken
				binding.DispatchConfirmed = w.DispatchConfirmed
				issue.RunBindings = append(issue.RunBindings, binding)
				issue.WorkerIDs = append(issue.WorkerIDs, w.WorkerID)
			}
			// Persist the exact quartet and all idempotent tokens before provider side effects.
			if err := s.persistLocked(); err != nil {
				return ops, err
			}
			for _, wi := range workers {
				if ops >= maxProviderOperations || ctx.Err() != nil || s.pauseIntent.Load() {
					break
				}
				w := &s.status.Workers[wi]
				if w.State != Standby || w.DispatchConfirmed {
					continue
				}
				if s.pauseIntent.Load() {
					break
				}
				if err := s.persistLocked(); err != nil {
					return ops, err
				}
				if s.pauseIntent.Load() {
					break
				}
				result, err := s.runtime.Dispatch(ctx, DispatchRequest{ProjectID: s.plan.ProjectID, CampaignID: s.plan.CampaignID, IssueID: issue.ID, WorkerID: w.WorkerID, Role: w.Role, SessionID: w.SessionID, ThreadID: w.ThreadID, Token: w.DispatchToken, IssueRunToken: issue.RunToken, Objective: s.roleObjective(*issue, w.Role)})
				ops++
				if err != nil {
					w.State = Blocked
					w.Detail = "provider dispatch outcome unavailable"
					w.LastError = err.Error()
					continue
				}
				if result.Token != w.DispatchToken {
					w.State = Blocked
					w.Detail = "runtime dispatch token mismatch"
					continue
				}
				if result.SessionID != "" && result.SessionID != w.SessionID || result.ThreadID != "" && result.ThreadID != w.ThreadID {
					w.State = Blocked
					w.Detail = "runtime dispatch binding mismatch"
					continue
				}
				if result.Accepted {
					w.State = result.State
					if w.State != Working && w.State != Finished && w.State != Blocked && w.State != Standby {
						w.State = Blocked
					}
					w.LastError = ""
					w.Detail = result.Detail
					if w.State == Working || w.State == Finished {
						w.DispatchConfirmed = true
						s.syncRunBinding(w)
					}
				} else {
					w.State = Blocked
					w.LastError = result.Detail
					w.Detail = "dispatch was not accepted"
				}
			}
		}
		if !s.pauseIntent.Load() && s.status.NudgeIntervalMinutes > 0 && (s.status.LastNudgeAt.IsZero() || s.clock().Sub(s.status.LastNudgeAt) >= time.Duration(s.status.NudgeIntervalMinutes)*time.Minute) {
			report := NudgeReport{Results: []NudgeOutcome{}}
			for i := range s.status.Workers {
				if ops >= maxProviderOperations || ctx.Err() != nil || s.pauseIntent.Load() {
					break
				}
				w := &s.status.Workers[i]
				if w.IssueID == "" || w.State != Working {
					continue
				}
				issue, ok := findIssue(s.status.Issues, w.IssueID)
				if !ok {
					continue
				}
				result, err := s.runtime.Nudge(ctx, w.Binding, s.roleObjective(issue, w.Role), false)
				ops++
				out := NudgeOutcome{WorkerID: w.WorkerID, IssueID: w.IssueID, Role: w.Role, SessionID: w.SessionID, ThreadID: w.ThreadID}
				if err != nil {
					w.LastError = err.Error()
					out.Unavailable = true
					out.Detail = err.Error()
					report.Unavailable++
				} else if strings.EqualFold(result.State, "unavailable") || strings.EqualFold(result.State, "error") {
					w.LastError = result.Detail
					out.Unavailable = true
					out.State = result.State
					out.Goal = result.Goal
					out.Detail = result.Detail
					report.Unavailable++
				} else {
					out.Changed = result.Changed
					out.Preserved = !result.Changed
					out.Goal = result.Goal
					out.State = result.State
					out.Detail = result.Detail
					if result.Changed {
						report.Changed++
					} else {
						report.Preserved++
					}
				}
				report.Results = append(report.Results, out)
			}
			s.status.LastNudgeAt = s.clock().UTC()
			report.At = s.status.LastNudgeAt
			s.status.LastNudgeReport = report
			s.status.LastNudgeAt = report.At
		}
	}
	s.status.Shortfall = calculateShortfall(s.status, s.plan.MinActiveWorkers)
	s.status.Revision++
	s.status.UpdatedAt = s.clock().UTC()
	if err := s.persistLocked(); err != nil {
		return ops, err
	}
	return ops, ctx.Err()
}

func (s *Service) assignReadyQuartets() {
	if s.plan.AdoptExisting {
		return
	}
	for ii := range s.status.Issues {
		issue := &s.status.Issues[ii]
		if issue.State == Accepted || issue.State == IssueBlocked || !s.dependenciesAccepted(*issue) {
			continue
		}
		if len(s.quartetFor(issue.ID)) == 4 {
			if issue.RunToken == "" {
				issue.RunToken = issueRunToken(s.plan.CampaignID, issue.ID)
			}
			continue
		}
		available := map[string][]int{}
		for wi := range s.status.Workers {
			w := &s.status.Workers[wi]
			if w.State != Standby && w.State != Finished {
				continue
			}
			if w.IssueID != "" {
				old, _ := findIssue(s.status.Issues, w.IssueID)
				if old.State != Accepted && old.State != IssueBlocked {
					continue
				}
			}
			available[w.Role] = append(available[w.Role], wi)
		}
		complete := true
		for _, role := range roleOrder {
			if len(available[role]) == 0 {
				complete = false
				break
			}
		}
		issue.RunToken = issueRunToken(s.plan.CampaignID, issue.ID)
		if !complete {
			continue
		}
		for _, role := range roleOrder {
			wi := available[role][0]
			w := &s.status.Workers[wi]
			if w.IssueID != "" {
				if oldIndex := findIssueIndex(s.status.Issues, w.IssueID); oldIndex >= 0 {
					old := &s.status.Issues[oldIndex]
					remaining := old.WorkerIDs[:0]
					for _, id := range old.WorkerIDs {
						if id != w.WorkerID {
							remaining = append(remaining, id)
						}
					}
					old.WorkerIDs = remaining
				}
			}
			w.IssueID = issue.ID
			w.DispatchConfirmed = false
			if w.State == Finished {
				w.State = Standby
			}
			w.DispatchToken = ""
			w.LastError = ""
		}
		issue.WorkerIDs = nil
		for wi := range s.status.Workers {
			if s.status.Workers[wi].IssueID == issue.ID {
				issue.WorkerIDs = append(issue.WorkerIDs, s.status.Workers[wi].WorkerID)
			}
		}
	}
}

func (s *Service) dependenciesAccepted(issue Issue) bool {
	for _, id := range issue.DependsOn {
		d, ok := findIssue(s.status.Issues, id)
		if !ok || (d.State != Accepted && !hasVerifiedReadinessAlternative(s.status.Issues, s.plan.ReadinessAlternatives, s.plan.CampaignID, id)) {
			return false
		}
	}
	return true
}

func hasVerifiedReadinessAlternative(issues []Issue, alternatives []ReadinessAlternative, campaignID, prerequisiteID string) bool {
	for _, alt := range alternatives {
		if alt.PrerequisiteIssueID != prerequisiteID {
			continue
		}
		evidence, found := findIssue(issues, alt.EvidenceIssueID)
		if !found || evidence.State != Accepted || evidence.AcceptanceScope != "LOCAL_ISSUE" ||
			evidence.RunToken != issueRunToken(campaignID, evidence.ID) || evidence.ReviewerWorkerID == "" ||
			len(evidence.IndependentArtifacts) == 0 {
			return false
		}
		for _, step := range evidence.Steps {
			if !slices.ContainsFunc(evidence.Evidence, func(item Evidence) bool {
				return item.StepNumber == step && item.Kind == evidence.AcceptanceScope &&
					item.IssueRunToken == evidence.RunToken && item.ReviewerWorkerID == evidence.ReviewerWorkerID &&
					item.CampaignID == campaignID && item.SourceRevision == evidence.SourceRevision
			}) {
				return false
			}
		}
		return true
	}
	return false
}
func (s *Service) quartetFor(id string) []int {
	out := []int{}
	for i, w := range s.status.Workers {
		if w.IssueID == id {
			out = append(out, i)
		}
	}
	return out
}
func (s *Service) syncRunBinding(w *Worker) {
	if w == nil || w.IssueID == "" {
		return
	}
	idx := findIssueIndex(s.status.Issues, w.IssueID)
	if idx < 0 {
		return
	}
	for i := range s.status.Issues[idx].RunBindings {
		if s.status.Issues[idx].RunBindings[i].WorkerID == w.WorkerID {
			s.status.Issues[idx].RunBindings[i].DispatchToken = w.DispatchToken
			s.status.Issues[idx].RunBindings[i].DispatchConfirmed = w.DispatchConfirmed
		}
	}
}
func (s *Service) roleObjective(i Issue, role string) string {
	responsibilities := map[string]string{
		"scope":          "Investigate issue scope, dependencies, and existing PRs for reusable work. Report exact coverage and gaps; do not duplicate covered changes.",
		"implementation": "Own the issue implementation only within the declared paths. Preserve existing contracts and report changed files.",
		"test":           "Run the observable acceptance checks for linked steps. Record concrete evidence, source revision, and failures; never claim unrun checks.",
		"review":         "Independently review the implementation and test evidence against every linked observable. Do not rely on implementer self-review; report evidence and gaps.",
	}
	if configured := strings.TrimSpace(i.RoleObjectives[role]); configured != "" {
		responsibilities[role] = configured
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Issue %s — %s\nRole: %s\nRole objective: %s\nIssue objective: %s", i.ID, i.Title, role, responsibilities[role], i.Objective)
	if len(i.Constraints) > 0 {
		fmt.Fprintf(&b, "\nConstraints: %s", strings.Join(i.Constraints, "; "))
	}
	if len(i.OwnedPaths) > 0 {
		fmt.Fprintf(&b, "\nOwned paths: %s", strings.Join(i.OwnedPaths, ", "))
	}
	prs := append([]int(nil), i.PRs...)
	linked := make([]Step, 0, len(i.Steps))
	for _, n := range i.Steps {
		if step, ok := findStep(s.status.Steps, n); ok {
			prs = append(prs, step.PRs...)
			linked = append(linked, step)
		}
	}
	if len(prs) > 0 {
		seen := map[int]bool{}
		unique := make([]string, 0, len(prs))
		for _, n := range prs {
			if n > 0 && !seen[n] {
				seen[n] = true
				unique = append(unique, fmt.Sprintf("#%d", n))
			}
		}
		if len(unique) > 0 {
			fmt.Fprintf(&b, "\nExisting PRs to inspect/reuse: %s", strings.Join(unique, ", "))
		}
	}
	if len(i.AcceptanceCriteria) > 0 {
		fmt.Fprintf(&b, "\nIssue acceptance criteria: %s", strings.Join(i.AcceptanceCriteria, "; "))
	}
	if len(linked) > 0 {
		fmt.Fprintln(&b, "\nLinked observable steps:")
		for _, step := range linked {
			fmt.Fprintf(&b, "- Step %d: %s. Observable: %s", step.Number, step.Objective, step.Observable)
		}
	}
	return b.String()
}
func dispatchToken(campaign, issue, worker string) string {
	sum := sha256.Sum256([]byte(campaign + "\x00" + issue + "\x00" + worker))
	return hex.EncodeToString(sum[:])
}
func issueRunToken(campaign, issue string) string {
	sum := sha256.Sum256([]byte("issue-run\x00" + campaign + "\x00" + issue))
	return hex.EncodeToString(sum[:])
}
func allAccepted(issues []Issue, steps []Step, campaignID string, alternatives []ReadinessAlternative) bool {
	if len(issues) == 0 || len(steps) == 0 {
		return false
	}
	connectedIssue := false
	for _, i := range issues {
		if i.State != Accepted && (i.JourneyAcceptanceIssue || !hasVerifiedReadinessAlternative(issues, alternatives, campaignID, i.ID)) {
			return false
		}
		if i.JourneyAcceptanceIssue && i.ConnectedAccepted {
			connectedIssue = true
		}
	}
	if !connectedIssue {
		return false
	}
	for _, step := range steps {
		if !strings.EqualFold(step.Status, "ACCEPTED") || !hasAcceptedConnectedEvidence(step, issues, campaignID) {
			return false
		}
	}
	return true
}
func hasAcceptedConnectedEvidence(step Step, issues []Issue, campaignID string) bool {
	for _, issue := range issues {
		if issue.JourneyAcceptanceIssue && issue.ConnectedAccepted && issue.State == Accepted && stepHasIssueReceipt(step, campaignID, issue) {
			return true
		}
	}
	return false
}
func stepHasIssueReceipt(step Step, campaignID string, issue Issue) bool {
	if !issue.JourneyAcceptanceIssue {
		return false
	}
	for _, e := range step.Evidence {
		if e.Kind == "CONNECTED_RUN" && e.CampaignID == campaignID && e.IssueRunToken == issue.RunToken && e.ReviewerWorkerID == issue.ReviewerWorkerID && e.SourceRevision == issue.SourceRevision && e.ConnectedRunID == issue.ConnectedRunID && e.Source != "" && e.Summary != "" {
			return true
		}
	}
	return false
}
func calculateShortfall(st Status, target int) Shortfall {
	if st.Mode == Completed {
		target = 0
	}
	r := Shortfall{ActiveTarget: target}
	for _, w := range st.Workers {
		switch w.State {
		case Working:
			r.Working++
		case Blocked:
			r.Blocked++
		case Standby:
			r.Standby++
		}
	}
	r.Unfilled = target - r.Working
	if r.Unfilled < 0 {
		r.Unfilled = 0
	}
	if r.Unfilled > 0 {
		switch {
		case st.Mode == Paused && !st.EverStarted:
			r.Reason = "waiting for Dylan's manual Start"
		case st.Mode == Paused && st.EverStarted:
			r.Reason = "campaign paused; waiting for Dylan's manual Resume"
		case r.Blocked > 0:
			r.Reason = "workers are provider-blocked"
		case r.Standby > 0:
			r.Reason = "standby workers lack a complete dependency-ready quartet or dispatch capacity"
		default:
			r.Reason = "worker pool is below the active target"
		}
	}
	return r
}
func cloneStatus(st Status) Status {
	b, _ := json.Marshal(st)
	var out Status
	_ = json.Unmarshal(b, &out)
	return out
}

func initialStatus(p Plan) Status {
	st := Status{AdoptExisting: p.AdoptExisting, MaxConcurrentWorkers: p.MaxConcurrentWorkers, ProjectID: p.ProjectID, CampaignID: p.CampaignID, Mode: Paused, Steps: append([]Step(nil), p.Steps...), Issues: append([]Issue(nil), p.Issues...)}
	for i := range st.Steps {
		st.Steps[i].BaselineStatus = st.Steps[i].Status
		if len(st.Steps[i].Evidence) > 0 || strings.EqualFold(st.Steps[i].Status, "ACCEPTED") || strings.EqualFold(st.Steps[i].Status, "PASS") {
			st.Steps[i].Status = "BASELINE"
		} else if st.Steps[i].Status == "" {
			st.Steps[i].Status = "NOT_RUN"
		}
		for j := range st.Steps[i].Evidence {
			st.Steps[i].Evidence[j].Kind = "BASELINE"
			st.Steps[i].Evidence[j].CampaignID = ""
			st.Steps[i].Evidence[j].IssueRunToken = ""
			st.Steps[i].Evidence[j].ReviewerWorkerID = ""
			st.Steps[i].Evidence[j].SourceRevision = ""
			st.Steps[i].Evidence[j].ConnectedRunID = ""
		}
	}
	for i := range st.Issues {
		st.Issues[i].BaselineStatus = string(st.Issues[i].State)
		st.Issues[i].State = Queued
		st.Issues[i].RunToken = ""
		st.Issues[i].ConnectedAccepted = false
		st.Issues[i].WorkerIDs = nil
		for j := range st.Issues[i].Evidence {
			st.Issues[i].Evidence[j].Kind = "BASELINE"
			st.Issues[i].Evidence[j].CampaignID = ""
			st.Issues[i].Evidence[j].IssueRunToken = ""
			st.Issues[i].Evidence[j].ReviewerWorkerID = ""
			st.Issues[i].Evidence[j].SourceRevision = ""
			st.Issues[i].Evidence[j].ConnectedRunID = ""
		}
	}
	for _, b := range p.Workers {
		st.Workers = append(st.Workers, Worker{Binding: b, State: Standby})
	}
	sort.Slice(st.Issues, func(i, j int) bool { return st.Issues[i].ID < st.Issues[j].ID })
	for i := range st.Issues {
		for _, w := range st.Workers {
			if w.IssueID == st.Issues[i].ID {
				st.Issues[i].WorkerIDs = append(st.Issues[i].WorkerIDs, w.WorkerID)
			}
		}
	}
	return st
}

func validatePlan(p *Plan) error {
	if p.AdoptExisting {
		return validateAdoptionPlan(p)
	}
	if strings.TrimSpace(p.ProjectID) == "" || strings.TrimSpace(p.CampaignID) == "" {
		return errors.New("campaign plan requires project_id and campaign_id")
	}
	if p.MinActiveWorkers <= 0 {
		p.MinActiveWorkers = 40
	}
	if p.PoolLimit <= 0 {
		p.PoolLimit = len(p.Workers)
	}
	if len(p.Workers) > p.PoolLimit {
		return errors.New("campaign worker roster exceeds pool_limit")
	}
	issues := map[string]bool{}
	journeyIssueCount := 0
	for _, i := range p.Issues {
		if i.ID == "" || issues[i.ID] {
			return fmt.Errorf("duplicate or blank campaign issue id %q", i.ID)
		}
		issues[i.ID] = true
		if i.JourneyAcceptanceIssue {
			journeyIssueCount++
		}
	}
	workers, sessions, threads := map[string]bool{}, map[string]bool{}, map[string]bool{}
	perIssue := map[string]map[string]bool{}
	for _, w := range p.Workers {
		if w.WorkerID == "" || w.SessionID == "" || w.ThreadID == "" || workers[w.WorkerID] || sessions[w.SessionID] || threads[w.ThreadID] {
			return fmt.Errorf("worker roster requires unique nonempty worker, session, and thread IDs (worker %q)", w.WorkerID)
		}
		workers[w.WorkerID] = true
		sessions[w.SessionID] = true
		threads[w.ThreadID] = true
		valid := false
		for _, r := range roleOrder {
			if w.Role == r {
				valid = true
			}
		}
		if !valid {
			return fmt.Errorf("worker %q has unknown role %q", w.WorkerID, w.Role)
		}
		if w.IssueID != "" && !issues[w.IssueID] {
			return fmt.Errorf("worker %q references unknown issue %q", w.WorkerID, w.IssueID)
		}
		if w.IssueID != "" {
			if perIssue[w.IssueID] == nil {
				perIssue[w.IssueID] = map[string]bool{}
			}
			if perIssue[w.IssueID][w.Role] {
				return fmt.Errorf("issue %q has duplicate assigned role %q", w.IssueID, w.Role)
			}
			perIssue[w.IssueID][w.Role] = true
		}
	}
	for issue, roles := range perIssue {
		for _, role := range roleOrder {
			if !roles[role] {
				return fmt.Errorf("issue %q has partial quartet assignment; missing role %q", issue, role)
			}
		}
	}
	for _, i := range p.Issues {
		for _, d := range i.DependsOn {
			if !issues[d] || d == i.ID {
				return fmt.Errorf("issue %q has invalid dependency %q", i.ID, d)
			}
		}
	}
	stepNums := map[int]bool{}
	for _, s := range p.Steps {
		if s.Number <= 0 || stepNums[s.Number] {
			return fmt.Errorf("duplicate or invalid campaign step %d", s.Number)
		}
		stepNums[s.Number] = true
	}
	if len(p.Issues) == 0 || len(p.Steps) == 0 {
		return errors.New("campaign plan must include issues and observable steps")
	}
	for _, i := range p.Issues {
		for _, n := range i.Steps {
			if !stepNums[n] {
				return fmt.Errorf("issue %q references missing step %d", i.ID, n)
			}
		}
		if len(i.Steps) == 0 {
			return fmt.Errorf("issue %q must link at least one observable step", i.ID)
		}
		seen := map[int]bool{}
		for _, n := range i.Steps {
			if seen[n] {
				return fmt.Errorf("issue %q links step %d more than once", i.ID, n)
			}
			seen[n] = true
		}
		for role, objective := range i.RoleObjectives {
			valid := false
			for _, r := range roleOrder {
				if role == r {
					valid = true
				}
			}
			if !valid || strings.TrimSpace(objective) == "" {
				return fmt.Errorf("issue %q has invalid role objective %q", i.ID, role)
			}
		}
	}
	covered := map[int]bool{}
	for _, i := range p.Issues {
		for _, n := range i.Steps {
			covered[n] = true
		}
	}
	for _, step := range p.Steps {
		if strings.TrimSpace(step.Objective) == "" || strings.TrimSpace(step.Observable) == "" {
			return fmt.Errorf("step %d requires an objective and observable criterion", step.Number)
		}
		if !covered[step.Number] {
			return fmt.Errorf("step %d is not linked to an issue", step.Number)
		}
		if strings.EqualFold(step.Status, "ACCEPTED") { // Intake state is historical and is demoted to BASELINE on boot.
			continue
		}
	}
	if journeyIssueCount != 1 {
		return errors.New("campaign plan must designate exactly one journey_acceptance_issue")
	}
	var journeyIssue Issue
	for _, i := range p.Issues {
		if i.JourneyAcceptanceIssue {
			journeyIssue = i
			break
		}
	}
	for _, step := range p.Steps {
		if !containsInt(journeyIssue.Steps, step.Number) {
			return fmt.Errorf("journey acceptance issue %q must link step %d", journeyIssue.ID, step.Number)
		}
	}
	return nil
}

// Early plans named the final connected run and linked its full sequence and
// prerequisites before there was a separate journey_acceptance_issue field.
// Only an unambiguous terminal, dependency-backed, full-journey issue qualifies.
func identifyLegacyJourney(p *Plan) {
	for _, issue := range p.Issues {
		if issue.JourneyAcceptanceIssue {
			return
		}
	}
	dependency := map[string]bool{}
	for _, issue := range p.Issues {
		for _, id := range issue.DependsOn {
			dependency[id] = true
		}
	}
	steps := make([]int, 0, len(p.Steps))
	for _, step := range p.Steps {
		steps = append(steps, step.Number)
	}
	found := -1
	for i, issue := range p.Issues {
		if len(issue.DependsOn) == 0 || dependency[issue.ID] || !sameInts(steps, issue.Steps) {
			continue
		}
		if found >= 0 {
			return
		}
		found = i
	}
	if found >= 0 {
		p.Issues[found].JourneyAcceptanceIssue = true
	}
}

func reconcileStatus(st *Status, p Plan, planHash string) error {
	if st.ProjectID != p.ProjectID || st.CampaignID != p.CampaignID {
		return errors.New("campaign status identity mismatch")
	}
	if st.AdoptExisting != p.AdoptExisting || st.MaxConcurrentWorkers != p.MaxConcurrentWorkers {
		return errors.New("retained adoption policy mismatch")
	}
	if st.PlanSHA256 != planHash {
		return errors.New("campaign plan changed after status was recorded; refusing to reuse retained assignments")
	}
	if st.Mode != Paused && st.Mode != Running && st.Mode != Completed {
		return fmt.Errorf("retained campaign has unknown mode %q", st.Mode)
	}
	if st.Mode != Paused && st.Mode != Running && st.Mode != Completed {
		return fmt.Errorf("retained campaign has unknown mode %q", st.Mode)
	}
	if len(st.Workers) != len(p.Workers) {
		return errors.New("campaign worker roster changed; refusing to discard retained state")
	}
	if len(st.Issues) != len(p.Issues) || len(st.Steps) != len(p.Steps) {
		return errors.New("retained campaign issue or step inventory changed")
	}
	for _, expectedIssue := range p.Issues {
		index := findIssueIndex(st.Issues, expectedIssue.ID)
		if index < 0 || !sameInts(st.Issues[index].Steps, expectedIssue.Steps) {
			return fmt.Errorf("retained issue mapping changed for %q", expectedIssue.ID)
		}
		issue := &st.Issues[index]
		issue.JourneyAcceptanceIssue = expectedIssue.JourneyAcceptanceIssue
		issue.Constraints = expectedIssue.Constraints
		issue.RoleObjectives = expectedIssue.RoleObjectives
		issue.OwnedPaths = expectedIssue.OwnedPaths
		issue.PRs = expectedIssue.PRs
	}
	for _, expectedStep := range p.Steps {
		actual, ok := findStep(st.Steps, expectedStep.Number)
		if !ok || actual.Objective != expectedStep.Objective || actual.Observable != expectedStep.Observable {
			return fmt.Errorf("retained step changed for %d", expectedStep.Number)
		}
	}
	expected := map[string]Binding{}
	for _, b := range p.Workers {
		expected[b.WorkerID] = b
	}
	for i := range st.Workers {
		b, ok := expected[st.Workers[i].WorkerID]
		if !ok || b.SessionID != st.Workers[i].SessionID || b.ThreadID != st.Workers[i].ThreadID || b.Role != st.Workers[i].Role {
			return fmt.Errorf("campaign worker binding changed for %q", st.Workers[i].WorkerID)
		}
		if st.Workers[i].ProjectID != "" && st.Workers[i].ProjectID != p.ProjectID || st.Workers[i].CampaignID != "" && st.Workers[i].CampaignID != p.CampaignID {
			return fmt.Errorf("retained worker binding changed project for %q", st.Workers[i].WorkerID)
		}
		st.Workers[i].ProjectID = p.ProjectID
		st.Workers[i].CampaignID = p.CampaignID
		if p.AdoptExisting && (st.Workers[i].IssueID != b.IssueID || st.Workers[i].AdoptionObjective != b.AdoptionObjective || st.Workers[i].AdoptionGoalID != b.AdoptionGoalID || st.Workers[i].AllowMissingGoal != b.AllowMissingGoal || st.Workers[i].DispatchToken != "" || st.Workers[i].Binding.DispatchToken != "" || st.Workers[i].DispatchConfirmed) {
			return errors.New("retained adoption binding changed")
		}
	}
	if st.Mode == Completed && !allAccepted(st.Issues, st.Steps, st.CampaignID, p.ReadinessAlternatives) {
		return errors.New("retained completed campaign lacks connected acceptance for every issue and step")
	}
	for _, issue := range st.Issues {
		if issue.ConnectedAccepted {
			if issue.State != Accepted || !issue.JourneyAcceptanceIssue || issue.RunToken != issueRunToken(st.CampaignID, issue.ID) || issue.AcceptanceScope != "CONNECTED_RUN" || issue.SourceRevision == "" || issue.ConnectedRunID == "" || issue.ReviewerWorkerID == "" || len(issue.IndependentArtifacts) == 0 {
				return fmt.Errorf("retained connected issue %q has inconsistent completion state", issue.ID)
			}
			for _, n := range issue.Steps {
				step, ok := findStep(st.Steps, n)
				if !ok || !stepHasIssueReceipt(step, st.CampaignID, issue) {
					return fmt.Errorf("retained connected issue %q lacks qualified evidence for step %d", issue.ID, n)
				}
			}
		}
	}
	for _, step := range st.Steps {
		if strings.EqualFold(step.Status, "ACCEPTED") && !hasAcceptedConnectedEvidence(step, st.Issues, st.CampaignID) {
			return fmt.Errorf("retained accepted step %d lacks connected-run evidence", step.Number)
		}
	}
	if st.Mode == Completed && !allAccepted(st.Issues, st.Steps, st.CampaignID, p.ReadinessAlternatives) {
		return errors.New("retained completed campaign lacks connected acceptance for every issue and step")
	}
	return nil
}
func sameInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
func (s *Service) persistLocked() error {
	s.status.UpdatedAt = s.clock().UTC()
	s.status.Shortfall = calculateShortfall(s.status, s.plan.MinActiveWorkers)
	b, err := json.MarshalIndent(s.status, "", "  ")
	if err != nil {
		return err
	}
	if err = os.MkdirAll(s.dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(s.dir, "status-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, filepath.Join(s.dir, "status.json")); err != nil {
		return err
	}
	return nil
}
func findIssue(issues []Issue, id string) (Issue, bool) {
	for _, i := range issues {
		if i.ID == id {
			return i, true
		}
	}
	return Issue{}, false
}
func findIssueIndex(issues []Issue, id string) int {
	for i := range issues {
		if issues[i].ID == id {
			return i
		}
	}
	return -1
}
func findStep(steps []Step, n int) (Step, bool) {
	for _, s := range steps {
		if s.Number == n {
			return s, true
		}
	}
	return Step{}, false
}
func appendUniqueEvidence(dst []Evidence, items ...Evidence) []Evidence {
	for _, e := range items {
		if e.StepNumber <= 0 || strings.TrimSpace(e.Source) == "" || strings.TrimSpace(e.Summary) == "" {
			continue
		}
		duplicate := false
		for _, old := range dst {
			if old == e {
				duplicate = true
				break
			}
		}
		if !duplicate {
			dst = append(dst, e)
		}
	}
	return dst
}
func containsInt(values []int, want int) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}
