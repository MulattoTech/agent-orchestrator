package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/campaign"
	chatsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
)

type campaignSessionReader interface {
	GetSession(context.Context, domain.SessionID) (domain.SessionRecord, bool, error)
}

type campaignNativeGoalNudger interface {
	NudgeNativeGoal(context.Context, domain.SessionID, string, string, bool) (ports.NativeGoalNudgeResult, error)
}

type campaignRuntime struct {
	projectID          string
	sessions           campaignSessionReader
	chat               *chatsvc.Service
	goals              campaignNativeGoalNudger
	resumeExited       func(context.Context, domain.SessionID, string, string, string) error
	adoptionPolicy     func(context.Context, string) error
	fleetSend          func(context.Context, domain.SessionID, string) error
	fleetLeaderBinding func(context.Context, domain.SessionID) error
	fleetGoalInventory func(context.Context) (map[string]nativeGoalWitness, error)
	fleetGitHub        fleetGitHubCache
	fleetBoard         func(context.Context) ([]campaign.BoardCard, error)
	limitsRead         func(context.Context) (bool, error)
	limitsSet          func(context.Context, bool) error
	adoptionWitness    func(context.Context, string) (nativeGoalWitness, bool, error)
	adoptionBinding    func(context.Context, domain.SessionID) error
}

func newCampaignRuntime(projectID string, sessions campaignSessionReader, chatSvc *chatsvc.Service) *campaignRuntime {
	return &campaignRuntime{projectID: projectID, sessions: sessions, chat: chatSvc, goals: chatSvc}
}

var errCampaignControllerUnavailable = errors.New("campaign worker has no matching live AO controller")

func (r *campaignRuntime) registeredSession(ctx context.Context, binding campaign.Binding) (domain.SessionRecord, error) {
	return r.registeredSessionAllowSleep(ctx, binding, false)
}
func (r *campaignRuntime) registeredSessionAllowSleep(ctx context.Context, binding campaign.Binding, allowSleep bool) (domain.SessionRecord, error) {
	if r == nil || r.projectID == "" || r.sessions == nil || r.chat == nil {
		return domain.SessionRecord{}, errors.New("campaign runtime is not configured")
	}
	if (binding.ProjectID != "" && binding.ProjectID != r.projectID) || binding.CampaignID == "" ||
		binding.SessionID == "" || binding.ThreadID == "" {
		return domain.SessionRecord{}, errors.New("campaign worker binding is incomplete or out of project scope")
	}
	record, found, err := r.sessions.GetSession(ctx, domain.SessionID(binding.SessionID))
	if err != nil {
		return domain.SessionRecord{}, fmt.Errorf("read campaign worker session: %w", err)
	}
	if !found || record.ID != domain.SessionID(binding.SessionID) || string(record.ProjectID) != r.projectID ||
		domain.NormalizeSessionMode(record.Mode) != domain.SessionModeChat || record.IsTerminated ||
		(!allowSleep && record.HibernatedAt != nil) || record.MovedTo != nil ||
		record.ProvisionState.WithDefault() != domain.SessionProvisionReady ||
		record.Metadata.ProviderConversationID != binding.ThreadID || record.Metadata.ControllerGeneration == "" {
		return domain.SessionRecord{}, errors.New("campaign worker registration no longer matches its AO project, session, or provider thread")
	}
	return record, nil
}

func (r *campaignRuntime) bindingSession(ctx context.Context, binding campaign.Binding) (domain.SessionRecord, error) {
	record, err := r.registeredSession(ctx, binding)
	if err != nil {
		return domain.SessionRecord{}, err
	}
	controller, err := r.chat.Controller(record.ID)
	if err != nil || controller == nil || !r.chat.HasLiveChatController(record.ID) ||
		controller.Generation() != record.Metadata.ControllerGeneration ||
		controller.ProviderConversationID() != binding.ThreadID {
		return domain.SessionRecord{}, errCampaignControllerUnavailable
	}
	return record, nil
}

func (r *campaignRuntime) RecoverExitedController(ctx context.Context, binding campaign.Binding) error {
	if _, err := r.bindingSession(ctx, binding); !errors.Is(err, errCampaignControllerUnavailable) {
		return err // already live, or the exact binding cannot be proven
	}
	record, err := r.registeredSession(ctx, binding)
	if err != nil {
		return err
	}
	if r.resumeExited == nil {
		return errCampaignControllerUnavailable
	}
	if err := r.resumeExited(ctx, record.ID, r.projectID, binding.ThreadID, record.Metadata.ControllerGeneration); err != nil {
		return err
	}
	_, err = r.bindingSession(ctx, binding)
	return err
}

func (r *campaignRuntime) Observe(ctx context.Context, binding campaign.Binding) (campaign.Observation, error) {
	obs := campaign.Observation{State: campaign.Blocked, IssueID: binding.IssueID, SessionID: binding.SessionID, ThreadID: binding.ThreadID, DispatchToken: binding.DispatchToken}
	record, err := r.bindingSession(ctx, binding)
	if err != nil {
		obs.ControllerUnavailable = errors.Is(err, errCampaignControllerUnavailable)
		obs.Detail = err.Error()
		return obs, nil
	}
	if binding.DispatchToken == "" {
		obs.State = campaign.Standby
		obs.Detail = "No campaign dispatch token is assigned; worker is not counted as working."
		return obs, nil
	}
	snapshot, err := r.chat.Snapshot(ctx, record.ID)
	if err != nil {
		obs.Detail = fmt.Sprintf("read AO conversation: %v", err)
		return obs, nil
	}
	message, turn := campaignTurnForToken(snapshot, binding.DispatchToken)
	if message == nil || turn == nil {
		obs.State = campaign.Standby
		obs.Detail = "No durable AO turn matches this campaign dispatch token; worker is not counted as working."
		return obs, nil
	}
	if turn.ProviderTurnID == "" {
		if turn.State == domain.TurnStateQueued {
			obs.State = campaign.Standby
			obs.Detail = "The exact campaign turn is queued and has no provider turn id; it is not counted as working."
			return obs, nil
		}
		obs.State = campaign.Blocked
		obs.Detail = "The exact campaign turn has no provider turn id, so active work cannot be verified."
		return obs, nil
	}
	if turn.State == domain.TurnStateRunning {
		for _, activity := range snapshot.Activities {
			if activity.TurnID == turn.ID && activity.Status == domain.ActivityStatusPending &&
				(activity.Kind == domain.ActivityKindApproval || activity.Kind == domain.ActivityKindUserInput) {
				obs.State = campaign.Blocked
				obs.Detail = "The exact campaign turn is waiting for an approval or user answer."
				return obs, nil
			}
		}
		if snapshot.Controller != ports.ChatControllerBusy {
			obs.State = campaign.Blocked
			obs.Detail = fmt.Sprintf("AO turn %s is running, but its controller is %s; active provider work is not verified.", turn.ProviderTurnID, snapshot.Controller)
			return obs, nil
		}
		obs.State = campaign.Working
		obs.Detail = "The exact token-matched AO turn is running with a provider turn id on the live controller."
		return obs, nil
	}
	switch turn.State {
	case domain.TurnStateCompleted:
		obs.State = campaign.Finished
		obs.Detail = "The assigned provider turn completed; issue acceptance remains unverified without checked acceptance evidence."
	case domain.TurnStateFailed, domain.TurnStateInterrupted, domain.TurnStateCancelled:
		obs.State = campaign.Blocked
		obs.Detail = strings.TrimSpace(string(turn.State) + ": " + turn.ErrorMessage)
	case domain.TurnStateRecovered:
		obs.State = campaign.Blocked
		obs.Detail = "AO recovered the turn without a portable provider outcome; acceptance was not established."
	default:
		obs.State = campaign.Standby
		obs.Detail = fmt.Sprintf("The exact campaign turn is %s and is not active provider work.", turn.State)
	}
	return obs, nil
}

func campaignTurnForToken(snapshot chatsvc.Snapshot, token string) (*domain.ConversationMessage, *domain.ConversationTurn) {
	clientID := "campaign:" + token
	for i := range snapshot.Messages {
		message := &snapshot.Messages[i]
		if message.ClientMessageID != clientID || message.Role != domain.MessageRoleUser || message.TurnID == "" {
			continue
		}
		for j := range snapshot.Turns {
			if snapshot.Turns[j].ID == message.TurnID && snapshot.Turns[j].ConversationID == message.ConversationID {
				return message, &snapshot.Turns[j]
			}
		}
	}
	return nil, nil
}

func (r *campaignRuntime) Dispatch(ctx context.Context, request campaign.DispatchRequest) (campaign.DispatchResult, error) {
	result := campaign.DispatchResult{SessionID: request.SessionID, ThreadID: request.ThreadID, Token: request.Token, State: campaign.Blocked}
	if r == nil || request.ProjectID != r.projectID || request.CampaignID == "" || request.IssueID == "" ||
		request.WorkerID == "" || request.Role == "" || request.Token == "" || strings.TrimSpace(request.Objective) == "" {
		result.Detail = "Campaign dispatch request is incomplete or outside the registered project."
		return result, nil
	}
	binding := campaign.Binding{
		ProjectID: request.ProjectID, CampaignID: request.CampaignID, WorkerID: request.WorkerID,
		Role: request.Role, SessionID: request.SessionID, ThreadID: request.ThreadID,
		IssueID: request.IssueID, DispatchToken: request.Token,
	}
	if _, err := r.bindingSession(ctx, binding); err != nil {
		result.Detail = err.Error()
		return result, nil
	}
	text := strings.TrimSpace(request.Objective)
	turn, err := r.chat.SendCampaignTurn(ctx, r.projectID, domain.SessionID(request.SessionID), request.ThreadID,
		mustControllerGeneration(ctx, r.sessions, request.SessionID), request.Token, text)
	if err != nil {
		result.Detail = fmt.Sprintf("AO refused campaign dispatch: %v", err)
		return result, nil
	}
	// A retry of a token already durably delivered may return no new turn. It is
	// accepted only when readback proves that same token still maps to an AO turn.
	observation, observeErr := r.Observe(ctx, binding)
	if observeErr != nil {
		return result, observeErr
	}
	if turn.ID == "" && observation.State == campaign.Standby {
		result.Detail = "AO returned no new turn and token readback found no delivered campaign turn."
		return result, nil
	}
	if observation.State == campaign.Standby {
		result.Detail = "AO did not confirm an active provider turn for this campaign token: " + observation.Detail
		return result, nil
	}
	result.Accepted = true
	result.State = observation.State
	result.Detail = observation.Detail
	return result, nil
}

func mustControllerGeneration(ctx context.Context, sessions campaignSessionReader, sessionID string) string {
	record, found, err := sessions.GetSession(ctx, domain.SessionID(sessionID))
	if err != nil || !found {
		return ""
	}
	return record.Metadata.ControllerGeneration
}

func (r *campaignRuntime) Nudge(ctx context.Context, binding campaign.Binding, objective string, paused bool) (campaign.NudgeResult, error) {
	if _, err := r.bindingSession(ctx, binding); err != nil {
		return campaign.NudgeResult{}, err
	}
	if r.goals == nil {
		return campaign.NudgeResult{}, errors.New("native Codex goal service is unavailable")
	}
	result, err := r.goals.NudgeNativeGoal(ctx, domain.SessionID(binding.SessionID), binding.ThreadID, objective, paused)
	if err != nil {
		return campaign.NudgeResult{}, err
	}
	detail := "Verified the existing native goal."
	if result.Changed {
		detail = "Set and read back the native goal."
	}
	return campaign.NudgeResult{Changed: result.Changed, Goal: result.Objective, State: result.Status, Detail: detail}, nil
}

// Pinned goals are observed independently of controller liveness. Sleeping
// blocked/paused/completed goals are preserved, never implicitly reactivated.
func (r *campaignRuntime) ObserveExisting(ctx context.Context, b campaign.Binding) (campaign.Observation, error) {
	o := campaign.Observation{SessionID: b.SessionID, ThreadID: b.ThreadID, IssueID: b.IssueID, State: campaign.Blocked}
	record, err := r.registeredSessionAllowSleep(ctx, b, true)
	if err != nil {
		return o, err
	}
	if record.Kind != domain.KindWorker || record.Harness != domain.HarnessCodex || string(record.IssueID) != b.IssueID {
		return o, errors.New("adopted worker ownership no longer matches")
	}
	if r.adoptionBinding == nil {
		return o, errors.New("adoption account binding verifier unavailable")
	}
	if err = r.adoptionBinding(ctx, record.ID); err != nil {
		return o, err
	}
	if b.AdoptionGoalID != "" {
		if r.adoptionWitness == nil {
			return o, errors.New("native goal witness unavailable")
		}
		w, found, e := r.adoptionWitness(ctx, b.ThreadID)
		if e != nil {
			return o, e
		}
		if !found || w.ID != b.AdoptionGoalID || w.Objective != b.AdoptionObjective {
			return o, errors.New("pinned native goal UUID/objective mismatch")
		}
		o.AdoptedGoalID = w.ID
		o.AdoptedGoalStatus = w.Status
		switch w.Status {
		case "blocked", "paused", "complete":
			if w.Status == "complete" {
				o.State = campaign.Finished
			} else if w.Status == "paused" {
				o.State = campaign.Standby
			}
			o.Detail = "native goal " + w.Status + "; original UUID preserved; no automatic state change"
			if record.HibernatedAt != nil {
				o.Detail += " (hibernated)"
			}
			return o, nil
		case "active":
		default:
			return o, fmt.Errorf("unsupported native goal status %q", w.Status)
		}
	}
	if record.HibernatedAt != nil {
		o.RecoveryEligible = b.AdoptionGoalID != "" && o.AdoptedGoalStatus == "active"
		return o, errors.New("hibernated active native goal requires exact-thread wake")
	}
	if _, err = r.bindingSession(ctx, b); err != nil {
		o.RecoveryEligible = errors.Is(err, errCampaignControllerUnavailable) && (record.Activity.State == domain.ActivityExited || record.Activity.State == domain.ActivityIdle) && o.AdoptedGoalStatus == "active"
		return o, err
	}
	snap, err := r.chat.Snapshot(ctx, record.ID)
	if err != nil {
		return o, err
	}
	if record.Activity.State == domain.ActivityActive && snap.Controller == ports.ChatControllerBusy {
		o.State = campaign.Working
		o.Detail = "existing active controller verified"
	} else {
		o.State = campaign.Standby
		o.Detail = "existing native controller attached; waiting for provider activity"
	}
	return o, nil
}
func (r *campaignRuntime) ActiveExistingWorkers(ctx context.Context) (int, error) {
	store, ok := r.sessions.(interface {
		ListSessions(context.Context, domain.ProjectID) ([]domain.SessionRecord, error)
	})
	if !ok {
		return 0, errors.New("project roster unavailable")
	}
	records, err := store.ListSessions(ctx, domain.ProjectID(r.projectID))
	if err != nil {
		return 0, err
	}
	count := 0
	for _, record := range records {
		if record.Kind == domain.KindWorker && !record.IsTerminated && record.Activity.State == domain.ActivityActive {
			count++
		}
	}
	return count, nil
}
func (r *campaignRuntime) NudgeExisting(ctx context.Context, b campaign.Binding, objective string, limit int) (campaign.NudgeResult, error) {
	o, err := r.ObserveExisting(ctx, b)
	if err != nil || (o.State != campaign.Working && !(o.AdoptedGoalID != "" && o.AdoptedGoalStatus == "active")) {
		return campaign.NudgeResult{}, errors.New("adopted worker is not verified active or attached to its pinned active goal")
	}
	count, err := r.ActiveExistingWorkers(ctx)
	if err != nil || (limit > 0 && count > limit) || (count < 1 && b.AdoptionGoalID == "") {
		return campaign.NudgeResult{}, errors.New("project active worker capacity unavailable or exceeded")
	}
	if r.adoptionBinding == nil {
		return campaign.NudgeResult{}, errors.New("adoption account binding verifier unavailable")
	}
	if err := r.adoptionBinding(ctx, domain.SessionID(b.SessionID)); err != nil {
		return campaign.NudgeResult{}, err
	}
	if err := r.AuthorizeAdoption(ctx); err != nil {
		return campaign.NudgeResult{}, err
	}
	if r.adoptionWitness == nil {
		return campaign.NudgeResult{}, errors.New("native goal witness unavailable")
	}
	before, found, err := r.adoptionWitness(ctx, b.ThreadID)
	if err != nil {
		return campaign.NudgeResult{}, err
	}
	native, err := r.chat.ReadNativeGoal(ctx, domain.SessionID(b.SessionID), b.ThreadID)
	if err != nil {
		return campaign.NudgeResult{}, err
	}
	if found {
		if native == nil || native.Objective != before.Objective || native.Status != before.Status || (b.AdoptionGoalID != "" && b.AdoptionGoalID != before.ID) {
			return campaign.NudgeResult{}, errors.New("native goal identity or readback mismatch")
		}
		return campaign.NudgeResult{GoalID: before.ID, Goal: before.Objective, State: before.Status, Detail: "native provider and persistent goal UUID agree; preserved"}, nil
	}
	if native != nil || b.AdoptionGoalID != "" || !b.AllowMissingGoal {
		return campaign.NudgeResult{}, errors.New("missing goal lacks explicit approved ownership or native absence proof")
	}
	result, err := r.Nudge(ctx, b, objective, false)
	if err != nil {
		return campaign.NudgeResult{}, err
	}
	after, found, err := r.adoptionWitness(ctx, b.ThreadID)
	if err != nil || !found || after.Objective != result.Goal || after.Status != result.State {
		return campaign.NudgeResult{}, errors.New("native goal write could not be independently witnessed; do not retry blindly")
	}
	result.GoalID = after.ID
	return result, nil
}

// The caller must wire a qualified, instance- and account-bound budget/admission policy.
// Missing policy is a hard hold, not implicit permission to create new active goals.
func (r *campaignRuntime) AuthorizeAdoption(ctx context.Context) error {
	if r == nil || r.adoptionPolicy == nil {
		return errors.New("API account budget and project admission policy not qualified")
	}
	return r.adoptionPolicy(ctx, r.projectID)
}

// Recover only an explicitly adopted, still-active native goal on an exited original thread.
func (r *campaignRuntime) RecoverExisting(ctx context.Context, b campaign.Binding) error {
	if r.adoptionBinding == nil {
		return errors.New("adoption account binding verifier unavailable")
	}
	if err := r.adoptionBinding(ctx, domain.SessionID(b.SessionID)); err != nil {
		return err
	}
	if err := r.AuthorizeAdoption(ctx); err != nil {
		return err
	}
	if r.adoptionWitness == nil || b.AdoptionGoalID == "" {
		return errors.New("recovery requires a pinned native goal UUID")
	}
	record, err := r.registeredSessionAllowSleep(ctx, b, true)
	if err != nil {
		return err
	}
	if record.Kind != domain.KindWorker || record.Harness != domain.HarnessCodex || string(record.IssueID) != b.IssueID || (record.HibernatedAt == nil && record.Activity.State != domain.ActivityExited && record.Activity.State != domain.ActivityIdle) {
		return errors.New("worker is not an eligible sleeping or exited assignment")
	}
	w, found, err := r.adoptionWitness(ctx, b.ThreadID)
	if err != nil || !found || w.ID != b.AdoptionGoalID || w.Objective != b.AdoptionObjective || w.Status != "active" {
		return errors.New("original active goal UUID/objective cannot be proved")
	}
	if r.chat.HasLiveChatController(record.ID) {
		return errors.New("recovery refused: controller is already live")
	}
	if r.resumeExited == nil {
		return errors.New("native recovery manager is not wired")
	}
	recoveryCtx := ports.WithCampaignActiveGoalRecovery(ctx, ports.CampaignActiveGoalRecovery{ThreadID: b.ThreadID, Objective: w.Objective, GoalID: w.ID})
	if err = r.resumeExited(recoveryCtx, record.ID, r.projectID, b.ThreadID, record.Metadata.ControllerGeneration); err != nil {
		return fmt.Errorf("strict native wake/resume: %w", err)
	}
	if _, err = r.bindingSession(ctx, b); err != nil {
		return fmt.Errorf("recovered controller identity: %w", err)
	}
	native, err := r.chat.ReadNativeGoal(ctx, record.ID, b.ThreadID)
	if err != nil {
		return fmt.Errorf("recovered controller goal readback: %w", err)
	}
	after, found, err := r.adoptionWitness(ctx, b.ThreadID)
	if err != nil || !found || after.ID != w.ID || native == nil || native.Objective != after.Objective || native.Status != after.Status || after.Objective != w.Objective {
		return errors.New("same-thread recovery goal continuity unverified")
	}
	return nil
}

func (r *campaignRuntime) AttemptBlockedRecovery(ctx context.Context, b campaign.Binding) error {
	if r.adoptionBinding == nil || r.adoptionWitness == nil || b.AdoptionGoalID == "" {
		return errors.New("pinned goal and account witness required")
	}
	if err := r.AuthorizeAdoption(ctx); err != nil {
		return err
	}
	rec, err := r.registeredSessionAllowSleep(ctx, b, true)
	if err != nil {
		return err
	}
	if rec.Kind != domain.KindWorker || rec.Harness != domain.HarnessCodex || string(rec.IssueID) != b.IssueID || rec.Metadata.Model != "gpt-6-luna" {
		return errors.New("worker issue/model identity mismatch")
	}
	if err = r.adoptionBinding(ctx, rec.ID); err != nil {
		return err
	}
	goal, found, err := r.adoptionWitness(ctx, b.ThreadID)
	if err != nil || !found || goal.ID != b.AdoptionGoalID || goal.Objective != b.AdoptionObjective {
		return errors.New("original goal identity mismatch")
	}
	if goal.Status == "active" {
		if _, err = r.bindingSession(ctx, b); err == nil {
			return nil
		}
		return r.RecoverExisting(ctx, b)
	}
	if goal.Status != "blocked" {
		return fmt.Errorf("native goal is %s; explicit blocked retry will not override it", goal.Status)
	}
	if rec.Activity.State != domain.ActivityIdle && rec.Activity.State != domain.ActivityExited {
		return errors.New("worker is not idle or exited; no interruption permitted")
	}
	if !r.chat.HasLiveChatController(rec.ID) {
		if r.resumeExited == nil {
			return errors.New("native recovery manager unavailable")
		}
		if err = r.resumeExited(ctx, rec.ID, r.projectID, b.ThreadID, rec.Metadata.ControllerGeneration); err != nil {
			return fmt.Errorf("strict same-thread wake: %w", err)
		}
	}
	if _, err = r.bindingSession(ctx, b); err != nil {
		return err
	}
	return r.chat.RetryBlockedNativeGoal(ctx, rec.ID, b.ThreadID, b.AdoptionObjective, func(ctx context.Context, status string) error {
		w, ok, e := r.adoptionWitness(ctx, b.ThreadID)
		if e != nil || !ok || w.ID != goal.ID || w.Objective != goal.Objective || w.Status != status {
			return fmt.Errorf("native goal UUID/objective/status witness failed (expected %s); inspect before retrying", status)
		}
		return nil
	})
}

func (r *campaignRuntime) LimitsUnrestricted(ctx context.Context) (bool, error) {
	if r.limitsRead == nil {
		return false, nil
	}
	return r.limitsRead(ctx)
}
func (r *campaignRuntime) SetLimitsUnrestricted(ctx context.Context, enable bool) error {
	if r.limitsSet == nil {
		return errors.New("local limit control unavailable")
	}
	return r.limitsSet(ctx, enable)
}
