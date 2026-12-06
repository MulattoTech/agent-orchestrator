package chat

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var ErrNativeGoalUnavailable = errors.New("native goal unavailable for session")

const nativeGoalObjectiveLimit = 4000
const nativeGoalObjectiveSuffix = "\nUse the full assignment and acceptance criteria in the campaign dispatch."

func boundedNativeGoalObjective(objective string) string {
	if len(objective) <= nativeGoalObjectiveLimit {
		return objective
	}
	end := nativeGoalObjectiveLimit - len(nativeGoalObjectiveSuffix)
	for !utf8.RuneStart(objective[end]) {
		end--
	}
	return strings.TrimSpace(objective[:end]) + nativeGoalObjectiveSuffix
}

// NudgeNativeGoal fills an absent goal on an AO-managed Codex worker session.
// Existing goals, including paused or completed goals, are returned unchanged.
func (s *Service) NudgeNativeGoal(ctx context.Context, id domain.SessionID, expectedThreadID string, objective string, paused bool) (ports.NativeGoalNudgeResult, error) {
	objective = strings.TrimSpace(objective)
	if id == "" || expectedThreadID == "" || objective == "" {
		return ports.NativeGoalNudgeResult{}, fmt.Errorf("session, thread, and objective are required")
	}
	if s.sessions == nil {
		return ports.NativeGoalNudgeResult{}, ErrNativeGoalUnavailable
	}
	record, found, err := s.sessions.GetSession(ctx, id)
	if err != nil {
		return ports.NativeGoalNudgeResult{}, err
	}
	if !found || record.ID != id || record.Harness != domain.HarnessCodex || domain.NormalizeSessionMode(record.Mode) != domain.SessionModeChat || record.IsTerminated {
		return ports.NativeGoalNudgeResult{}, ErrNativeGoalUnavailable
	}
	controller, err := s.Controller(id)
	if err != nil {
		return ports.NativeGoalNudgeResult{}, ErrNativeGoalUnavailable
	}
	owner := domain.SessionConversationOwner(id)
	s.mu.RLock()
	owned := s.ownerControllers[owner] == controller && s.controllers[id] == controller
	s.mu.RUnlock()
	if !owned || controller.sessionID != id || controller.harness != domain.HarnessCodex ||
		controller.conversation.Scope != domain.ConversationScopeSession || controller.conversation.SessionID != id ||
		controller.State() == ports.ChatControllerStopped {
		return ports.NativeGoalNudgeResult{}, ErrNativeGoalUnavailable
	}
	goalController, ok := controller.conv.(ports.NativeGoalController)
	if !ok || controller.conv.ProviderConversationID() != expectedThreadID {
		return ports.NativeGoalNudgeResult{}, ErrNativeGoalUnavailable
	}

	// Share the controller's provider mutation lock so a concurrent nudge or
	// turn cannot interleave between the absence read and the native set.
	controller.sendMu.Lock()
	defer controller.sendMu.Unlock()
	if controller.State() == ports.ChatControllerStopped {
		return ports.NativeGoalNudgeResult{}, ErrNativeGoalUnavailable
	}

	current, err := goalController.GetNativeGoal(ctx, expectedThreadID)
	if err != nil {
		return ports.NativeGoalNudgeResult{}, err
	}
	if current != nil {
		if current.ThreadID != expectedThreadID {
			return ports.NativeGoalNudgeResult{}, fmt.Errorf("provider returned a goal for a different thread")
		}
		return ports.NativeGoalNudgeResult{ThreadID: current.ThreadID, Objective: current.Objective, Status: current.Status}, nil
	}
	objective = boundedNativeGoalObjective(objective)
	status := "active"
	if paused {
		status = "paused"
	}
	if controller.providerAdmission != nil && !paused {
		release, err := controller.providerAdmission(ctx, id)
		if err != nil {
			return ports.NativeGoalNudgeResult{}, err
		}
		defer release()
	}
	if err := goalController.SetNativeGoal(ctx, expectedThreadID, objective, status); err != nil {
		// A failed write may have reached the provider. Return the error and let a
		// later nudge read native state before considering any further write.
		return ports.NativeGoalNudgeResult{}, err
	}
	verified, err := goalController.GetNativeGoal(ctx, expectedThreadID)
	if err != nil {
		return ports.NativeGoalNudgeResult{}, err
	}
	if verified == nil || verified.ThreadID != expectedThreadID || verified.Objective != objective || verified.Status != status {
		return ports.NativeGoalNudgeResult{}, fmt.Errorf("native goal verification mismatch")
	}
	return ports.NativeGoalNudgeResult{ThreadID: verified.ThreadID, Objective: verified.Objective, Status: verified.Status, Changed: true}, nil
}

func (s *Service) ReadNativeGoal(ctx context.Context, id domain.SessionID, thread string) (*ports.NativeGoal, error) {
	if id == "" || thread == "" || s.sessions == nil {
		return nil, ErrNativeGoalUnavailable
	}
	rec, found, err := s.sessions.GetSession(ctx, id)
	if err != nil {
		return nil, err
	}
	if !found || rec.IsTerminated || rec.Harness != domain.HarnessCodex || domain.NormalizeSessionMode(rec.Mode) != domain.SessionModeChat {
		return nil, ErrNativeGoalUnavailable
	}
	c, err := s.Controller(id)
	if err != nil {
		return nil, ErrNativeGoalUnavailable
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	s.mu.RLock()
	owned := s.controllers[id] == c && s.ownerControllers[domain.SessionConversationOwner(id)] == c
	s.mu.RUnlock()
	if !owned || c.sessionID != id || c.harness != domain.HarnessCodex || c.conversation.Scope != domain.ConversationScopeSession || c.conversation.SessionID != id || c.State() == ports.ChatControllerStopped || c.conv.ProviderConversationID() != thread || (rec.Metadata.ControllerGeneration != "" && c.Generation() != rec.Metadata.ControllerGeneration) {
		return nil, ErrNativeGoalUnavailable
	}
	gc, ok := c.conv.(ports.NativeGoalController)
	if !ok {
		return nil, ErrNativeGoalUnavailable
	}
	g, err := gc.GetNativeGoal(ctx, thread)
	if err != nil {
		return nil, err
	}
	if g != nil && g.ThreadID != thread {
		return nil, ErrNativeGoalUnavailable
	}
	return g, nil
}

// RetryBlockedNativeGoal is explicitly operator-triggered. Reserve shared
// admission until the native write and independent UUID witness have finished.
func (s *Service) RetryBlockedNativeGoal(ctx context.Context, id domain.SessionID, thread, objective string, witness func(context.Context, string) error) error {
	if s.sessions == nil || witness == nil || id == "" || thread == "" || objective == "" {
		return ErrNativeGoalUnavailable
	}
	rec, found, err := s.sessions.GetSession(ctx, id)
	if err != nil {
		return err
	}
	if !found || rec.ID != id || rec.Kind != domain.KindWorker || rec.Harness != domain.HarnessCodex || rec.IsTerminated || rec.Metadata.ProviderConversationID != thread {
		return ErrNativeGoalUnavailable
	}
	c, err := s.Controller(id)
	if err != nil {
		return err
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	s.mu.RLock()
	owned := s.controllers[id] == c && s.ownerControllers[domain.SessionConversationOwner(id)] == c
	s.mu.RUnlock()
	if !owned || c.sessionID != id || c.harness != domain.HarnessCodex || c.conversation.Scope != domain.ConversationScopeSession || c.conversation.SessionID != id || c.conv.ProviderConversationID() != thread || c.Generation() != rec.Metadata.ControllerGeneration || c.State() != ports.ChatControllerReady {
		return fmt.Errorf("exact idle controller not verified")
	}
	if c.providerAdmission == nil {
		return fmt.Errorf("shared worker admission unavailable")
	}
	release, err := c.providerAdmission(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	if err = witness(ctx, "blocked"); err != nil {
		return err
	}
	native, ok := c.conv.(interface {
		ReactivateBlockedNativeGoal(context.Context, string, string) error
	})
	if !ok {
		return fmt.Errorf("provider status-only recovery unavailable")
	}
	if err = native.ReactivateBlockedNativeGoal(ctx, thread, objective); err != nil {
		return err
	}
	return witness(ctx, "active")
}
