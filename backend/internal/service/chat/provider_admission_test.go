package chat_test

import (
	"context"
	"errors"
	"fmt"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	chatsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
	"log/slog"
	"sync/atomic"
	"testing"
)

func TestProviderAdmissionPreservesDurableQueue(t *testing.T) {
	st := openStore(t)
	conv := newFakeConversation()
	var counter atomic.Int64
	var hold atomic.Bool
	ctx := context.Background()
	svc := chatsvc.New(chatsvc.Options{Store: st, Reader: fullSnapshotReader(st), Sessions: st, Drivers: fakeRegistry{driver: fakeDriver{conv: conv}}, Activity: &recordingActivity{}, Log: slog.New(slog.DiscardHandler), NewID: func() string { return fmt.Sprintf("admission-%d", counter.Add(1)) }})
	svc.SetProviderWorkAdmission(func(context.Context, domain.SessionID) (func(), error) {
		if hold.Load() {
			return nil, errors.New("test admission hold")
		}
		return func() {}, nil
	})
	c, err := svc.Start(ctx, chatsvc.StartConfig{SessionID: testSession, ProjectID: testProject, Harness: domain.HarnessCodex, WorkspacePath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Stop(ctx, testSession) })
	hold.Store(true)
	for _, msg := range []string{"first held input", "second held input"} {
		_, err = svc.Send(ctx, testSession, ports.ChatUserMessage{Text: msg, Origin: domain.MessageOriginHuman})
		if err == nil {
			t.Fatal("held dispatch reported success")
		}
	}
	rows, err := st.LoadConversationSnapshot(ctx, c.ConversationID())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows.Turns) != 2 {
		t.Fatalf("lost durable turns: %d", len(rows.Turns))
	}
	for _, turn := range rows.Turns {
		if turn.State != domain.TurnStateQueued {
			t.Fatalf("held input not queued: %s", turn.State)
		}
	}
	conv.mu.Lock()
	calls := conv.sendCalls
	conv.mu.Unlock()
	if calls != 0 {
		t.Fatalf("provider called %d times while held", calls)
	}
}
