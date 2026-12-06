package codexappserver

import (
	"context"
	"errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"testing"
)

func TestCampaignActiveGoalHistoryReplaysOnlyVerifiedOpenTail(t *testing.T) {
	conv, srv := openConversation(t)
	srv.reply("thread/read", "{\"thread\":{\"id\":\"thread-1\",\"status\":{\"type\":\"active\"},\"turns\":[{\"id\":\"settled\",\"status\":\"completed\",\"items\":[{\"type\":\"agentMessage\",\"text\":\"earlier\"}]},{\"id\":\"open\",\"status\":\"inProgress\",\"items\":[{\"type\":\"agentMessage\",\"text\":\"partial\"}]}]}}")
	srv.reply("thread/goal/get", "{\"goal\":{\"threadId\":\"thread-1\",\"objective\":\"original objective\",\"status\":\"active\"}}")
	ctx := ports.WithCampaignActiveGoalRecovery(context.Background(), ports.CampaignActiveGoalRecovery{ThreadID: "thread-1", Objective: "original objective", GoalID: "pinned-goal"})
	events, e := conv.ReadHistory(ctx)
	if e != nil {
		t.Fatal(e)
	}
	starts, ends := 0, 0
	for _, ev := range events {
		if ev.ProviderTurnID == "open" {
			switch ev.Kind {
			case ports.ChatEventTurnStarted:
				starts++
			case ports.ChatEventTurnCompleted:
				ends++
			default:
				t.Fatal("partial active item replayed as settled")
			}
		}
	}
	if starts != 1 || ends != 0 {
		t.Fatalf("active tail start/end=%d/%d", starts, ends)
	}
	if _, e = conv.ReadHistory(context.Background()); !errors.Is(e, ports.ErrChatHistoryUnsettled) {
		t.Fatal("ordinary strict history accepted active turn", e)
	}
	srv.reply("thread/goal/get", "{\"goal\":{\"threadId\":\"thread-1\",\"objective\":\"other\",\"status\":\"active\"}}")
	if _, e = conv.ReadHistory(ctx); !errors.Is(e, ports.ErrChatHistoryUnsettled) {
		t.Fatal("mismatched goal accepted", e)
	}
	srv.reply("thread/goal/get", "{\"goal\":{\"threadId\":\"thread-1\",\"objective\":\"original objective\",\"status\":\"active\"}}")
	srv.reply("thread/read", "{\"thread\":{\"id\":\"thread-1\",\"status\":{\"type\":\"active\"},\"turns\":[{\"id\":\"old\",\"status\":\"inProgress\"},{\"id\":\"last\",\"status\":\"completed\"}]}}")
	if _, e = conv.ReadHistory(ctx); !errors.Is(e, ports.ErrChatHistoryUnsettled) {
		t.Fatal("unsettled prefix accepted", e)
	}
}
