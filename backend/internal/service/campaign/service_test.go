package campaign

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type fakeRuntime struct {
	observations map[string]Observation
	dispatches   []DispatchRequest
	nudges       []bool
	nudgeResults map[string]NudgeResult
	nudgeErrors  map[string]error
}

type gatedRuntime struct {
	*fakeRuntime
	started chan struct{}
	release chan struct{}
	calls   int
}

func (g *gatedRuntime) Dispatch(ctx context.Context, r DispatchRequest) (DispatchResult, error) {
	g.calls++
	if g.calls == 1 {
		close(g.started)
		<-g.release
	}
	return g.fakeRuntime.Dispatch(ctx, r)
}

func (f *fakeRuntime) Observe(_ context.Context, b Binding) (Observation, error) {
	if o, ok := f.observations[b.WorkerID]; ok {
		if o.SessionID == "" {
			o.SessionID = b.SessionID
		}
		if o.ThreadID == "" {
			o.ThreadID = b.ThreadID
		}
		if o.DispatchToken == "" {
			o.DispatchToken = b.DispatchToken
		}
		if o.IssueID == "" {
			o.IssueID = b.IssueID
		}
		return o, nil
	}
	state := Standby
	if b.DispatchToken != "" {
		state = Working
	}
	return Observation{State: state, SessionID: b.SessionID, ThreadID: b.ThreadID, DispatchToken: b.DispatchToken, IssueID: b.IssueID}, nil
}
func (f *fakeRuntime) Dispatch(_ context.Context, r DispatchRequest) (DispatchResult, error) {
	f.dispatches = append(f.dispatches, r)
	return DispatchResult{Accepted: true, SessionID: r.SessionID, ThreadID: r.ThreadID, Token: r.Token, State: Working}, nil
}
func (f *fakeRuntime) Nudge(_ context.Context, b Binding, _ string, paused bool) (NudgeResult, error) {
	f.nudges = append(f.nudges, paused)
	if e := f.nudgeErrors[b.WorkerID]; e != nil {
		return NudgeResult{}, e
	}
	if r, ok := f.nudgeResults[b.WorkerID]; ok {
		return r, nil
	}
	return NudgeResult{Changed: false, State: "preserved", Goal: "existing goal"}, nil
}

func fixture(t *testing.T, workerCount int) (string, Plan) {
	t.Helper()
	dir := t.TempDir()
	base := filepath.Join(dir, "campaign")
	if err := os.MkdirAll(base, 0700); err != nil {
		t.Fatal(err)
	}
	p := Plan{ProjectID: "mj292-fresh", CampaignID: "campaign-test", PoolLimit: workerCount, MinActiveWorkers: 40, Steps: []Step{{Number: 1, Objective: "do step", Observable: "observed result", Status: "PENDING"}}, Issues: []Issue{{ID: "issue-1", Title: "one", Objective: "deliver", Steps: []int{1}, AcceptanceCriteria: []string{"observable"}, JourneyAcceptanceIssue: true}, {ID: "issue-2", Title: "two", Objective: "deliver next", DependsOn: []string{"issue-1"}, Steps: []int{1}, AcceptanceCriteria: []string{"observable"}}}}
	for i := 0; i < workerCount; i++ {
		role := roleOrder[i%4]
		issueID := ""
		if workerCount >= 4 && i < 4 {
			issueID = "issue-1"
		}
		p.Workers = append(p.Workers, Binding{WorkerID: string(rune('a' + i)), Role: role, SessionID: "session-" + string(rune('a'+i)), ThreadID: "thread-" + string(rune('a'+i)), IssueID: issueID})
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(base, "plan.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	return dir, p
}

func TestBootAlwaysPausedAndDoesNotDispatchUntilManualStart(t *testing.T) {
	dir, p := fixture(t, 4)
	rt := &fakeRuntime{}
	s, err := New(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.View(context.Background(), p.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if v.Mode != Paused || v.EverStarted {
		t.Fatalf("unexpected fresh status: %+v", v)
	}
	if v.Shortfall.Reason != "waiting for Dylan's manual Start" {
		t.Fatalf("paused shortfall does not explain manual gate: %+v", v.Shortfall)
	}
	if len(v.Issues[0].WorkerIDs) != 4 {
		t.Fatalf("prestart quartet not reserved: %+v", v.Issues[0])
	}
	revision := v.Revision
	if n, err := s.Tick(context.Background()); err != nil || n != 0 {
		t.Fatalf("paused observe tick = %d, %v", n, err)
	}
	v, _ = s.View(context.Background(), p.ProjectID)
	if v.Revision != revision {
		t.Fatal("never-started paused tick changed persisted revision")
	}
	if len(rt.dispatches) != 0 {
		t.Fatalf("paused tick dispatched %d turns", len(rt.dispatches))
	}
	_, err = s.Action(context.Background(), p.ProjectID, "START", 0)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.Tick(context.Background()); err != nil || n != 8 {
		t.Fatalf("running tick = %d, %v", n, err)
	}
	if len(rt.dispatches) != 4 {
		t.Fatalf("manual start dispatched %d turns, want 4", len(rt.dispatches))
	}
	reloaded, err := New(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	v, err = reloaded.View(context.Background(), p.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if v.Mode != Paused || !v.EverStarted {
		t.Fatalf("reload did not pause while preserving start history: %+v", v)
	}
	before := len(rt.dispatches)
	_, err = reloaded.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rt.dispatches) != before {
		t.Fatal("reload caused automatic dispatch")
	}
}

func TestPauseBlocksNewDispatchAndFinishedDoesNotCountAsWorking(t *testing.T) {
	dir, p := fixture(t, 4)
	rt := &fakeRuntime{}
	s, _ := New(dir, rt)
	_, _ = s.Action(context.Background(), p.ProjectID, "START", 0)
	_, _ = s.Tick(context.Background())
	if len(rt.dispatches) != 4 {
		t.Fatal(len(rt.dispatches))
	}
	_, err := s.Action(context.Background(), p.ProjectID, "PAUSE", 0)
	if err != nil {
		t.Fatal(err)
	}
	rt.observations = map[string]Observation{}
	for _, w := range p.Workers {
		rt.observations[w.WorkerID] = Observation{State: Finished}
	}
	_, err = s.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	v, _ := s.View(context.Background(), p.ProjectID)
	if v.Mode != Paused || v.Shortfall.Working != 0 || v.Shortfall.Unfilled != 40 {
		t.Fatalf("finished workers counted as active: %+v", v.Shortfall)
	}
	if len(rt.dispatches) != 4 {
		t.Fatal("pause allowed dispatch")
	}
}

func TestRequiresCompleteQuartetAndReportsHonestShortfall(t *testing.T) {
	dir, p := fixture(t, 3)
	rt := &fakeRuntime{}
	s, err := New(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.Action(context.Background(), p.ProjectID, "START", 0)
	_, err = s.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rt.dispatches) != 0 {
		t.Fatal("partial quartet dispatched")
	}
	v, _ := s.View(context.Background(), p.ProjectID)
	if v.Shortfall.Working != 0 || v.Shortfall.Unfilled != 40 || v.Shortfall.Standby != 3 {
		t.Fatalf("bad capacity report: %+v", v.Shortfall)
	}
}

func TestDuplicateBindingsRejected(t *testing.T) {
	dir, p := fixture(t, 4)
	p.Workers[1].ThreadID = p.Workers[0].ThreadID
	b, _ := json.Marshal(p)
	_ = os.WriteFile(filepath.Join(dir, "campaign", "plan.json"), b, 0600)
	if _, err := New(dir, &fakeRuntime{}); err == nil {
		t.Fatal("accepted duplicate thread binding")
	}
}

func TestPlanAcceptanceAndEvidenceAreRetainedOnlyAsBaseline(t *testing.T) {
	dir, p := fixture(t, 4)
	p.Issues[0].State = Accepted
	p.Issues[0].Evidence = []Evidence{{StepNumber: 1, Source: "old-pr", Summary: "historic pass"}}
	p.Steps[0].Status = "ACCEPTED"
	p.Steps[0].Evidence = []Evidence{{StepNumber: 1, Source: "prior-run", Summary: "old acceptance"}}
	b, _ := json.Marshal(p)
	_ = os.WriteFile(filepath.Join(dir, "campaign", "plan.json"), b, 0600)
	s, err := New(dir, &fakeRuntime{})
	if err != nil {
		t.Fatal(err)
	}
	v, _ := s.View(context.Background(), p.ProjectID)
	if v.Issues[0].State != Queued || v.Issues[0].BaselineStatus != "ACCEPTED" {
		t.Fatalf("historical issue acceptance not distinguished: %+v", v.Issues[0])
	}
	if v.Steps[0].Status != "BASELINE" || v.Steps[0].BaselineStatus != "ACCEPTED" || len(v.Steps[0].Evidence) != 1 || v.Steps[0].Evidence[0].Kind != "BASELINE" {
		t.Fatalf("historical evidence not preserved as baseline: %+v", v.Steps[0])
	}
	if v.Mode == Completed {
		t.Fatal("baseline intake marked campaign complete")
	}
}

func TestRoleObjectivesCarryPlanScopeAndIndependentReview(t *testing.T) {
	dir, p := fixture(t, 4)
	p.Issues = p.Issues[:1]
	p.Issues[0].OwnedPaths = []string{"backend/service/x.go"}
	p.Issues[0].Constraints = []string{"reuse current PR"}
	p.Issues[0].PRs = []int{123}
	p.Issues[0].RoleObjectives = map[string]string{"scope": "inspect the exact PR"}
	p.Steps[0].PRs = []int{124}
	b, _ := json.Marshal(p)
	_ = os.WriteFile(filepath.Join(dir, "campaign", "plan.json"), b, 0600)
	rt := &fakeRuntime{}
	s, _ := New(dir, rt)
	_, _ = s.Action(context.Background(), p.ProjectID, "START", 0)
	if _, err := s.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, req := range rt.dispatches {
		seen[req.Role] = req.Objective
	}
	if !strings.Contains(seen["scope"], "inspect the exact PR") || !strings.Contains(seen["scope"], "#123") || !strings.Contains(seen["scope"], "#124") || !strings.Contains(seen["implementation"], "backend/service/x.go") || !strings.Contains(seen["implementation"], "reuse current PR") || !strings.Contains(seen["review"], "Independently review") {
		t.Fatalf("role-specific scope missing: %+v", seen)
	}
}

func TestNudgePreservesExistingGoalsAndReportsUnavailableWorkers(t *testing.T) {
	dir, p := fixture(t, 4)
	rt := &fakeRuntime{nudgeResults: map[string]NudgeResult{"a": {Changed: true, Goal: "new", State: "active"}}, nudgeErrors: map[string]error{"b": errors.New("thread not found")}}
	s, err := New(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	n, err := s.Nudge(context.Background(), p.ProjectID)
	if err != nil || n != 4 {
		t.Fatalf("nudge = %d, %v", n, err)
	}
	v, _ := s.View(context.Background(), p.ProjectID)
	r := v.LastNudgeReport
	if r.Changed != 1 || r.Preserved != 2 || r.Unavailable != 1 || len(r.Results) != 4 {
		t.Fatalf("bad nudge report: %+v", r)
	}
	if v.LastNudgeAt.IsZero() {
		t.Fatal("manual nudge did not persist its timestamp")
	}
	for _, paused := range rt.nudges {
		if !paused {
			t.Fatal("prestart nudge did not pass paused=true")
		}
	}
	_, _ = s.Nudge(context.Background(), p.ProjectID)
	v, _ = s.View(context.Background(), p.ProjectID)
	if v.LastNudgeReport.Changed != 1 {
		t.Fatal("second nudge did not report provider idempotence")
	}
}

func TestManualNudgeKeepsFinishedWorkersPaused(t *testing.T) {
	dir, p := fixture(t, 4)
	rt := &fakeRuntime{}
	s, err := New(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.Action(ctx, p.ProjectID, "START", 0); err != nil {
		t.Fatal(err)
	}
	for i := range s.status.Workers {
		s.status.Workers[i].State = Finished
	}
	n, err := s.Nudge(ctx, p.ProjectID)
	if err != nil || n != 4 {
		t.Fatalf("nudge = %d, %v", n, err)
	}
	for _, paused := range rt.nudges {
		if !paused {
			t.Fatal("manual nudge tried to create an active goal for a finished worker")
		}
	}
}

func TestTimerValidationAndOnlyRunsWhileRunning(t *testing.T) {
	dir, p := fixture(t, 4)
	rt := &fakeRuntime{}
	s, _ := New(dir, rt)
	if _, err := s.Action(context.Background(), p.ProjectID, "NUDGE_INTERVAL", 7); err == nil {
		t.Fatal("accepted unsupported interval")
	}
	_, err := s.Action(context.Background(), p.ProjectID, "NUDGE_INTERVAL", 5)
	if err != nil {
		t.Fatal(err)
	}
	s.clock = func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }
	if _, err = s.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rt.nudges) != 0 {
		t.Fatal("timer nudged while paused")
	}
	_, _ = s.Action(context.Background(), p.ProjectID, "START", 0)
	_, err = s.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rt.nudges) != 4 {
		t.Fatalf("running timer nudges = %d", len(rt.nudges))
	}
	for _, paused := range rt.nudges {
		if paused {
			t.Fatal("running timer passed paused=true")
		}
	}
}

func TestCompletionNeedsEvidenceForEveryLinkedStep(t *testing.T) {
	dir, p := fixture(t, 4)
	p.Issues = p.Issues[:1]
	p.Issues[0].Steps = []int{1, 2}
	p.Steps = append(p.Steps, Step{Number: 2, Objective: "step two", Observable: "result two"})
	b, _ := json.Marshal(p)
	_ = os.WriteFile(filepath.Join(dir, "campaign", "plan.json"), b, 0600)
	rt := &fakeRuntime{}
	s, err := New(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.Action(context.Background(), p.ProjectID, "START", 0)
	_, _ = s.Tick(context.Background())
	v, _ := s.View(context.Background(), p.ProjectID)
	result := verifiedResult(v, "issue-1", "CONNECTED_RUN", []Evidence{{StepNumber: 1, Source: "test", Summary: "step one"}})
	if _, err = s.RecordVerifiedIssueResult(context.Background(), p.ProjectID, result); err == nil {
		t.Fatal("accepted connected issue without evidence for every linked step")
	}
	v, _ = s.View(context.Background(), p.ProjectID)
	if v.Issues[0].State == Accepted || v.Steps[0].Status == "ACCEPTED" || v.Steps[1].Status == "ACCEPTED" {
		t.Fatal("rejected incomplete receipt changed acceptance state")
	}
}

func TestLocalReceiptCompletesOnlyScopedIssueAndConnectedReceiptCompletesJourney(t *testing.T) {
	dir, p := fixture(t, 4)
	p.Issues[0].JourneyAcceptanceIssue = false
	p.Issues[1].JourneyAcceptanceIssue = true
	p.Steps[0].Status = "PENDING"
	b, _ := json.Marshal(p)
	_ = os.WriteFile(filepath.Join(dir, "campaign", "plan.json"), b, 0600)
	rt := &fakeRuntime{}
	s, err := New(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.Action(context.Background(), p.ProjectID, "START", 0)
	if _, err = s.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, _ := s.View(context.Background(), p.ProjectID)
	local := verifiedResult(v, "issue-1", "LOCAL_ISSUE", []Evidence{{StepNumber: 1, Source: "preflight", Summary: "local check passed"}})
	if _, err = s.RecordVerifiedIssueResult(context.Background(), p.ProjectID, local); err != nil {
		t.Fatal(err)
	}
	v, _ = s.View(context.Background(), p.ProjectID)
	if v.Issues[0].State != Accepted || v.Issues[0].AcceptanceScope != "LOCAL_ISSUE" || v.Issues[0].ConnectedAccepted || v.Steps[0].Status == "ACCEPTED" || v.Mode == Completed {
		t.Fatalf("local result promoted journey acceptance: issue=%+v step=%+v mode=%s", v.Issues[0], v.Steps[0], v.Mode)
	}
	rt.observations = map[string]Observation{}
	for _, w := range v.Workers {
		if w.IssueID == "issue-1" {
			rt.observations[w.WorkerID] = Observation{State: Finished, IssueID: w.IssueID, DispatchToken: w.DispatchToken}
		}
	}
	if _, err = s.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, _ = s.View(context.Background(), p.ProjectID)
	if v.Issues[1].State != Active {
		t.Fatalf("final connected issue not dispatched: %+v", v.Issues[1])
	}
	connected := verifiedResult(v, "issue-2", "CONNECTED_RUN", []Evidence{{StepNumber: 1, Source: "connected-run", Summary: "observable passed"}})
	if _, err = s.RecordVerifiedIssueResult(context.Background(), p.ProjectID, connected); err != nil {
		t.Fatal(err)
	}
	v, _ = s.View(context.Background(), p.ProjectID)
	if !v.Issues[1].ConnectedAccepted || v.Steps[0].Status != "ACCEPTED" || v.Mode != Completed {
		t.Fatalf("verified connected receipt not reflected: issue=%+v step=%+v mode=%s", v.Issues[0], v.Steps[0], v.Mode)
	}
	reloaded, err := New(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	v, _ = reloaded.View(context.Background(), p.ProjectID)
	if v.Mode != Completed {
		t.Fatalf("terminal completion was demoted on restart: %s", v.Mode)
	}
}

func TestFinishedQuartetStopsRedispatchAndVerifiedReceiptSurvivesRefill(t *testing.T) {
	dir, p := fixture(t, 8)
	p.Issues[0].JourneyAcceptanceIssue = false
	p.Issues[1].JourneyAcceptanceIssue = true
	planBytes, _ := json.Marshal(p)
	_ = os.WriteFile(filepath.Join(dir, "campaign", "plan.json"), planBytes, 0600)
	rt := &fakeRuntime{}
	s, err := New(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.Action(context.Background(), p.ProjectID, "START", 0)
	if _, err = s.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(rt.dispatches) != 4 {
		t.Fatalf("initial dispatches=%d", len(rt.dispatches))
	}
	v, _ := s.View(context.Background(), p.ProjectID)
	rt.observations = map[string]Observation{}
	for _, w := range v.Workers {
		if w.IssueID == "issue-1" {
			rt.observations[w.WorkerID] = Observation{State: Finished, IssueID: w.IssueID, DispatchToken: w.DispatchToken}
		}
	}
	if _, err = s.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, _ = s.View(context.Background(), p.ProjectID)
	if v.Issues[0].State != IssueBlocked || len(rt.dispatches) != 4 {
		t.Fatalf("finished quartet was redispatched: issue=%s dispatches=%d", v.Issues[0].State, len(rt.dispatches))
	}
	local := verifiedResult(v, "issue-1", "LOCAL_ISSUE", []Evidence{{StepNumber: 1, Source: "scoped-review", Summary: "local task passed"}})
	if _, err = s.RecordVerifiedIssueResult(context.Background(), p.ProjectID, local); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, _ = s.View(context.Background(), p.ProjectID)
	if len(rt.dispatches) != 8 || v.Issues[1].State != Active {
		t.Fatalf("freed quartet was not reused: dispatches=%d issue2=%s", len(rt.dispatches), v.Issues[1].State)
	}
	connected := verifiedResult(v, "issue-2", "CONNECTED_RUN", []Evidence{{StepNumber: 1, Source: "connected-run", Summary: "observable passed"}})
	if _, err = s.RecordVerifiedIssueResult(context.Background(), p.ProjectID, connected); err != nil {
		t.Fatalf("persisted run bindings did not survive reassignment: %v", err)
	}
	v, _ = s.View(context.Background(), p.ProjectID)
	if !v.Issues[1].ConnectedAccepted || v.Steps[0].Status != "ACCEPTED" || v.Mode != Completed {
		t.Fatalf("incorrect scoped/journey completion split: issue=%+v step=%+v mode=%s", v.Issues[0], v.Steps[0], v.Mode)
	}
}

func TestPauseDuringRefillStopsAfterCurrentProviderRequest(t *testing.T) {
	dir, p := fixture(t, 4)
	rt := &gatedRuntime{fakeRuntime: &fakeRuntime{}, started: make(chan struct{}), release: make(chan struct{})}
	s, err := New(dir, rt)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.Action(context.Background(), p.ProjectID, "START", 0)
	tickDone := make(chan error, 1)
	go func() { _, e := s.Tick(context.Background()); tickDone <- e }()
	<-rt.started
	pauseDone := make(chan error, 1)
	go func() { _, e := s.Action(context.Background(), p.ProjectID, "PAUSE", 0); pauseDone <- e }()
	deadline := time.Now().Add(time.Second)
	for !s.pauseIntent.Load() && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if !s.pauseIntent.Load() {
		t.Fatal("pause intent was not raised while Tick held the service lock")
	}
	close(rt.release)
	if err := <-tickDone; err != nil {
		t.Fatal(err)
	}
	if err := <-pauseDone; err != nil {
		t.Fatal(err)
	}
	v, _ := s.View(context.Background(), p.ProjectID)
	if v.Mode != Paused || rt.calls != 1 || len(rt.dispatches) != 1 {
		t.Fatalf("pause did not stop refill between provider requests: mode=%s calls=%d dispatched=%d", v.Mode, rt.calls, len(rt.dispatches))
	}
}

func verifiedResult(st Status, issueID, scope string, evidence []Evidence) VerifiedIssueResult {
	issue, _ := findIssue(st.Issues, issueID)
	r := VerifiedIssueResult{Scope: scope, CampaignID: st.CampaignID, IssueID: issueID, IssueRunToken: issue.RunToken, ConnectedRunID: "connected-run-1", SourceRevision: "sha256:source-revision", ReviewerWorkerID: "", IndependentArtifacts: []string{"review.json", "run-receipt.json"}, Evidence: evidence}
	if len(issue.RunBindings) > 0 {
		r.CurrentBindings = append(r.CurrentBindings, issue.RunBindings...)
	} else {
		for _, w := range st.Workers {
			if w.IssueID != issueID {
				continue
			}
			b := w.Binding
			b.DispatchToken = w.DispatchToken
			b.DispatchConfirmed = w.DispatchConfirmed
			r.CurrentBindings = append(r.CurrentBindings, b)
		}
	}
	for _, b := range r.CurrentBindings {
		if b.Role == "review" {
			r.ReviewerWorkerID = b.WorkerID
		}
	}
	if scope == "LOCAL_ISSUE" {
		r.ConnectedRunID = ""
	}
	return r
}
