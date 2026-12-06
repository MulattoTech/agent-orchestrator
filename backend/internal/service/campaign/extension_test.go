package campaign

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func fixtureWithExtensionCapacity(t *testing.T, capacity int) (string, Plan) {
	t.Helper()
	dir, plan := fixture(t, 4)
	plan.PoolLimit = capacity
	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "campaign", "plan.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return dir, plan
}

func TestReadinessAlternativeRequiresVerifiedScopedCoverage(t *testing.T) {
	dir, plan := fixture(t, 0)
	plan.Issues[0].JourneyAcceptanceIssue = false
	plan.Issues[1].JourneyAcceptanceIssue = true
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "campaign", "plan.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	svc, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ext := PlanExtension{ID: "reviewed-readiness", BasePlanSHA256: svc.status.PlanSHA256,
		Issues: []Issue{{ID: "evidence", Title: "Complete independent readiness evidence", Objective: "verify local readiness",
			Steps: []int{1}, AcceptanceCriteria: []string{"exact revision and independent review"},
			RoleObjectives: map[string]string{"scope": "Check ownership", "implementation": "Make the scoped fix", "test": "Run checks", "review": "Inspect the evidence"}}},
		ReadinessAlternatives: []ReadinessAlternative{{PrerequisiteIssueID: "issue-1", EvidenceIssueID: "evidence"}},
	}
	if _, err := svc.ExtendPlan(ctx, plan.ProjectID, ext); err != nil {
		t.Fatal(err)
	}
	svc, err = New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if svc.dependenciesAccepted(plan.Issues[1]) {
		t.Fatal("an unreviewed alternative released the journey")
	}
	evidence := &svc.status.Issues[findIssueIndex(svc.status.Issues, "evidence")]
	evidence.State, evidence.AcceptanceScope = Accepted, "LOCAL_ISSUE"
	evidence.ReviewerWorkerID, evidence.SourceRevision = "reviewer", "source"
	evidence.RunToken = issueRunToken(plan.CampaignID, evidence.ID)
	evidence.IndependentArtifacts = []string{"review"}
	if svc.dependenciesAccepted(plan.Issues[1]) {
		t.Fatal("an alternative without verified step coverage released the journey")
	}
	evidence.Evidence = []Evidence{{StepNumber: 1, Kind: "LOCAL_ISSUE", CampaignID: plan.CampaignID,
		IssueRunToken: evidence.RunToken, ReviewerWorkerID: "reviewer", SourceRevision: "source"}}
	if !svc.dependenciesAccepted(plan.Issues[1]) || svc.status.Steps[0].Status == "ACCEPTED" || svc.status.Issues[0].State == Accepted {
		t.Fatal("verified local readiness did not exclusively release scheduling")
	}
	journey := &svc.status.Issues[1]
	journey.State, journey.ConnectedAccepted = Accepted, true
	journey.RunToken, journey.ReviewerWorkerID = "connected-token", "journey-reviewer"
	journey.SourceRevision, journey.ConnectedRunID = "connected-source", "run-1"
	step := &svc.status.Steps[0]
	step.Status = "ACCEPTED"
	step.Evidence = []Evidence{{Kind: "CONNECTED_RUN", CampaignID: plan.CampaignID,
		IssueRunToken: journey.RunToken, ReviewerWorkerID: journey.ReviewerWorkerID,
		SourceRevision: journey.SourceRevision, ConnectedRunID: journey.ConnectedRunID, Source: "receipt", Summary: "reviewed"}}
	if !allAccepted(svc.status.Issues, svc.status.Steps, plan.CampaignID, svc.plan.ReadinessAlternatives) {
		t.Fatal("verified alternative did not satisfy the superseded prerequisite in completion")
	}
	step.Evidence = nil
	if allAccepted(svc.status.Issues, svc.status.Steps, plan.CampaignID, svc.plan.ReadinessAlternatives) {
		t.Fatal("local proof stood in for connected acceptance")
	}
}

func idleWorkerExtension(baseHash, id string, first int, count int) PlanExtension {
	extension := PlanExtension{ID: id, BasePlanSHA256: baseHash}
	roles := []string{"scope", "implementation", "test", "review"}
	for i := 0; i < count; i++ {
		workerID := fmt.Sprintf("extra-worker-%d", first+i)
		extension.Workers = append(extension.Workers, Binding{
			ProjectID:  "mj292-fresh",
			CampaignID: "campaign-test",
			WorkerID:   workerID,
			Role:       roles[i%len(roles)],
			SessionID:  "session-" + workerID,
			ThreadID:   "thread-" + workerID,
		})
	}
	return extension
}

func issueExtension(baseHash string) PlanExtension {
	extension := PlanExtension{
		ID:             "issues-and-workers-1",
		BasePlanSHA256: baseHash,
		Issues: []Issue{{
			ID:                 "issue-3",
			Title:              "new verified work",
			Objective:          "complete the newly scoped acceptance",
			OwnedPaths:         []string{"backend/internal/service/newarea"},
			Steps:              []int{1},
			AcceptanceCriteria: []string{"the new behavior has an observable acceptance result"},
			RoleObjectives: map[string]string{
				"scope":          "verify issue scope and reusable PRs",
				"implementation": "implement the assigned behavior",
				"test":           "verify positive and failure behavior",
				"review":         "independently review the implementation",
			},
		}},
	}
	for _, role := range []string{"scope", "implementation", "test", "review"} {
		workerID := "new-" + role
		extension.Workers = append(extension.Workers, Binding{
			ProjectID:  "mj292-fresh",
			CampaignID: "campaign-test",
			WorkerID:   workerID,
			Role:       role,
			SessionID:  "new-session-" + workerID,
			ThreadID:   "new-thread-" + workerID,
			IssueID:    "issue-3",
		})
	}
	return extension
}

func sealExtension(t *testing.T, extension PlanExtension) PlanExtension {
	t.Helper()
	digest, err := planExtensionDigest(extension)
	if err != nil {
		t.Fatal(err)
	}
	extension.Digest = digest
	return extension
}

func TestExtendPlanPersistsAppendOnlyExtensionAndReplaysIdempotently(t *testing.T) {
	dir, base := fixtureWithExtensionCapacity(t, 8)
	runtime := &fakeRuntime{}
	service, err := New(dir, runtime)
	if err != nil {
		t.Fatal(err)
	}
	baseBytes, err := os.ReadFile(filepath.Join(dir, "campaign", "plan.json"))
	if err != nil {
		t.Fatal(err)
	}
	baseDigest := sha256.Sum256(baseBytes)
	baseHash := hex.EncodeToString(baseDigest[:])
	before, _ := service.View(context.Background(), base.ProjectID)
	extension := idleWorkerExtension(baseHash, "workers-1", 0, 4)

	after, err := service.ExtendPlan(context.Background(), base.ProjectID, extension)
	if err != nil {
		t.Fatalf("extend paused campaign: %v", err)
	}
	if after.Mode != Paused || len(after.Workers) != 8 || len(after.PlanExtensions) != 1 {
		t.Fatalf("extension status = mode %s, workers %d, records %d", after.Mode, len(after.Workers), len(after.PlanExtensions))
	}
	if after.Revision != before.Revision+1 || after.Shortfall.Working != 0 || after.Shortfall.Standby != 8 {
		t.Fatalf("extension changed dispatch state or bad shortfall: %+v", after.Shortfall)
	}
	if !reflect.DeepEqual(after.Workers[:len(before.Workers)], before.Workers) {
		t.Fatal("extension changed an existing worker binding or state")
	}
	planBytesAfter, err := os.ReadFile(filepath.Join(dir, "campaign", "plan.json"))
	if err != nil || !reflect.DeepEqual(baseBytes, planBytesAfter) {
		t.Fatalf("immutable plan.json changed: err=%v", err)
	}
	if len(runtime.dispatches) != 0 {
		t.Fatalf("extension dispatched %d turns", len(runtime.dispatches))
	}

	retry, err := service.ExtendPlan(context.Background(), base.ProjectID, extension)
	if err != nil {
		t.Fatalf("retry exact extension: %v", err)
	}
	if retry.Revision != after.Revision || len(retry.Workers) != 8 || len(retry.PlanExtensions) != 1 {
		t.Fatalf("idempotent retry changed status: revision %d workers %d records %d", retry.Revision, len(retry.Workers), len(retry.PlanExtensions))
	}
	reloaded, err := New(dir, runtime)
	if err != nil {
		t.Fatalf("restart with extension: %v", err)
	}
	status, err := reloaded.View(context.Background(), base.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Mode != Paused || len(status.Workers) != 8 || len(status.PlanExtensions) != 1 || status.PlanSHA256 != before.PlanSHA256 {
		t.Fatalf("restart lost extension or base pin: %+v", status)
	}
	if len(runtime.dispatches) != 0 {
		t.Fatalf("restart with extension dispatched %d turns", len(runtime.dispatches))
	}
}

func TestExtendPlanAppendsIssueWithCompleteDistinctQuartet(t *testing.T) {
	dir, base := fixtureWithExtensionCapacity(t, 8)
	service, err := New(dir, &fakeRuntime{})
	if err != nil {
		t.Fatal(err)
	}
	extension := issueExtension(service.status.PlanSHA256)
	status, err := service.ExtendPlan(context.Background(), base.ProjectID, extension)
	if err != nil {
		t.Fatalf("append issue with quartet: %v", err)
	}
	issue, ok := findIssue(status.Issues, "issue-3")
	if !ok || issue.State != Queued || len(issue.WorkerIDs) != 4 || issue.ConnectedAccepted {
		t.Fatalf("new issue status = %+v", issue)
	}
	for _, worker := range status.Workers[4:] {
		if worker.IssueID != "issue-3" || worker.State != Standby || worker.DispatchToken != "" {
			t.Fatalf("new issue worker was not idle and exactly assigned: %+v", worker)
		}
	}
	if !reflect.DeepEqual(service.plan.Steps, base.Steps) || len(service.plan.Issues) != len(base.Issues)+1 {
		t.Fatal("extension changed the original step inventory or failed to append the issue")
	}
}

func TestExtendPlanRejectsConflictsAndRollsBackFailedPersistence(t *testing.T) {
	dir, base := fixtureWithExtensionCapacity(t, 12)
	service, err := New(dir, &fakeRuntime{})
	if err != nil {
		t.Fatal(err)
	}
	first := idleWorkerExtension(service.status.PlanSHA256, "workers-1", 0, 4)
	if _, err := service.ExtendPlan(context.Background(), base.ProjectID, first); err != nil {
		t.Fatal(err)
	}
	before, _ := service.View(context.Background(), base.ProjectID)
	conflict := idleWorkerExtension(service.status.PlanSHA256, "workers-1", 4, 4)
	if _, err := service.ExtendPlan(context.Background(), base.ProjectID, conflict); err == nil {
		t.Fatal("accepted extension ID reused with a different payload")
	}
	if after, _ := service.View(context.Background(), base.ProjectID); after.Revision != before.Revision || len(after.Workers) != len(before.Workers) {
		t.Fatal("extension conflict changed in-memory status")
	}

	blocker := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	originalDir := service.dir
	service.dir = filepath.Join(blocker, "campaign")
	second := idleWorkerExtension(service.status.PlanSHA256, "workers-2", 8, 4)
	if _, err := service.ExtendPlan(context.Background(), base.ProjectID, second); err == nil {
		t.Fatal("expected persistence failure")
	}
	service.dir = originalDir
	afterFailure, _ := service.View(context.Background(), base.ProjectID)
	if afterFailure.Revision != before.Revision || len(afterFailure.Workers) != len(before.Workers) || len(afterFailure.PlanExtensions) != len(before.PlanExtensions) {
		t.Fatalf("persistence failure did not roll back memory: %+v", afterFailure)
	}
	reloaded, err := New(dir, &fakeRuntime{})
	if err != nil {
		t.Fatal(err)
	}
	persisted, _ := reloaded.View(context.Background(), base.ProjectID)
	if len(persisted.Workers) != len(before.Workers) || len(persisted.PlanExtensions) != 1 {
		t.Fatalf("failed extension leaked to disk: workers=%d extensions=%d", len(persisted.Workers), len(persisted.PlanExtensions))
	}
}

func TestExtendPlanRejectsRunningModeAndWrongBasePin(t *testing.T) {
	dir, base := fixtureWithExtensionCapacity(t, 8)
	service, err := New(dir, &fakeRuntime{})
	if err != nil {
		t.Fatal(err)
	}
	extension := idleWorkerExtension(service.status.PlanSHA256, "workers-1", 0, 4)
	if _, err := service.Action(context.Background(), base.ProjectID, "START", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ExtendPlan(context.Background(), base.ProjectID, extension); err == nil {
		t.Fatal("accepted extension while running")
	}

	baseHash := service.status.PlanSHA256
	badPin := idleWorkerExtension("wrong-base-pin", "workers-2", 0, 4)
	badPin = sealExtension(t, badPin)
	if _, err := applyPlanExtensions(base, baseHash, []PlanExtension{badPin}); err == nil {
		t.Fatal("replayed extension tied to another base plan")
	}
}

func TestApplyPlanExtensionsIsIdempotentButRejectsDigestConflicts(t *testing.T) {
	_, base := fixtureWithExtensionCapacity(t, 8)
	data, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	baseDigest := sha256.Sum256(data)
	baseHash := hex.EncodeToString(baseDigest[:])
	first := idleWorkerExtension(baseHash, "workers-1", 0, 4)
	first = sealExtension(t, first)

	once, err := applyPlanExtensions(base, baseHash, []PlanExtension{first})
	if err != nil {
		t.Fatal(err)
	}
	twice, err := applyPlanExtensions(base, baseHash, []PlanExtension{first, first})
	if err != nil {
		t.Fatal(err)
	}
	if len(once.Workers) != len(base.Workers)+4 || len(twice.Workers) != len(once.Workers) {
		t.Fatalf("replay duplicated workers: once=%d twice=%d", len(once.Workers), len(twice.Workers))
	}
	conflict := first
	conflict.Workers = append([]Binding(nil), first.Workers...)
	conflict.Workers[0].WorkerID = "different-worker"
	conflict.Digest, err = planExtensionDigest(conflict)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := applyPlanExtensions(base, baseHash, []PlanExtension{first, conflict}); err == nil {
		t.Fatal("replayed duplicate extension id with different payload")
	}
}
