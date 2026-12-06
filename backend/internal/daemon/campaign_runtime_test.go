package daemon

import (
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	chatsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
)

func TestCampaignTurnForTokenUsesExactIdempotencyMessageAndAOAssociations(t *testing.T) {
	snapshot := chatsvc.Snapshot{
		Messages: []domain.ConversationMessage{
			{ID: "other", ConversationID: "conv", TurnID: "turn-other", Role: domain.MessageRoleUser, ClientMessageID: "campaign:other-token"},
			{ID: "assignment", ConversationID: "conv", TurnID: "campaign-turn", Role: domain.MessageRoleUser, ClientMessageID: "campaign:assigned-token"},
		},
		Turns: []domain.ConversationTurn{
			{ID: "turn-other", ConversationID: "conv", ProviderTurnID: "provider-other", State: domain.TurnStateRunning},
			{ID: "campaign-turn", ConversationID: "conv", ProviderTurnID: "provider-campaign", State: domain.TurnStateRunning},
		},
	}
	message, turn := campaignTurnForToken(snapshot, "assigned-token")
	if message == nil || turn == nil || message.ID != "assignment" || turn.ID != "campaign-turn" || turn.ProviderTurnID != "provider-campaign" {
		t.Fatalf("matched message/turn = %#v / %#v; want exact token-correlated AO rows", message, turn)
	}
	if message, turn := campaignTurnForToken(snapshot, "missing-token"); message != nil || turn != nil {
		t.Fatalf("unassigned token matched message/turn = %#v / %#v", message, turn)
	}
	snapshot.Turns[1].ConversationID = "other-conversation"
	if message, turn := campaignTurnForToken(snapshot, "assigned-token"); message != nil || turn != nil {
		t.Fatalf("cross-conversation AO turn matched = %#v / %#v", message, turn)
	}
}
