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
