package codexappserver

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	codexagent "github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/codex"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/codexappserver/codexproto"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

const nativeGoalLiveBinary = `C:\Users\Dylan\AppData\Local\Programs\M-TechLabs Codex\versions\0.172.0\node_modules\@openai\codex\node_modules\@openai\codex-win32-x64\vendor\x86_64-pc-windows-msvc\bin\codex.exe`

type nativeGoalLiveRegistry struct{ driver ports.ChatDriver }

func (r nativeGoalLiveRegistry) Driver(domain.AgentHarness) (ports.ChatDriver, error) {
	return r.driver, nil
}
func (nativeGoalLiveRegistry) SupportsChat(domain.AgentHarness) bool { return true }

// nativeGoalRecordingDriver leaves the production AO driver behavior intact
// while retaining the exact provider connection for read-only assertions.
type nativeGoalRecordingDriver struct {
	*Driver
	conversation ports.ChatConversation
}

func (d *nativeGoalRecordingDriver) Start(ctx context.Context, cfg ports.ChatStartConfig) (ports.ChatConversation, error) {
	conv, err := d.Driver.Start(ctx, cfg)
	if err == nil {
		d.conversation = conv
	}
	return conv, err
}

// TestLiveServiceNudgeNativeGoal is a no-turn, no-auth integration check for
// the real AO Codex app-server driver. It needs explicit opt-in because it
// starts a local provider process; all AO and Codex state is temporary.
func TestLiveServiceNudgeNativeGoal(t *testing.T) {
	if os.Getenv("AO_CODEX_NATIVE_GOAL_LIVE") != "1" {
		t.Skip("set AO_CODEX_NATIVE_GOAL_LIVE=1 to run the isolated native goal check")
	}
	if runtime.GOOS != "windows" {
		t.Skip("pinned Codex 0.172.0 executable is a Windows binary")
	}
	if _, err := os.Stat(nativeGoalLiveBinary); err != nil {
		t.Fatalf("pinned Codex 0.172.0 executable is unavailable: %v", err)
	}
	version, err := exec.Command(nativeGoalLiveBinary, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("read pinned Codex version: %v: %s", err, version)
	}
	if got := strings.TrimSpace(string(version)); !strings.Contains(got, "0.172.0") {
		t.Fatalf("pinned executable version = %q, want 0.172.0", got)
	}

	profile := t.TempDir()
	codexHome := filepath.Join(profile, "codex-home")
	aoDataDir := filepath.Join(profile, "ao-data")
	workspace := filepath.Join(profile, "workspace")
	for _, dir := range []string{codexHome, aoDataDir, workspace} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(codexHome, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("isolated CODEX_HOME unexpectedly has auth.json: %v", err)
	}
	seedGitWorkspace(t, workspace)

	// Ensure both version/model probes and the app-server see a clean profile.
	for _, key := range []string{"CODEX_HOME", "AO_DATA_DIR", "APPDATA", "LOCALAPPDATA", "USERPROFILE", "HOME", "OPENAI_API_KEY", "CODEX_API_KEY", "AZURE_OPENAI_API_KEY", "OPENAI_BASE_URL", "OPENAI_ORG_ID", "OPENAI_PROJECT_ID"} {
		t.Setenv(key, "")
	}
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("AO_DATA_DIR", aoDataDir)
	t.Setenv("APPDATA", filepath.Join(profile, "appdata"))
	t.Setenv("LOCALAPPDATA", filepath.Join(profile, "localappdata"))
	t.Setenv("USERPROFILE", profile)
	t.Setenv("HOME", profile)
	binDir := filepath.Dir(nativeGoalLiveBinary)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	resolved, err := codexagent.New().ResolveBinary(context.Background())
	if err != nil {
		t.Fatalf("resolve Codex through AO's plugin: %v", err)
	}
	if filepath.Clean(resolved) != filepath.Clean(nativeGoalLiveBinary) {
		t.Fatalf("AO Codex plugin resolved %q, want pinned binary %q", resolved, nativeGoalLiveBinary)
	}

	now := time.Now().UTC().Truncate(time.Second)
	projectID := domain.ProjectID("native-goal-live-" + uuid.NewString())
	store := sqlitetest.MustOpen(t)
	if err := store.UpsertProject(context.Background(), domain.ProjectRecord{
		ID: string(projectID), Path: workspace, RegisteredAt: now,
	}); err != nil {
		t.Fatalf("seed isolated AO project: %v", err)
	}
	session, err := store.CreateSession(context.Background(), domain.SessionRecord{
		ProjectID: projectID, Kind: domain.KindWorker, Harness: domain.HarnessCodex, Mode: domain.SessionModeChat,
		Activity:  domain.Activity{State: domain.ActivityActive, LastActivityAt: now},
		Metadata:  domain.SessionMetadata{Branch: "codex/native-goal-live", WorkspacePath: workspace},
		CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("seed isolated AO session: %v", err)
	}

	driver := &nativeGoalRecordingDriver{Driver: New(codexagent.New(), nil)}
	service := chat.New(chat.Options{
		Store: store, Sessions: store,
		Drivers: nativeGoalLiveRegistry{driver: driver}, NewID: uuid.NewString,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	env := map[string]string{
		"CODEX_HOME": codexHome, "AO_DATA_DIR": aoDataDir, "APPDATA": filepath.Join(profile, "appdata"),
		"LOCALAPPDATA": filepath.Join(profile, "localappdata"), "USERPROFILE": profile, "HOME": profile,
		"PATH": os.Getenv("PATH"), "TEMP": os.TempDir(), "TMP": os.TempDir(),
	}
	controller, err := service.Start(ctx, chat.StartConfig{
		SessionID: session.ID, ProjectID: projectID, Kind: domain.KindWorker, Harness: domain.HarnessCodex,
		DataDir: aoDataDir, WorkspacePath: workspace, Env: env, Permissions: ports.PermissionModeDefault,
	})
	if err != nil {
		t.Fatalf("AO chat service start: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		if err := controller.Terminate(cleanupCtx); err != nil {
			t.Errorf("terminate isolated AO Codex controller: %v", err)
		}
	})
	threadID := controller.ProviderConversationID()
	if threadID == "" || driver.conversation == nil || driver.conversation.ProviderConversationID() != threadID {
		t.Fatalf("AO controller thread %q did not match captured driver thread", threadID)
	}

	const prefix = "Isolated 0.172.0 native goal integration check: "
	input := prefix + strings.Repeat("終", 4100)
	first, err := service.NudgeNativeGoal(ctx, session.ID, threadID, input, true)
	if err != nil {
		t.Fatalf("AO service first nudge: %v", err)
	}
	objective := first.Objective
	if !first.Changed || first.ThreadID != threadID || first.Status != "paused" ||
		!strings.HasPrefix(objective, prefix) || len(objective) > 4000 ||
		!strings.HasSuffix(objective, "Use the full assignment and acceptance criteria in the campaign dispatch.") {
		t.Fatalf("first nudge result = %+v", first)
	}
	second, err := service.NudgeNativeGoal(ctx, session.ID, threadID, "must not overwrite", false)
	if err != nil {
		t.Fatalf("AO service repeated nudge: %v", err)
	}
	if second.Changed || second.ThreadID != threadID || second.Objective != objective || second.Status != "paused" {
		t.Fatalf("repeated nudge result = %+v", second)
	}

	providerConversation, ok := driver.conversation.(*conversation)
	if !ok {
		t.Fatalf("driver conversation has type %T", driver.conversation)
	}
	var nativeGoal codexproto.ThreadGoalGetResponse
	if err := providerConversation.conn.request(ctx, codexproto.MethodThreadGoalGet, codexproto.ThreadGoalGetParams{ThreadID: threadID}, &nativeGoal); err != nil {
		t.Fatalf("native goal readback: %v", err)
	}
	if nativeGoal.Goal == nil || nativeGoal.Goal.ThreadID != threadID || nativeGoal.Goal.Objective != objective || nativeGoal.Goal.Status != codexproto.ThreadGoalStatusPaused {
		t.Fatalf("native provider goal = %+v", nativeGoal.Goal)
	}
	if nativeGoal.Goal.TokensUsed != 0 || nativeGoal.Goal.TimeUsedSeconds != 0 {
		t.Fatalf("native goal usage = tokens %d, seconds %d; want zero", nativeGoal.Goal.TokensUsed, nativeGoal.Goal.TimeUsedSeconds)
	}
	includeTurns := true
	var nativeThread codexproto.ThreadReadResponse
	if err := providerConversation.conn.request(ctx, codexproto.MethodThreadRead, codexproto.ThreadReadParams{ThreadID: threadID, IncludeTurns: &includeTurns}, &nativeThread); err != nil {
		t.Fatalf("native thread readback: %v", err)
	}
	if nativeThread.Thread.ID != threadID || len(nativeThread.Thread.Turns) != 0 {
		t.Fatalf("native thread = %q with %d turns; want exact thread with zero turns", nativeThread.Thread.ID, len(nativeThread.Thread.Turns))
	}
	conversationRecord, err := store.ConversationForSession(ctx, session.ID)
	if err != nil {
		t.Fatalf("AO conversation readback: %v", err)
	}
	hasTurns, err := store.HasConversationTurns(ctx, conversationRecord.ID)
	if err != nil || hasTurns {
		t.Fatalf("AO durable turns: hasTurns=%t err=%v", hasTurns, err)
	}
	t.Logf("verified AO binary %s on exact thread %s: paused native goal, repeat no-op, provider/AO turns=0, usage=0", resolved, threadID)
}

var _ ports.ChatDriver = (*nativeGoalRecordingDriver)(nil)
