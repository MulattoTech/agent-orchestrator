package chat

import (
	"context"
	"errors"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var ErrCampaignTurnUnavailable = errors.New("campaign turn unavailable")

// SendCampaignTurn sends one campaign-owned prompt only when the registered
// Chat controller is still the exact project/session/thread generation supplied
// by the campaign. It refuses to queue behind existing work: a queued campaign
// prompt could begin after the campaign is paused.
func (s *Service) SendCampaignTurn(
	ctx context.Context,
	projectID string,
	sessionID domain.SessionID,
	threadID string,
	generation string,
	token string,
	text string,
) (domain.ConversationTurn, error) {
	if projectID == "" || sessionID == "" || threadID == "" || generation == "" || token == "" || text == "" {
		return domain.ConversationTurn{}, fmt.Errorf("%w: incomplete campaign binding", ErrCampaignTurnUnavailable)
	}
	record, err := s.requireChatSession(ctx, sessionID)
	if err != nil {
		return domain.ConversationTurn{}, fmt.Errorf("%w: %v", ErrCampaignTurnUnavailable, err)
	}
	if !campaignSessionMatches(record, projectID, threadID, generation) {
		return domain.ConversationTurn{}, ErrCampaignTurnUnavailable
	}
	controller, err := s.Controller(sessionID)
	if err != nil {
		return domain.ConversationTurn{}, fmt.Errorf("%w: %v", ErrCampaignTurnUnavailable, err)
	}

	controller.sendMu.Lock()
	defer controller.sendMu.Unlock()
	// Re-read the durable registration after acquiring the controller's send lock.
	// This closes the gap where a session changes owner while the dispatch waits.
	latest, found, err := s.sessions.GetSession(ctx, sessionID)
	if err != nil {
		return domain.ConversationTurn{}, fmt.Errorf("read campaign worker registration: %w", err)
	}
	if !found || !campaignSessionMatches(latest, projectID, threadID, generation) ||
		controller.generation != generation || controller.conv.ProviderConversationID() != threadID {
		return domain.ConversationTurn{}, ErrCampaignTurnUnavailable
	}
	controller.mu.Lock()
	state := controller.state
	controller.mu.Unlock()
	if state != ports.ChatControllerReady || controller.busy() {
		return domain.ConversationTurn{}, ErrCampaignTurnUnavailable
	}
	if held, err := controller.queueHeld(ctx); err != nil {
		return domain.ConversationTurn{}, fmt.Errorf("inspect campaign worker queue: %w", err)
	} else if held {
		return domain.ConversationTurn{}, ErrCampaignTurnUnavailable
	}
	if _, err := controller.store.NextQueuedTurn(ctx, controller.conversation.ID); err == nil {
		return domain.ConversationTurn{}, ErrCampaignTurnUnavailable
	} else if !errors.Is(err, domain.ErrNoQueuedTurn) {
		return domain.ConversationTurn{}, fmt.Errorf("inspect campaign worker queue: %w", err)
	}

	message := ports.ChatUserMessage{
		Text:            text,
		ClientMessageID: "campaign:" + token,
		Origin:          domain.MessageOriginAutomation,
	}
	return controller.sendLocked(ctx, message, false, nil, nil)
}

func campaignSessionMatches(record domain.SessionRecord, projectID, threadID, generation string) bool {
	return string(record.ProjectID) == projectID &&
		domain.NormalizeSessionMode(record.Mode) == domain.SessionModeChat &&
		!record.IsTerminated &&
		record.HibernatedAt == nil &&
		record.MovedTo == nil &&
		record.ProvisionState.WithDefault() == domain.SessionProvisionReady &&
		record.Metadata.ProviderConversationID == threadID &&
		record.Metadata.ControllerGeneration == generation
}
