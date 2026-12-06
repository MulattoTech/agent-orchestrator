package chat

import (
	"context"
	"errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"testing"
)

func TestNativeGoalAdmissionPreservesExistingAndHoldsMissing(t *testing.T) {
	conv := &nativeGoalFakeConversation{threadID: "thread-1", goal: &ports.NativeGoal{ThreadID: "thread-1", Objective: "original", Status: "active"}}
	svc := newNativeGoalService(conv)
	c, _ := svc.Controller("worker-1")
	c.providerAdmission = func(context.Context, domain.SessionID) (func(), error) { return nil, errors.New("admission hold") }
	g, err := svc.ReadNativeGoal(context.Background(), "worker-1", "thread-1")
	if err != nil || g == nil || g.Objective != "original" {
		t.Fatal("existing goal read failed")
	}
	v, err := svc.NudgeNativeGoal(context.Background(), "worker-1", "thread-1", "replacement", false)
	if err != nil || v.Changed || v.Objective != "original" {
		t.Fatal("existing goal modified under hold")
	}
	conv.mu.Lock()
	conv.goal = nil
	conv.mu.Unlock()
	if _, err = svc.NudgeNativeGoal(context.Background(), "worker-1", "thread-1", "missing", false); err == nil || conv.sets != 0 {
		t.Fatal("unapproved new active goal write")
	}
}
