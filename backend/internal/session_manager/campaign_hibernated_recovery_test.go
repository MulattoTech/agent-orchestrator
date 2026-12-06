package sessionmanager

import (
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"testing"
	"time"
)

func TestCampaignHibernatedRecoveryKeepsThreadAndStrictHistory(t *testing.T) {
	for _, wrong := range []bool{false, true} {
		launcher := &recordingLauncher{}
		m, store, runtime := newChatManager(t, launcher)
		sleep := time.Now().UTC().Add(-time.Hour)
		worker := domain.SessionRecord{ID: "worker-1", ProjectID: chatTestProject, Kind: domain.KindWorker, Harness: domain.HarnessCodex, Mode: domain.SessionModeChat, Activity: domain.Activity{State: domain.ActivityIdle}, HibernatedAt: &sleep, Metadata: domain.SessionMetadata{WorkspacePath: t.TempDir(), Branch: "worker-1", ProviderConversationID: "thread-1", ControllerGeneration: "gen-old"}}
		store.sessions[worker.ID] = worker
		thread := worker.Metadata.ProviderConversationID
		if wrong {
			thread = "foreign-thread"
		}
		launcher.beforeStart = func(cfg ChatStart) {
			if store.sessions[cfg.SessionID].HibernatedAt != nil {
				t.Fatal("wake launched before marker cleared")
			}
		}
		err := m.ResumeExitedCampaignChat(t.Context(), worker.ID, string(worker.ProjectID), thread, worker.Metadata.ControllerGeneration)
		if wrong {
			if err == nil || len(launcher.started) != 0 || store.sessions[worker.ID].HibernatedAt == nil {
				t.Fatal("foreign thread changed sleeping owner")
			}
			continue
		}
		if err != nil || len(launcher.started) != 1 {
			t.Fatalf("strict wake failed: %v", err)
		}
		cfg := launcher.started[0]
		if cfg.ProviderConversationID != thread || cfg.HistoryMode != ports.ChatHistoryRequired || cfg.FreshIfProviderConversationMissing || len(launcher.turns) != 0 || runtime.created != 0 {
			t.Fatal("strict same-thread wake was not preserved")
		}
		got := store.sessions[worker.ID]
		if got.HibernatedAt != nil || got.Metadata.ProviderConversationID != thread || got.Metadata.ControllerGeneration == worker.Metadata.ControllerGeneration {
			t.Fatal("wake did not establish a new controller for original thread")
		}
	}
}
