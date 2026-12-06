package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/campaign"
	"os/exec"
	"sort"
	"strings"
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
	leaders := 0
	for _, s := range rows {
		if s.IsTerminated || s.MovedTo != nil {
			continue
		}
		if s.Kind == domain.KindOrchestrator {
			leaders++
			if s.Harness == domain.HarnessAgy && s.Metadata.Model == "gemini-4-hydrogen-medium" {
				d.Leader = string(s.ID)
				d.LeaderReady = s.Activity.State == domain.ActivityIdle
			}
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
	if leaders != 1 {
		d.LeaderReady = false
		d.Leader = ""
	}
	var issues, prs []fleetRow
	read := func(dest any, args ...string) error {
		raw, e := exec.CommandContext(ctx, "gh", args...).Output()
		if e != nil {
			return errors.New("GitHub inventory query failed")
		}
		return json.Unmarshal(raw, dest)
	}
	if err = read(&issues, "issue", "list", "-R", "MulattoTech/MJobs", "--state", "open", "--limit", "1000", "--json", "number"); err != nil {
		return d, err
	}
	if err = read(&prs, "pr", "list", "-R", "MulattoTech/MJobs", "--state", "open", "--limit", "1000", "--json", "number,headRefOid,isDraft,reviewDecision,statusCheckRollup"); err != nil {
		return d, err
	}
	if len(issues) >= 1000 || len(prs) >= 1000 {
		return d, errors.New("GitHub inventory truncated; release held")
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
func (r *campaignRuntime) ReleaseFleet(ctx context.Context, d campaign.FleetDemand, key string) error {
	if r.fleetSend == nil || d.Leader == "" || !d.LeaderReady {
		return fmt.Errorf("%w: sole idle Hydrogen leader required", campaign.ErrFleetNotDelivered)
	}
	rec, found, err := r.sessions.GetSession(ctx, domain.SessionID(d.Leader))
	if err != nil || !found || rec.IsTerminated || rec.ProjectID != domain.ProjectID(r.projectID) || rec.Kind != domain.KindOrchestrator || rec.Harness != domain.HarnessAgy || rec.Metadata.Model != "gemini-4-hydrogen-medium" || rec.Activity.State != domain.ActivityIdle {
		return fmt.Errorf("%w: Hydrogen leader changed or is not idle", campaign.ErrFleetNotDelivered)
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
				result.Detail += "; candidate for Hydrogen reconciliation"
			}
		}
		out = append(out, result)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WorkerID < out[j].WorkerID })
	return out, nil
}
