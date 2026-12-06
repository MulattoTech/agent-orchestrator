package codexappserver

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestNativeGoalUsesCodexThreadGoalRPC(t *testing.T) {
	conn, fake := newFakeAppServer(t, rejectAllServerRequests)
	conv := &conversation{conn: conn, threadID: "thread-native"}
	gotGoal := make(chan struct {
		goal *ports.NativeGoal
		err  error
	}, 1)
	go func() {
		goal, err := conv.GetNativeGoal(context.Background(), "thread-native")
		gotGoal <- struct {
			goal *ports.NativeGoal
			err  error
		}{goal, err}
	}()
	getReq := fake.nextRequest()
	if getReq.Method != "thread/goal/get" {
		t.Fatalf("method = %q, want thread/goal/get", getReq.Method)
	}
	var getParams struct {
		ThreadID string `json:"threadId"`
	}
	if err := json.Unmarshal(getReq.Params, &getParams); err != nil || getParams.ThreadID != "thread-native" {
		t.Fatalf("get params = %s, err = %v", getReq.Params, err)
	}
	fake.push(`{"id":` + string(*getReq.ID) + `,"result":{"goal":null}}`)
	got := <-gotGoal
	if got.err != nil || got.goal != nil {
		t.Fatalf("get result = %#v, err = %v", got.goal, got.err)
	}

	setDone := make(chan error, 1)
	go func() {
		setDone <- conv.SetNativeGoal(context.Background(), "thread-native", "task objective", "paused")
	}()
	setReq := fake.nextRequest()
	if setReq.Method != "thread/goal/set" {
		t.Fatalf("method = %q, want thread/goal/set", setReq.Method)
	}
	var setParams struct {
		ThreadID  string  `json:"threadId"`
		Objective *string `json:"objective"`
		Status    *string `json:"status"`
		Origin    string  `json:"origin"`
	}
	if err := json.Unmarshal(setReq.Params, &setParams); err != nil || setParams.ThreadID != "thread-native" || setParams.Objective == nil || *setParams.Objective != "task objective" || setParams.Status == nil || *setParams.Status != "paused" || setParams.Origin != "automatic" {
		t.Fatalf("set params = %s, err = %v", setReq.Params, err)
	}
	fake.push(`{"id":` + string(*setReq.ID) + `,"result":{"goal":{"threadId":"thread-native","objective":"task objective","status":"paused"}}}`)
	if err := <-setDone; err != nil {
		t.Fatal(err)
	}
}

func TestNativeGoalRefusesAnotherThreadWithoutRPC(t *testing.T) {
	conn, fake := newFakeAppServer(t, rejectAllServerRequests)
	conv := &conversation{conn: conn, threadID: "owned-thread"}
	if _, err := conv.GetNativeGoal(context.Background(), "other-thread"); err == nil {
		t.Fatal("GetNativeGoal accepted a different thread")
	}
	if err := conv.SetNativeGoal(context.Background(), "other-thread", "objective", "active"); err == nil {
		t.Fatal("SetNativeGoal accepted a different thread")
	}
	select {
	case req := <-fake.requests:
		t.Fatalf("unexpected RPC %q", req.Method)
	default:
	}
}
