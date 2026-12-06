package campaign

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fleetFake struct {
	adoptionFake
	d       FleetDemand
	calls   int
	fail    bool
	refused bool
}

func (f *fleetFake) ObserveFleet(context.Context) (FleetDemand, error) { return f.d, nil }
func (f *fleetFake) ReleaseFleet(context.Context, FleetDemand, string) error {
	f.calls++
	if f.refused {
		return ErrFleetNotDelivered
	}
	if f.fail {
		return errors.New("ambiguous delivery")
	}
	return nil
}
func TestCampaignDynamicFleetRelease(t *testing.T) {
	dir, p := adoptionFixture(t)
	rt := &fleetFake{adoptionFake: adoptionFake{count: 1}, d: FleetDemand{Leader: "hydrogen", LeaderReady: true, Registered: 70, Working: 20, OpenIssues: 100, UncoveredIssues: []int{1, 2}, FailedPRs: []string{"3@abc"}, ReviewPRs: []string{"4@abc"}}}
	s, e := New(dir, rt)
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	now := time.Now()
	s.clock = func() time.Time { return now }
	if _, e = s.ReleaseFleet(ctx, p.ProjectID); e == nil {
		t.Fatal("paused release accepted")
	}
	if _, e = s.Action(ctx, p.ProjectID, "START", 0); e != nil {
		t.Fatal(e)
	}
	s.status.LimitsUnrestricted = true
	if _, e = s.Tick(ctx); e != nil {
		t.Fatal(e)
	}
	v, _ := s.View(ctx, p.ProjectID)
	if v.Fleet.Working != 20 || v.Fleet.Target != 24 || v.Fleet.Gap != 4 || rt.calls != 0 {
		t.Fatalf("approval demand: %+v", v.Fleet)
	}
	v, e = s.ReleaseFleet(ctx, p.ProjectID)
	if e != nil || rt.calls != 1 || v.Fleet.LastReleaseKey == "" {
		t.Fatal("manual release not delivered", e)
	}
	if _, e = s.ReleaseFleet(ctx, p.ProjectID); e != nil || rt.calls != 1 {
		t.Fatal("duplicate released", e)
	}
	if _, e = s.SetFleetMode(ctx, p.ProjectID, "automatic"); e != nil {
		t.Fatal(e)
	}
	rt.d.FailedPRs = []string{"3@new"}
	now = now.Add(5 * time.Minute)
	if _, e = s.Tick(ctx); e != nil || rt.calls != 2 {
		t.Fatal("automatic release not delivered", e)
	}
	s2, e := New(dir, rt)
	if e != nil {
		t.Fatal(e)
	}
	v, _ = s2.View(ctx, p.ProjectID)
	if v.Fleet.Mode != "automatic" || v.Fleet.LastReleaseKey == "" || v.Mode != Paused {
		t.Fatal("checkpoint lost")
	}
	if _, e = s2.Action(ctx, p.ProjectID, "RESUME", 0); e != nil {
		t.Fatal(e)
	}
	s2.status.LimitsUnrestricted = true
	s2.clock = func() time.Time { return now.Add(time.Minute) }
	if _, e = s2.Tick(ctx); e != nil || rt.calls != 2 {
		t.Fatal("restart duplicated release", e)
	}
}

func TestCampaignFleetBusyRefusalRetriesApprovedBatch(t *testing.T) {
	dir, p := adoptionFixture(t)
	rt := &fleetFake{adoptionFake: adoptionFake{count: 1}, d: FleetDemand{Leader: "hydrogen", LeaderReady: true, Working: 1, UncoveredIssues: []int{1, 2}}, refused: true}
	s, e := New(dir, rt)
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	now := time.Now()
	s.clock = func() time.Time { return now }
	if _, e = s.Action(ctx, p.ProjectID, "START", 0); e != nil {
		t.Fatal(e)
	}
	s.status.LimitsUnrestricted = true
	v, e := s.ReleaseFleet(ctx, p.ProjectID)
	if e != nil || rt.calls != 1 || v.Fleet.LastReleaseKey != "" || v.Fleet.ApprovedKey == "" {
		t.Fatal("definite refusal consumed approval", e)
	}
	rt.refused = false
	now = now.Add(time.Minute)
	if _, e = s.Tick(ctx); e != nil || rt.calls != 2 {
		t.Fatal("approved batch was not retried", e)
	}
	v, _ = s.View(ctx, p.ProjectID)
	if v.Fleet.LastReleaseKey == "" || v.Fleet.ApprovedKey != "" {
		t.Fatal("delivery receipt missing")
	}
	if _, e = s.ReleaseFleet(ctx, p.ProjectID); e != nil || rt.calls != 2 {
		t.Fatal("duplicate delivered", e)
	}
	rt.d.UncoveredIssues = []int{3}
	rt.fail = true
	now = now.Add(time.Minute)
	if _, e = s.ReleaseFleet(ctx, p.ProjectID); e != nil || rt.calls != 3 {
		t.Fatal("ambiguous delivery missing", e)
	}
	rt.fail = false
	rt.d.UncoveredIssues = []int{1, 2}
	now = now.Add(time.Minute)
	if _, e = s.ReleaseFleet(ctx, p.ProjectID); e != nil || rt.calls != 3 {
		t.Fatal("old fingerprint replayed", e)
	}
}

func TestCampaignFleetLeaderChangeDoesNotWaitForPreviousCooldown(t *testing.T) {
	dir, p := adoptionFixture(t)
	rt := &fleetFake{adoptionFake: adoptionFake{count: 1}, d: FleetDemand{Leader: "hydrogen", LeaderModel: "gemini-4-hydrogen-medium", LeaderReady: true, Working: 1, UncoveredIssues: []int{1}}}
	s, e := New(dir, rt)
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	now := time.Now()
	s.clock = func() time.Time { return now }
	if _, e = s.Action(ctx, p.ProjectID, "START", 0); e != nil {
		t.Fatal(e)
	}
	s.status.LimitsUnrestricted = true
	if _, e = s.SetFleetMode(ctx, p.ProjectID, "automatic"); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Tick(ctx); e != nil || rt.calls != 1 {
		t.Fatal("initial release", e, rt.calls)
	}
	rt.d.UncoveredIssues = []int{2}
	now = now.Add(time.Minute)
	if _, e = s.Tick(ctx); e != nil || rt.calls != 1 {
		t.Fatal("cooldown not enforced", e, rt.calls)
	}
	rt.d.Leader = "luna"
	rt.d.LeaderModel = "gpt-6-luna"
	now = now.Add(time.Minute)
	if _, e = s.Tick(ctx); e != nil || rt.calls != 2 {
		t.Fatal("new leader did not receive release", e, rt.calls)
	}
	v, _ := s.View(ctx, p.ProjectID)
	if v.Fleet.LastReleaseLeader != "luna" || v.Fleet.LeaderModel != "gpt-6-luna" {
		t.Fatal("leader receipt mismatch")
	}
}
