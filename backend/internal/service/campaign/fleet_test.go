package campaign

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// An operator can exercise the exact staged plan, durable status and proposed
// bindings with an in-memory provider. This never writes to the selected inputs.
func TestPreparedFleetOnIsolatedCopy(t *testing.T) {
	source := os.Getenv("AO_CAMPAIGN_TEST_INPUT")
	extensionPath := os.Getenv("AO_CAMPAIGN_TEST_EXTENSION")
	if source == "" || extensionPath == "" {
		t.Skip("operator-selected campaign inputs required")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "campaign")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"plan.json", "status.json"} {
		data, err := os.ReadFile(filepath.Join(source, name))
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(target, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(extensionPath)
	if err != nil {
		t.Fatal(err)
	}
	var ext PlanExtension
	if err = json.Unmarshal(raw, &ext); err != nil {
		t.Fatal(err)
	}
	rt := &fakeRuntime{}
	s, err := New(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id := s.plan.ProjectID
	v, err := s.ExtendPlan(ctx, id, ext)
	if err != nil {
		t.Fatal(err)
	}
	if v.Mode != Paused || v.EverStarted || len(v.Steps) != 60 || len(v.Workers) != 40 {
		t.Fatalf("unexpected expanded plan: %s, %d steps, %d workers", v.Mode, len(v.Steps), len(v.Workers))
	}
	r, err := New(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.ExtendPlan(ctx, id, ext); err != nil {
		t.Fatal(err)
	}
	if len(rt.dispatches) != 0 {
		t.Fatal("extension or restart dispatched")
	}
	for _, action := range []string{"START", "PAUSE", "RESUME"} {
		if _, err = r.Action(ctx, id, action, 0); err != nil {
			t.Fatal(err)
		}
		if _, err = r.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if len(rt.dispatches) != 40 {
			t.Fatalf("%s left %d sends; want 40 unique sends across lifecycle", action, len(rt.dispatches))
		}
	}
	teams := map[string]map[string]string{}
	for _, send := range rt.dispatches {
		if teams[send.IssueID] == nil {
			teams[send.IssueID] = map[string]string{}
		}
		teams[send.IssueID][send.Role] = send.ThreadID
	}
	if len(teams) != 10 {
		t.Fatalf("actual prepared plan dispatched %d issues", len(teams))
	}
	for issue, roles := range teams {
		if len(roles) != 4 {
			t.Fatalf("%s missing roles: %v", issue, roles)
		}
	}
}

func TestFortyDistinctWorkersStartInTenQuartets(t *testing.T) {
	dir, p := fixture(t, 0)
	p.PoolLimit = 50
	p.Workers = nil
	p.Issues = nil
	for n := 0; n < 12; n++ {
		p.Issues = append(p.Issues, Issue{ID: fmt.Sprintf("issue-%02d", n), Title: "Independent bounded qualification", Objective: "Run the scoped fixture", Steps: []int{1}})
	}
	p.Issues[11].JourneyAcceptanceIssue = true
	p.Issues[11].DependsOn = []string{"issue-00"}
	for n := 0; n < 40; n++ {
		id := fmt.Sprintf("%02d", n)
		p.Workers = append(p.Workers, Binding{WorkerID: "worker-" + id, Role: roleOrder[n%4], SessionID: "session-" + id, ThreadID: "thread-" + id})
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "campaign", "plan.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	fake := &fakeRuntime{}
	svc, err := New(dir, fake)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err = svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fake.dispatches) != 0 {
		t.Fatal("boot dispatched work")
	}
	if _, err = svc.Action(ctx, p.ProjectID, "START", 0); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	view, err := svc.View(ctx, p.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.dispatches) != 40 || view.Shortfall.Working != 40 {
		t.Fatalf("dispatches=%d, counts=%+v", len(fake.dispatches), view.Shortfall)
	}
	assignments := map[string]map[string]bool{}
	threads := map[string]bool{}
	for _, r := range fake.dispatches {
		if threads[r.ThreadID] {
			t.Fatalf("duplicate worker thread %s", r.ThreadID)
		}
		threads[r.ThreadID] = true
		if assignments[r.IssueID] == nil {
			assignments[r.IssueID] = map[string]bool{}
		}
		assignments[r.IssueID][r.Role] = true
	}
	if len(assignments) != 10 {
		t.Fatalf("%d active issues", len(assignments))
	}
	for id, roles := range assignments {
		for _, role := range roleOrder {
			if !roles[role] {
				t.Fatalf("%s missing %s", id, role)
			}
		}
	}
	for _, action := range []string{"PAUSE", "RESUME"} {
		if _, err = svc.Action(ctx, p.ProjectID, action, 0); err != nil {
			t.Fatal(err)
		}
		if _, err = svc.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if len(fake.dispatches) != 40 {
			t.Fatalf("duplicate dispatch after %s: %d", action, len(fake.dispatches))
		}
	}
}
