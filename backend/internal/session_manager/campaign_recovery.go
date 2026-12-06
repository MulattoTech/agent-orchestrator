package sessionmanager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// ResumeExitedCampaignChat only resumes a stopped, registered Codex thread.
// It never starts a substitute thread, wakes an unproven host, or sends input.
func (m *Manager) ResumeExitedCampaignChat(ctx context.Context, id domain.SessionID, projectID, threadID, generation string) error {
	if err := m.beginAgentResume(ctx, id); err != nil {
		return err
	}
	defer m.endAgentResume(id)
	rec, found, err := m.store.GetSession(ctx, id)
	if err != nil {
		return err
	}
	if !found || rec.ID != id || string(rec.ProjectID) != projectID || rec.Harness != domain.HarnessCodex ||
		domain.NormalizeSessionMode(rec.Mode) != domain.SessionModeChat || rec.IsTerminated || rec.MovedTo != nil ||
		rec.NeedsImportResume() || rec.ProvisionState.WithDefault() != domain.SessionProvisionReady ||
		(rec.HibernatedAt == nil && rec.Activity.State != domain.ActivityExited && rec.Activity.State != domain.ActivityIdle) || threadID == "" || generation == "" ||
		rec.Metadata.ProviderConversationID != threadID || rec.Metadata.ControllerGeneration != generation {
		return errors.New("campaign worker does not have an eligible sleeping or exited native thread")
	}
	if active, err := m.hasActiveInterfaceTransition(ctx, id); err != nil {
		return err
	} else if active || m.chat == nil || m.chat.HasLiveChatController(id) {
		return errors.New("campaign worker recovery conflicts with a live controller or transition")
	}
	if rec.Metadata.ImportSource != nil || !filepath.IsAbs(rec.Metadata.WorkspacePath) || rec.Metadata.Branch == "" {
		return errors.New("campaign worker has no existing native worktree")
	}
	if info, err := os.Stat(rec.Metadata.WorkspacePath); err != nil || !info.IsDir() {
		return errors.New("campaign worker worktree is unavailable")
	}
	release, err := m.beginHarnessUse(rec.Harness)
	if err != nil {
		return err
	}
	defer release()
	project, err := m.loadProject(ctx, rec.ProjectID)
	if err != nil {
		return err
	}
	if rec.HibernatedAt != nil {
		if m.persistentHostReconcileDone != nil {
			select {
			case <-m.persistentHostReconcileDone:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		store, ok := m.store.(interface {
			SetSessionHibernated(context.Context, domain.SessionID, int64, *time.Time) (bool, error)
		})
		if !ok {
			return errors.New("campaign hibernation store unavailable")
		}
		changed, e := store.SetSessionHibernated(ctx, id, rec.Revision, nil)
		if e != nil || !changed {
			return fmt.Errorf("campaign hibernation marker changed: %v", e)
		}
		rec, e = m.getRecord(ctx, id)
		if e != nil {
			return e
		}
		if rec.HibernatedAt != nil || rec.IsTerminated || rec.Metadata.ProviderConversationID != threadID || rec.Metadata.ControllerGeneration != generation || m.chat.HasLiveChatController(id) {
			return errors.New("campaign wake ownership changed")
		}
	}
	result, err := m.resumeChatController(ctx, "resume campaign worker", rec, project, workspaceInfo(rec),
		true, false, "", domain.SessionInterfaceTransitionHistoryStrict)
	if err != nil {
		return err
	}
	if result.Mode != RestoreModeNative || result.Session.Metadata.ProviderConversationID != threadID ||
		result.Session.Metadata.ControllerGeneration == generation {
		return ports.ErrChatResumeFailed
	}
	return nil
}
