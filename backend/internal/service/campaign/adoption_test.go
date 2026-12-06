package campaign

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type adoptionFake struct {
	denyPolicy bool
	fakeRuntime
	count      int
	nudgeCalls int
	mismatch   bool
	idle       bool
}

func (f *adoptionFake) ObserveExisting(_ context.Context, b Binding) (Observation, error) {
	state := Working
	if f.idle {
		state = Standby
	}
	o := Observation{State: state, SessionID: b.SessionID, ThreadID: b.ThreadID, IssueID: b.IssueID}
	if f.mismatch {
		o.ThreadID = "wrong"
	}
	return o, nil
}
func (f *adoptionFake) ActiveExistingWorkers(context.Context) (int, error) { return f.count, nil }
func (f *adoptionFake) NudgeExisting(_ context.Context, _ Binding, _ string, _ int) (NudgeResult, error) {
	f.nudgeCalls++
	return NudgeResult{Changed: false, State: "active"}, nil
}
func adoptionFixture(t *testing.T) (string, Plan) {
	t.Helper()
	d := t.TempDir()
	p := Plan{ProjectID: "mjobs", CampaignID: "adopt", AdoptExisting: true, MaxConcurrentWorkers: 8, MinActiveWorkers: 8, PoolLimit: 40, Issues: []Issue{{ID: "123", Title: "existing work", Objective: "finish assigned work"}}, Workers: []Binding{{WorkerID: "w", SessionID: "s", ThreadID: "t", IssueID: "123", Role: "existing", AdoptionObjective: "finish assigned work"}}}
	if err := os.MkdirAll(filepath.Join(d, "campaign"), 0700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(p)
	if err := os.WriteFile(filepath.Join(d, "campaign", "plan.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	return d, p
}
func TestAdoptionPreservesExistingFleetAndFiveMinuteNudge(t *testing.T) {
	d, p := adoptionFixture(t)
	rt := &adoptionFake{count: 8}
	s, e := New(d, rt)
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	if _, e = s.Nudge(ctx, p.ProjectID); e == nil {
		t.Fatal("paused nudge allowed")
	}
	if _, e = s.Action(ctx, p.ProjectID, "START", 0); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Action(ctx, p.ProjectID, "NUDGE_INTERVAL", 5); e != nil {
		t.Fatal(e)
	}
	now := time.Now()
	s.clock = func() time.Time { return now }
	if _, e = s.Tick(ctx); e != nil {
		t.Fatal(e)
	}
	if rt.nudgeCalls != 1 || len(rt.dispatches) != 0 {
		t.Fatal("expected one nudge, no dispatch")
	}
	if _, e = s.Tick(ctx); e != nil {
		t.Fatal(e)
	}
	if rt.nudgeCalls != 1 {
		t.Fatal("early nudge")
	}
	now = now.Add(5 * time.Minute)
	if _, e = s.Tick(ctx); e != nil {
		t.Fatal(e)
	}
	if rt.nudgeCalls != 2 {
		t.Fatal("interval did not run")
	}
	v, _ := s.View(ctx, p.ProjectID)
	if v.LastNudgeReport.Preserved != 1 || v.Mode != Running {
		t.Fatalf("bad report: %+v", v)
	}
	s2, e := New(d, rt)
	if e != nil {
		t.Fatal(e)
	}
	v, _ = s2.View(ctx, p.ProjectID)
	if v.Mode != Paused || v.NudgeIntervalMinutes != 5 || v.Workers[0].ThreadID != "t" {
		t.Fatal("restart did not preserve paused bindings")
	}
}
func TestAdoptionHoldsOnCapacityMismatchAndIdle(t *testing.T) {
	d, p := adoptionFixture(t)
	rt := &adoptionFake{count: 9}
	s, e := New(d, rt)
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	if _, e = s.Action(ctx, p.ProjectID, "START", 0); e != nil {
		t.Fatal(e)
	}
	for _, scenario := range []struct {
		count          int
		mismatch, idle bool
	}{{9, false, false}, {8, true, false}, {8, false, true}} {
		rt.count = scenario.count
		rt.mismatch = scenario.mismatch
		rt.idle = scenario.idle
		if _, e = s.Nudge(ctx, p.ProjectID); e != nil {
			t.Fatal(e)
		}
		v, _ := s.View(ctx, p.ProjectID)
		if v.LastNudgeReport.Unavailable != 1 || rt.nudgeCalls != 0 || len(rt.dispatches) != 0 {
			t.Fatal("fail closed violation")
		}
	}
}
func TestAdoptionRejectsDuplicateThreadsAndCapacity(t *testing.T) {
	_, p := adoptionFixture(t)
	p.MaxConcurrentWorkers = 9
	if validatePlan(&p) == nil {
		t.Fatal("invalid limit accepted")
	}
	p.MaxConcurrentWorkers = 8
	w := p.Workers[0]
	w.WorkerID = "w2"
	w.SessionID = "s2"
	p.Workers = append(p.Workers, w)
	if validatePlan(&p) == nil {
		t.Fatal("duplicate thread accepted")
	}
}

func (f *adoptionFake) AuthorizeAdoption(context.Context) error {
	if f.denyPolicy {
		return errors.New("account policy unavailable")
	}
	return nil
}
func TestAdoptionFailsClosedOnAccountPolicy(t *testing.T) {
	d, p := adoptionFixture(t)
	rt := &adoptionFake{count: 8, denyPolicy: true}
	s, e := New(d, rt)
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	if _, e = s.Action(ctx, p.ProjectID, "START", 0); e == nil {
		t.Fatal("unverified budget allowed start")
	}
	v, _ := s.View(ctx, p.ProjectID)
	if v.Mode != Paused || rt.nudgeCalls != 0 {
		t.Fatal("policy hold mutated state")
	}
	rt.denyPolicy = false
	if _, e = s.Action(ctx, p.ProjectID, "START", 0); e != nil {
		t.Fatal(e)
	}
	rt.denyPolicy = true
	if _, e = s.Nudge(ctx, p.ProjectID); e == nil || rt.nudgeCalls != 0 {
		t.Fatal("lost account policy did not block nudge")
	}
}
