package campaign

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type pinnedRecoveryFake struct {
	adoptionFake
	nativeStatus string
	attached     bool
	recoverCalls int
	fail         bool
}

func (f *pinnedRecoveryFake) ObserveExisting(_ context.Context, b Binding) (Observation, error) {
	o := Observation{State: Blocked, SessionID: b.SessionID, ThreadID: b.ThreadID, IssueID: b.IssueID, AdoptedGoalID: b.AdoptionGoalID, AdoptedGoalStatus: f.nativeStatus}
	if f.nativeStatus != "active" {
		o.Detail = "native goal preserved (hibernated)"
		return o, nil
	}
	if !f.attached {
		o.RecoveryEligible = true
		return o, errors.New("no live controller")
	}
	o.State = Standby
	return o, nil
}
func (f *pinnedRecoveryFake) RecoverExisting(_ context.Context, _ Binding) error {
	f.recoverCalls++
	if f.fail {
		return errors.New("strict native history refusal")
	}
	f.attached = true
	return nil
}
func TestAdoptionRecoveryPreservesBlockedAndRecoversActiveAtFiveMinutes(t *testing.T) {
	d, p := adoptionFixture(t)
	p.Workers[0].AdoptionGoalID = "goal-pin"
	raw, _ := json.Marshal(p)
	if e := os.WriteFile(filepath.Join(d, "campaign", "plan.json"), raw, 0600); e != nil {
		t.Fatal(e)
	}
	rt := &pinnedRecoveryFake{adoptionFake: adoptionFake{count: 1}, nativeStatus: "blocked"}
	s, e := New(d, rt)
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	now := time.Now()
	s.clock = func() time.Time { return now }
	if _, e = s.Action(ctx, p.ProjectID, "START", 0); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Action(ctx, p.ProjectID, "NUDGE_INTERVAL", 5); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Tick(ctx); e != nil {
		t.Fatal(e)
	}
	v, _ := s.View(ctx, p.ProjectID)
	if rt.recoverCalls != 0 || rt.nudgeCalls != 0 || v.LastNudgeReport.Preserved != 1 || v.LastNudgeReport.Results[0].GoalID != "goal-pin" {
		t.Fatal("blocked goal was not preserved")
	}
	rt.nativeStatus = "active"
	rt.fail = true
	now = now.Add(time.Minute)
	if _, e = s.Tick(ctx); e != nil {
		t.Fatal(e)
	}
	if rt.recoverCalls != 0 {
		t.Fatal("recovery before interval")
	}
	now = now.Add(4 * time.Minute)
	if _, e = s.Tick(ctx); e != nil {
		t.Fatal(e)
	}
	v, _ = s.View(ctx, p.ProjectID)
	if rt.recoverCalls != 1 || !strings.Contains(v.LastNudgeReport.Results[0].Detail, "strict native history refusal") {
		t.Fatal("recovery failure not recorded")
	}
	now = now.Add(time.Second)
	if _, e = s.Tick(ctx); e != nil {
		t.Fatal(e)
	}
	v, _ = s.View(ctx, p.ProjectID)
	if !strings.Contains(v.Workers[0].LastError, "strict native history refusal") {
		t.Fatal("observation erased recovery failure")
	}
	rt.fail = false
	now = now.Add(5 * time.Minute)
	if _, e = s.Tick(ctx); e != nil {
		t.Fatal(e)
	}
	v, _ = s.View(ctx, p.ProjectID)
	if rt.recoverCalls != 2 || rt.nudgeCalls != 1 || v.LastNudgeReport.Preserved != 1 || v.LastNudgeReport.Unavailable != 0 || len(rt.dispatches) != 0 {
		t.Fatal("same-thread interval recovery did not complete")
	}
}
