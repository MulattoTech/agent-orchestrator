package campaign

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type manualBlockedFake struct {
	adoptionFake
	calls  int
	refuse bool
}

func (f *manualBlockedFake) AttemptBlockedRecovery(context.Context, Binding) error {
	f.calls++
	if f.refuse {
		return errors.New("capacity reached")
	}
	return nil
}
func TestCampaignManualBlockedRecoveryPreservesCadenceAndPolicy(t *testing.T) {
	d, p := adoptionFixture(t)
	p.Workers[0].AdoptionGoalID = "pinned"
	raw, _ := json.Marshal(p)
	if e := os.WriteFile(filepath.Join(d, "campaign", "plan.json"), raw, 0600); e != nil {
		t.Fatal(e)
	}
	rt := &manualBlockedFake{adoptionFake: adoptionFake{count: 1, idle: true}}
	s, e := New(d, rt)
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	if _, e = s.AttemptBlockedRecovery(ctx, p.ProjectID, "w"); e == nil {
		t.Fatal("paused recovery accepted")
	}
	if _, e = s.Action(ctx, p.ProjectID, "START", 0); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Action(ctx, p.ProjectID, "NUDGE_INTERVAL", 5); e != nil {
		t.Fatal(e)
	}
	s.status.Workers[0].State = Blocked
	rt.denyPolicy = true
	v, e := s.AttemptBlockedRecovery(ctx, p.ProjectID, "w")
	if e != nil || rt.calls != 0 || !strings.Contains(v.Workers[0].LastRecovery, "Held") {
		t.Fatal("budget hold not retained", e)
	}
	rt.denyPolicy = false
	s.status.Workers[0].State = Blocked
	rt.refuse = true
	v, e = s.AttemptBlockedRecovery(ctx, p.ProjectID, "w")
	if e != nil || rt.calls != 1 || !strings.Contains(v.Workers[0].LastRecovery, "capacity") {
		t.Fatal("capacity refusal not retained", e)
	}
	s.status.Workers[0].State = Blocked
	rt.refuse = false
	v, e = s.AttemptBlockedRecovery(ctx, p.ProjectID, "w")
	if e != nil || rt.calls != 2 || !strings.Contains(v.Workers[0].LastRecovery, "accepted") || !v.LastNudgeAt.IsZero() || v.NudgeIntervalMinutes != 5 || v.Workers[0].AdoptionGoalID != "pinned" || len(rt.dispatches) != 0 {
		t.Fatal("manual retry altered scheduler or goal", e)
	}
	if _, e = s.AttemptBlockedRecovery(ctx, p.ProjectID, "foreign"); e == nil {
		t.Fatal("unregistered worker accepted")
	}
}
