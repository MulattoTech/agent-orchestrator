package codexappserver

import (
	"context"
	"encoding/json"
	"testing"
)

func TestCampaignBlockedGoalStatusOnlyUserMutation(t *testing.T) {
	conn, fake := newFakeAppServer(t, rejectAllServerRequests)
	c := &conversation{conn: conn, threadID: "original"}
	done := make(chan error, 1)
	go func() { done <- c.ReactivateBlockedNativeGoal(context.Background(), "original", "original objective") }()
	get := fake.nextRequest()
	if get.Method != "thread/goal/get" {
		t.Fatal(get.Method)
	}
	fake.push("{\"id\":" + string(*get.ID) + ",\"result\":{\"goal\":{\"threadId\":\"original\",\"objective\":\"original objective\",\"status\":\"blocked\"}}}")
	req := fake.nextRequest()
	if req.Method != "thread/goal/set" {
		t.Fatal(req.Method)
	}
	var params map[string]any
	if err := json.Unmarshal(req.Params, &params); err != nil {
		t.Fatal(err)
	}
	if len(params) != 3 || params["threadId"] != "original" || params["status"] != "active" || params["origin"] != "user" {
		t.Fatalf("status-only request expected: %v", params)
	}
	fake.push("{\"id\":" + string(*req.ID) + ",\"result\":{\"goal\":{\"threadId\":\"original\",\"objective\":\"original objective\",\"status\":\"active\"}}}")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := c.ReactivateBlockedNativeGoal(context.Background(), "foreign", "original objective"); err == nil {
		t.Fatal("foreign thread accepted")
	}
}
