package daemon

import (
	"context"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"testing"
)

func TestMjobsProviderSwitchRefusesUnqualifiedHandoff(t *testing.T) {
	g, _, _ := admissionFixture(t)
	ctx := context.Background()
	for _, req := range []domain.ProviderSwitchRequest{{TargetHarness: domain.HarnessAgy}, {TargetHarness: domain.HarnessCodex, Force: true}, {TargetHarness: domain.HarnessCodex, FastMode: true}, {TargetHarness: domain.HarnessCodex, Model: "gpt-6-sol"}, {TargetHarness: domain.HarnessCodex, Effort: "xhigh"}} {
		if g.ValidateProviderSwitch(ctx, "worker-0", req) == nil {
			t.Fatal("unqualified handoff allowed")
		}
	}
	if err := g.ValidateProviderSwitch(ctx, "worker-0", domain.ProviderSwitchRequest{TargetHarness: domain.HarnessCodex, Model: "gpt-6-luna", Effort: "medium"}); err != nil {
		t.Fatal(err)
	}
}

func TestMjobsSoleHydrogenOrchestratorLunaFallback(t *testing.T) {
	g, store, _ := admissionFixture(t)
	ctx := context.Background()
	h := domain.SessionRecord{ID: "leader", ProjectID: mjobsProjectID, Kind: domain.KindOrchestrator, Harness: domain.HarnessAgy, Mode: domain.SessionModeTUI, Metadata: domain.SessionMetadata{Model: "gemini-4-hydrogen-medium"}, Activity: domain.Activity{State: domain.ActivityIdle}}
	store.rows = append(store.rows, h)
	req := domain.ProviderSwitchRequest{TargetHarness: domain.HarnessCodex, Model: "gpt-6-luna", Effort: "medium"}
	if err := g.ValidateProviderSwitch(ctx, h.ID, req); err != nil {
		t.Fatal(err)
	}
	req.Force = true
	if err := g.ValidateProviderSwitch(ctx, h.ID, req); err != nil {
		t.Fatal(err)
	}
	req.FastMode = true
	if g.ValidateProviderSwitch(ctx, h.ID, req) == nil {
		t.Fatal("fast allowed")
	}
	req.FastMode = false
	req.Effort = "high"
	if g.ValidateProviderSwitch(ctx, h.ID, req) == nil {
		t.Fatal("wrong effort allowed")
	}
	req.Effort = "medium"
	store.account = "other"
	if g.ValidateProviderSwitch(ctx, h.ID, req) == nil {
		t.Fatal("wrong account allowed")
	}
	store.account = mjobsAccountID
	competing := h
	competing.ID = "other-leader"
	store.rows = append(store.rows, competing)
	if g.ValidateProviderSwitch(ctx, h.ID, req) == nil {
		t.Fatal("competing leader allowed")
	}
	store.rows = store.rows[:len(store.rows)-1]
	if g.ValidateProviderSwitch(ctx, "worker-0", req) == nil {
		t.Fatal("forced worker switch allowed")
	}
}
