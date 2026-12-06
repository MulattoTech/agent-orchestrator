package sessionmanager

import (
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestCampaignRecoveryRequiresExistingNativeThread(t *testing.T) {
	for _, tc := range []struct {
		name         string
		launchError  error
		wrongBinding bool
	}{
		{name: "same native thread"},
		{name: "history missing", launchError: ports.ErrChatResumeFailed},
		{name: "foreign thread", wrongBinding: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launcher := &recordingLauncher{startErr: tc.launchError}
			manager, store, runtime := newChatManager(t, launcher)
			worker := domain.SessionRecord{
				ID: "worker-1", ProjectID: chatTestProject, Kind: domain.KindWorker,
				Harness: domain.HarnessCodex, Mode: domain.SessionModeChat,
				Activity: domain.Activity{State: domain.ActivityExited},
				Metadata: domain.SessionMetadata{
					WorkspacePath: t.TempDir(), Branch: "worker-1",
					ProviderConversationID: "thread-1", ControllerGeneration: "gen-old",
				},
			}
			store.sessions[worker.ID] = worker
			thread := worker.Metadata.ProviderConversationID
			if tc.wrongBinding {
				thread = "thread-foreign"
			}
			err := manager.ResumeExitedCampaignChat(t.Context(), worker.ID, string(worker.ProjectID), thread, worker.Metadata.ControllerGeneration)
			if tc.wrongBinding {
				if err == nil || len(launcher.started) != 0 {
					t.Fatalf("mismatched binding launched a controller: %v %+v", err, launcher.started)
				}
				return
			}
			if !errors.Is(err, tc.launchError) || len(launcher.started) != 1 {
				t.Fatalf("expected one native launch and error %v, got %v and %d launches", tc.launchError, err, len(launcher.started))
			}
			start := launcher.started[0]
			if start.ProviderConversationID != thread || start.HistoryMode != ports.ChatHistoryRequired ||
				start.FreshIfProviderConversationMissing || len(launcher.turns) != 0 || runtime.created != 0 {
				t.Fatalf("native continuity was not enforced: %+v", start)
			}
			current := store.sessions[worker.ID]
			if current.Metadata.ProviderConversationID != thread ||
				(current.Metadata.ControllerGeneration == worker.Metadata.ControllerGeneration) != (tc.launchError != nil) {
				t.Fatalf("unexpected durable identity after recovery: %+v", current.Metadata)
			}
		})
	}
}
