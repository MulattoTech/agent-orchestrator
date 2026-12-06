package codexappserver

import (
	"context"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/codexappserver/codexproto"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type codexGoalOrigin string

const codexGoalOriginAutomatic codexGoalOrigin = "automatic"

// codexThreadGoalSetParams carries the 0.172.0 app-server origin field, which
// is not yet represented in the repository's generated protocol package.
type codexThreadGoalSetParams struct {
	Objective *string                      `json:"objective,omitempty"`
	Status    *codexproto.ThreadGoalStatus `json:"status,omitempty"`
	ThreadID  string                       `json:"threadId"`
	Origin    codexGoalOrigin              `json:"origin"`
}

// GetNativeGoal reads the goal attached to this controller's exact Codex thread.
func (c *conversation) GetNativeGoal(ctx context.Context, threadID string) (*ports.NativeGoal, error) {
	if threadID == "" || threadID != c.threadID {
		return nil, fmt.Errorf("native goal thread mismatch")
	}
	var response codexproto.ThreadGoalGetResponse
	if err := c.conn.request(ctx, codexproto.MethodThreadGoalGet, codexproto.ThreadGoalGetParams{ThreadID: threadID}, &response); err != nil {
		return nil, err
	}
	if response.Goal == nil {
		return nil, nil
	}
	return &ports.NativeGoal{ThreadID: response.Goal.ThreadID, Objective: response.Goal.Objective, Status: string(response.Goal.Status)}, nil
}

// SetNativeGoal uses the provider's native goal API; it never starts a turn.
func (c *conversation) SetNativeGoal(ctx context.Context, threadID, objective, status string) error {
	if threadID == "" || threadID != c.threadID {
		return fmt.Errorf("native goal thread mismatch")
	}
	goalStatus := codexproto.ThreadGoalStatus(status)
	if goalStatus != codexproto.ThreadGoalStatusActive && goalStatus != codexproto.ThreadGoalStatusPaused {
		return fmt.Errorf("unsupported native goal status %q", status)
	}
	var response codexproto.ThreadGoalSetResponse
	if err := c.conn.request(ctx, codexproto.MethodThreadGoalSet, codexThreadGoalSetParams{
		ThreadID: threadID, Objective: &objective, Status: &goalStatus, Origin: codexGoalOriginAutomatic,
	}, &response); err != nil {
		return err
	}
	if response.Goal.ThreadID != threadID || response.Goal.Objective != objective || response.Goal.Status != goalStatus {
		return fmt.Errorf("native goal set response did not match requested thread, objective, and status")
	}
	return nil
}

var _ ports.NativeGoalController = (*conversation)(nil)

// ReactivateBlockedNativeGoal issues a status-only user-requested transition.
// Never send objective or tokenBudget: those are original goal identity data.
func (c *conversation) ReactivateBlockedNativeGoal(ctx context.Context, thread, objective string) error {
	if thread == "" || thread != c.threadID {
		return fmt.Errorf("native goal thread mismatch")
	}
	before, err := c.GetNativeGoal(ctx, thread)
	if err != nil {
		return err
	}
	if before == nil || before.Objective != objective || before.Status != "blocked" {
		return fmt.Errorf("native goal is not the expected blocked goal")
	}
	status := codexproto.ThreadGoalStatusActive
	var response codexproto.ThreadGoalSetResponse
	if err = c.conn.request(ctx, codexproto.MethodThreadGoalSet, codexThreadGoalSetParams{ThreadID: thread, Status: &status, Origin: codexGoalOrigin("user")}, &response); err != nil {
		return err
	}
	if response.Goal.ThreadID != thread || response.Goal.Objective != objective || response.Goal.Status != status {
		return fmt.Errorf("status-only native goal response mismatch")
	}
	return nil
}
