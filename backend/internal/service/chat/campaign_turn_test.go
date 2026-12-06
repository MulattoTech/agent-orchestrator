package chat_test

import (
	"context"
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	chatsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
)

func TestSendCampaignTurnRequiresCurrentBindingAndDoesNotQueue(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	record, found, err := h.st.GetSession(ctx, testSession)
	if err != nil || !found {
		t.Fatalf("read started session: found=%v err=%v", found, err)
	}
	thread := h.ctrl.ProviderConversationID()
	generation := h.ctrl.Generation()
	record.Metadata.ControllerGeneration = generation
	record.Metadata.ProviderConversationID = thread
	if err := h.st.UpdateSession(ctx, record); err != nil {
		t.Fatalf("bind started controller in test session: %v", err)
	}

	if _, err := h.svc.SendCampaignTurn(ctx, "wrong-project", testSession, thread, generation, "tok-1", "do work"); !errors.Is(err, chatsvc.ErrCampaignTurnUnavailable) {
		t.Fatalf("wrong project error = %v", err)
	}
	if _, err := h.svc.SendCampaignTurn(ctx, string(testProject), testSession, "wrong-thread", generation, "tok-1", "do work"); !errors.Is(err, chatsvc.ErrCampaignTurnUnavailable) {
		t.Fatalf("wrong provider thread error = %v", err)
	}
	if _, err := h.svc.SendCampaignTurn(ctx, string(testProject), testSession, thread, "old-generation", "tok-1", "do work"); !errors.Is(err, chatsvc.ErrCampaignTurnUnavailable) {
		t.Fatalf("wrong controller generation error = %v", err)
	}

	turn, err := h.svc.SendCampaignTurn(ctx, string(testProject), testSession, thread, generation, "tok-1", "do work")
	if err != nil {
		t.Fatalf("send campaign turn: %v", err)
	}
	if turn.ID == "" || turn.State == domain.TurnStateQueued {
		t.Fatalf("campaign turn = %#v, want immediate durable dispatch", turn)
	}
	if got := h.conv.sentTexts(); len(got) != 1 || got[0] != "do work" {
		t.Fatalf("provider received %v, want one campaign prompt", got)
	}
	if _, err := h.svc.SendCampaignTurn(ctx, string(testProject), testSession, thread, generation, "tok-2", "later work"); !errors.Is(err, chatsvc.ErrCampaignTurnUnavailable) {
		t.Fatalf("busy controller error = %v, want refusal rather than queued work", err)
	}
	if got := h.conv.sentTexts(); len(got) != 1 {
		t.Fatalf("busy campaign send reached provider: %v", got)
	}
}
