package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/campaign"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

type fleetRow struct {
	Number            int
	HeadRefOid        string
	IsDraft           bool
	ReviewDecision    string
	StatusCheckRollup []struct{ Conclusion, Status, State string }
}

func (r *campaignRuntime) ObserveFleet(ctx context.Context) (campaign.FleetDemand, error) {
	var d campaign.FleetDemand
	if r.fleetSend == nil {
		return d, errors.New("fleet release unavailable in this profile")
	}
	store, ok := r.sessions.(interface {
		ListSessions(context.Context, domain.ProjectID) ([]domain.SessionRecord, error)
	})
	if !ok {
		return d, errors.New("project inventory unavailable")
	}
	rows, err := store.ListSessions(ctx, domain.ProjectID(r.projectID))
	if err != nil {
		return d, err
	}
	owners := map[string]bool{}
	if r.fleetGoalInventory == nil {
		return d, errors.New("full-fleet native goal witness unavailable")
	}
	native, err := r.fleetGoalInventory(ctx)
	if err != nil {
		return d, err
	}
	leader, leaderOK := r.selectFleetLeader(ctx, rows)
	for _, s := range rows {
		if s.IsTerminated || s.MovedTo != nil {
			continue
		}
		if s.Kind == domain.KindOrchestrator {
			continue
		}
		if s.Kind != domain.KindWorker {
			continue
		}
		d.Registered++
		if s.Harness != domain.HarnessCodex || s.Metadata.Model != "gpt-6-luna" || s.Metadata.Effort != "medium" {
			d.ModelViolations++
		}
		if s.IssueID != "" {
			owners[string(s.IssueID)] = true
		}
		if g, ok := native[s.Metadata.ProviderConversationID]; ok {
			d.NativeGoals++
			if g.Status == "active" {
				d.NativeActive++
			}
			if g.Status == "blocked" {
				d.NativeBlocked++
			}
			if (g.Status == "active" || g.Status == "blocked") && (s.HibernatedAt != nil || s.Activity.State == domain.ActivityExited || s.Activity.State == domain.ActivityIdle) {
				d.RecoveryCandidates = append(d.RecoveryCandidates, fmt.Sprintf("%s/%s/%s", s.ID, g.ID, g.Status))
			}
		} else {
			d.NativeMissing++
		}
		if s.HibernatedAt != nil {
			d.Blocked++
			continue
		}
		switch s.Activity.State {
		case domain.ActivityActive:
			d.Working++
		case domain.ActivityIdle, domain.ActivityWaitingInput:
			d.Idle++
		case domain.ActivityExited:
			d.Exited++
		default:
			d.Blocked++
		}
	}
	if leaderOK {
		d.Leader = string(leader.ID)
		d.LeaderModel = leader.Metadata.Model
		d.LeaderReady = leader.Activity.State == domain.ActivityIdle || leader.Activity.State == domain.ActivityWaitingInput
	}
	d.LocalInventoryOK = true
	if r.fleetBoard != nil {
		cards, e := r.fleetBoard(ctx)
		if e == nil {
			d.Board = cards
			d.BoardObserved = true
		}
	}
	issues, prs, at, err := r.fleetGitHub.read(ctx, time.Now().UTC(), runFleetGH)
	d.GitHubObservedAt = at
	if err != nil {
		return d, err
	}
	d.OpenIssues = len(issues)
	d.OpenPRs = len(prs)
	for _, i := range issues {
		if !owners[fmt.Sprint(i.Number)] {
			d.UncoveredIssues = append(d.UncoveredIssues, i.Number)
		}
	}
	for _, p := range prs {
		fail := false
		pending := false
		for _, c := range p.StatusCheckRollup {
			switch strings.ToUpper(c.Conclusion) {
			case "FAILURE", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE":
				fail = true
			}
			if strings.EqualFold(c.State, "FAILURE") || strings.EqualFold(c.State, "ERROR") {
				fail = true
			}
			if c.Status != "" && !strings.EqualFold(c.Status, "COMPLETED") || strings.EqualFold(c.State, "PENDING") {
				pending = true
			}
		}
		key := fmt.Sprintf("%d@%s", p.Number, p.HeadRefOid)
		if fail {
			d.FailedPRs = append(d.FailedPRs, key)
		} else if !p.IsDraft && !pending && p.ReviewDecision != "APPROVED" {
			d.ReviewPRs = append(d.ReviewPRs, key)
		}
	}
	sort.Ints(d.UncoveredIssues)
	sort.Strings(d.FailedPRs)
	sort.Strings(d.ReviewPRs)
	sort.Strings(d.RecoveryCandidates)
	return d, nil
}

// selectFleetLeader is intentionally fail-closed: an exited but non-terminated
// orchestrator still counts as a competing leader. No implicit leader promotion.
func (r *campaignRuntime) selectFleetLeader(ctx context.Context, rows []domain.SessionRecord) (domain.SessionRecord, bool) {
	var leader domain.SessionRecord
	count := 0
	for _, rec := range rows {
		if rec.ProjectID != domain.ProjectID(r.projectID) || rec.Kind != domain.KindOrchestrator || rec.IsTerminated || rec.MovedTo != nil {
			continue
		}
		count++
		leader = rec
	}
	if count != 1 || leader.HibernatedAt != nil || leader.ProvisionState.WithDefault() != domain.SessionProvisionReady {
		return domain.SessionRecord{}, false
	}
	switch leader.Harness {
	case domain.HarnessAgy:
		if leader.Metadata.Model != "gemini-4-hydrogen-medium" {
			return domain.SessionRecord{}, false
		}
	case domain.HarnessCodex:
		if leader.Metadata.Model != "gpt-6-luna" || leader.Metadata.Effort != "medium" || r.fleetLeaderBinding == nil || r.fleetLeaderBinding(ctx, leader.ID) != nil {
			return domain.SessionRecord{}, false
		}
	default:
		return domain.SessionRecord{}, false
	}
	return leader, true
}
func (r *campaignRuntime) ReleaseFleet(ctx context.Context, d campaign.FleetDemand, key string) error {
	if r.fleetSend == nil || d.Leader == "" || !d.LeaderReady {
		return fmt.Errorf("%w: sole eligible idle leader required", campaign.ErrFleetNotDelivered)
	}
	store, ok := r.sessions.(interface {
		ListSessions(context.Context, domain.ProjectID) ([]domain.SessionRecord, error)
	})
	if !ok {
		return fmt.Errorf("%w: project inventory unavailable", campaign.ErrFleetNotDelivered)
	}
	rows, err := store.ListSessions(ctx, domain.ProjectID(r.projectID))
	if err != nil {
		return fmt.Errorf("%w: project inventory unavailable", campaign.ErrFleetNotDelivered)
	}
	rec, found := r.selectFleetLeader(ctx, rows)
	if !found || string(rec.ID) != d.Leader || rec.Metadata.Model != d.LeaderModel || (rec.Activity.State != domain.ActivityIdle && rec.Activity.State != domain.ActivityWaitingInput) {
		return fmt.Errorf("%w: leader changed or is not idle", campaign.ErrFleetNotDelivered)
	}

	msg := fmt.Sprintf("Fleet release %s. Operator-approved demand reconciliation: %d uncovered open issues, %d failing PR heads, %d PRs awaiting review; %d workers active; %d existing goal recovery candidates. Reconcile live GitHub and all existing sessions/worktrees before any spawn. Reuse recoverable original owners, then provision independent Codex GPT-6 Luna Medium workers/reviewers with Fast off and native /goal only for truly unowned actionable work. Prioritize failed CI and independent reviews. Avoid duplicate assignments, preserve existing threads and goals, honor current admission policy, never close/merge without evidence. Report exact spawned/reused session IDs and issue/PR/head bindings. Do not spawn solely to reach a number.", key, len(d.UncoveredIssues), len(d.FailedPRs), len(d.ReviewPRs), d.Working, len(d.RecoveryCandidates))
	return r.fleetSend(ctx, rec.ID, msg)
}

// ReconcileFleetGoals reads each registered original worker's native goal
// identity; it never writes a new goal or overrides a provider hold.
func (r *campaignRuntime) ReconcileFleetGoals(ctx context.Context, excluded map[string]bool) ([]campaign.NudgeOutcome, error) {
	if r.fleetGoalInventory == nil {
		return nil, errors.New("full-fleet native goal witness unavailable")
	}
	store, ok := r.sessions.(interface {
		ListSessions(context.Context, domain.ProjectID) ([]domain.SessionRecord, error)
	})
	if !ok {
		return nil, errors.New("project roster unavailable")
	}
	rows, err := store.ListSessions(ctx, domain.ProjectID(r.projectID))
	if err != nil {
		return nil, err
	}
	native, err := r.fleetGoalInventory(ctx)
	if err != nil {
		return nil, err
	}
	out := []campaign.NudgeOutcome{}
	for _, s := range rows {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if s.IsTerminated || s.MovedTo != nil || s.Kind != domain.KindWorker || excluded[string(s.ID)] {
			continue
		}
		result := campaign.NudgeOutcome{WorkerID: string(s.ID), SessionID: string(s.ID), IssueID: string(s.IssueID), ThreadID: s.Metadata.ProviderConversationID, Role: "existing"}
		g, ok := native[s.Metadata.ProviderConversationID]
		if s.Harness != domain.HarnessCodex || s.Metadata.Model != "gpt-6-luna" || s.Metadata.Effort != "medium" || !ok || r.adoptionBinding == nil {
			result.Unavailable = true
			result.Detail = "native goal or Luna Medium account identity not verified; no goal created"
		} else if err := r.adoptionBinding(ctx, s.ID); err != nil {
			result.Unavailable = true
			result.Detail = err.Error()
		} else {
			result.GoalID = g.ID
			result.State = g.Status
			result.Preserved = true
			result.Detail = "original native goal UUID independently witnessed; no mutation"
			if g.Status == "blocked" || g.Status == "active" && (s.HibernatedAt != nil || s.Activity.State == domain.ActivityExited || s.Activity.State == domain.ActivityIdle) {
				result.Detail += "; candidate for current orchestrator reconciliation"
			}
		}
		out = append(out, result)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WorkerID < out[j].WorkerID })
	return out, nil
}

func classifyFleetSendError(err error) error {
	var e *apierr.Error
	if errors.As(err, &e) {
		switch e.Code {
		case "SESSION_COMPOSER_BUSY", "SESSION_AWAITING_DECISION", "SESSION_STARTUP_PENDING":
			return fmt.Errorf("%w: %s", campaign.ErrFleetNotDelivered, e.Message)
		}
	}
	return err
}

type fleetGitHubCache struct {
	mu               sync.Mutex
	issues, prs      []fleetRow
	observedAt, next time.Time
	failures         int
}

func runFleetGH(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "gh", args...)
	data, err := cmd.Output()
	if err != nil {
		var x *exec.ExitError
		if errors.As(err, &x) {
			msg := strings.ToLower(string(x.Stderr))
			if strings.Contains(msg, "rate limit") || strings.Contains(msg, "rate_limit") || strings.Contains(msg, "http 429") {
				return nil, errFleetRateLimited
			}
		}
		return nil, errors.New("GitHub inventory query failed")
	}
	return data, nil
}

var errFleetRateLimited = errors.New("GitHub inventory rate limited")

func (c *fleetGitHubCache) read(ctx context.Context, now time.Time, run func(context.Context, ...string) ([]byte, error)) ([]fleetRow, []fleetRow, time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.observedAt.IsZero() && now.Sub(c.observedAt) < 2*time.Minute {
		return c.issues, c.prs, c.observedAt, nil
	}
	if now.Before(c.next) {
		return nil, nil, c.observedAt, fmt.Errorf("GitHub inventory stale; retry after %s", c.next.Format(time.RFC3339))
	}
	var issues, prs []fleetRow
	read := func(dest any, args ...string) error {
		raw, e := run(ctx, args...)
		if e != nil {
			return e
		}
		return json.Unmarshal(raw, dest)
	}
	err := read(&issues, "issue", "list", "-R", "MulattoTech/MJobs", "--state", "open", "--limit", "1000", "--json", "number")
	if err == nil {
		err = read(&prs, "pr", "list", "-R", "MulattoTech/MJobs", "--state", "open", "--limit", "1000", "--json", "number,headRefOid,isDraft,reviewDecision,statusCheckRollup")
	}
	if err == nil && (len(issues) >= 1000 || len(prs) >= 1000) {
		err = errors.New("GitHub inventory truncated")
	}
	if err != nil {
		c.failures++
		delay := time.Minute * time.Duration(1<<min(c.failures, 5))
		if errors.Is(err, errFleetRateLimited) {
			delay = max(delay, 5*time.Minute)
			// GitHub's rate_limit endpoint is read-only and provides the provider reset.
			if raw, e := run(ctx, "api", "rate_limit"); e == nil {
				var result struct {
					Resources map[string]struct {
						Remaining int
						Reset     int64
					}
				}
				if json.Unmarshal(raw, &result) == nil {
					for _, bucket := range []string{"graphql", "core", "search"} {
						if x, ok := result.Resources[bucket]; ok && x.Remaining == 0 {
							delay = max(delay, time.Unix(x.Reset, 0).Sub(now)+time.Second)
						}
					}
				}
			}
		}
		c.next = now.Add(delay)
		return nil, nil, c.observedAt, fmt.Errorf("%w; retry after %s", err, c.next.Format(time.RFC3339))
	}
	c.issues, c.prs, c.observedAt, c.failures, c.next = issues, prs, now, 0, time.Time{}
	return issues, prs, now, nil
}
