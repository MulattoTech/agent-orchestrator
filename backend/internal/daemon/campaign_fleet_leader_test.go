package daemon

import (
	"context"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"testing"
)

func TestMjobsFleetLeaderSelection(t *testing.T) {
	g, store, _ := admissionFixture(t)
	ctx := context.Background()
	r := newCampaignRuntime("mjobs", store, nil)
	r.fleetLeaderBinding = g.ValidateFleetLeaderBinding
	hydrogen := domain.SessionRecord{ID: "h", ProjectID: mjobsProjectID, Kind: domain.KindOrchestrator, Harness: domain.HarnessAgy, Mode: domain.SessionModeTUI, Metadata: domain.SessionMetadata{Model: "gemini-4-hydrogen-medium"}, Activity: domain.Activity{State: domain.ActivityIdle}}
	luna := domain.SessionRecord{ID: "l", ProjectID: mjobsProjectID, Kind: domain.KindOrchestrator, Harness: domain.HarnessCodex, Mode: domain.SessionModeChat, Metadata: domain.SessionMetadata{Model: "gpt-6-luna", Effort: "medium"}, Activity: domain.Activity{State: domain.ActivityIdle}}
	store.rows = []domain.SessionRecord{hydrogen}
	if v, ok := r.selectFleetLeader(ctx, store.rows); !ok || v.ID != "h" {
		t.Fatal("Hydrogen not selected")
	}
	store.rows = append(store.rows, luna)
	if _, ok := r.selectFleetLeader(ctx, store.rows); ok {
		t.Fatal("competing leaders selected")
	}
	store.rows[0].Activity.State = domain.ActivityExited
	if _, ok := r.selectFleetLeader(ctx, store.rows); ok {
		t.Fatal("exited nonterminated leader ignored")
	}
	store.rows[0].IsTerminated = true
	if v, ok := r.selectFleetLeader(ctx, store.rows); !ok || v.ID != "l" {
		t.Fatal("Luna fallback not selected")
	}
	store.account = "other"
	if _, ok := r.selectFleetLeader(ctx, store.rows); ok {
		t.Fatal("wrong account selected")
	}
	store.account = mjobsAccountID
	store.rows[1].Metadata.Effort = "high"
	if _, ok := r.selectFleetLeader(ctx, store.rows); ok {
		t.Fatal("wrong effort selected")
	}
}
