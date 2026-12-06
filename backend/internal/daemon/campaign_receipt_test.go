package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/campaign"
	"github.com/aoagents/agent-orchestrator/backend/internal/sessionartifacts"
)

type receiptFixture struct {
	input    CampaignReceiptVerifyInput
	manifest campaignReceiptManifest
	bundle   string
	dataDir  string
}

func TestVerifyCampaignReceiptBundleLocalIssue(t *testing.T) {
	f := newReceiptFixture(t)
	before := gitTest(t, f.input.ProjectRoot, "rev-parse", "HEAD")
	result, err := VerifyCampaignReceiptBundle(context.Background(), f.input)
	if err != nil {
		t.Fatal(err)
	}
	if result.Scope != "LOCAL_ISSUE" || result.ConnectedRunID != "" {
		t.Fatalf("result scope = %q, connected run = %q", result.Scope, result.ConnectedRunID)
	}
	if result.CampaignID != "campaign-1" || result.IssueID != "issue-1" || result.IssueRunToken != "run-token-1" {
		t.Fatalf("result identity = %#v", result)
	}
	if result.SourceRevision != f.manifest.SourceRevision || result.ReviewerWorkerID != "worker-review" {
		t.Fatalf("source/reviewer = %q/%q", result.SourceRevision, result.ReviewerWorkerID)
	}
	if len(result.CurrentBindings) != 4 || len(result.IndependentArtifacts) != 2 || len(result.Evidence) != 2 {
		t.Fatalf("binding/artifact/evidence counts = %d/%d/%d", len(result.CurrentBindings), len(result.IndependentArtifacts), len(result.Evidence))
	}
	if result.Evidence[0].Source != "operator-verified-local-receipt" || !strings.Contains(result.Evidence[0].URI, "sha256=") {
		t.Fatalf("evidence is not materialized and hash-bound: %#v", result.Evidence[0])
	}
	if after := gitTest(t, f.input.ProjectRoot, "rev-parse", "HEAD"); after != before {
		t.Fatalf("verification changed project HEAD: %s -> %s", before, after)
	}
}

func TestVerifyCampaignReceiptBundleRejectsUnattestedOrConnectedScope(t *testing.T) {
	t.Run("operator attestation required", func(t *testing.T) {
		f := newReceiptFixture(t)
		f.input.OperatorAttestedReview = false
		if _, err := VerifyCampaignReceiptBundle(context.Background(), f.input); err == nil || !strings.Contains(err.Error(), "operator must confirm") {
			t.Fatalf("error = %v, want explicit reviewer attestation failure", err)
		}
	})
	t.Run("connected run fails closed", func(t *testing.T) {
		f := newReceiptFixture(t)
		f.manifest.Scope = "CONNECTED_RUN"
		f.manifest.ConnectedRunID = "mjobs-run-1"
		writeReceiptManifest(t, f)
		_, err := VerifyCampaignReceiptBundle(context.Background(), f.input)
		if !errors.Is(err, errConnectedCampaignReceiptAuthorityMissing) {
			t.Fatalf("error = %v, want unavailable connected-run authority", err)
		}
	})
}

func TestVerifyCampaignReceiptBundleRejectsStaleOrMismatchedIdentity(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*receiptFixture)
		want   string
	}{
		{name: "source revision", mutate: func(f *receiptFixture) {
			f.manifest.SourceRevision = strings.Repeat("0", len(f.manifest.SourceRevision))
		}, want: "source revision"},
		{name: "issue run token", mutate: func(f *receiptFixture) { f.manifest.IssueRunToken = "stale-token" }, want: "issue-run token"},
		{name: "reviewer", mutate: func(f *receiptFixture) { f.manifest.ReviewerWorkerID = "worker-implementation" }, want: "assigned reviewer"},
		{name: "binding thread", mutate: func(f *receiptFixture) { f.manifest.Bindings[0].ThreadID = "different-thread" }, want: "persisted issue-run bindings"},
		{name: "binding dispatch", mutate: func(f *receiptFixture) { f.manifest.Bindings[1].DispatchConfirmed = false }, want: "persisted issue-run bindings"},
		{name: "project identity", mutate: func(f *receiptFixture) { f.manifest.ProjectID = "another-project" }, want: "identity"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newReceiptFixture(t)
			tt.mutate(f)
			writeReceiptManifest(t, f)
			_, err := VerifyCampaignReceiptBundle(context.Background(), f.input)
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tt.want)) {
				t.Fatalf("error = %v, want substring %q", err, tt.want)
			}
		})
	}
}

func TestVerifyCampaignReceiptBundleRejectsMissingOrChangedArtifacts(t *testing.T) {
	t.Run("changed step bytes", func(t *testing.T) {
		f := newReceiptFixture(t)
		if err := os.WriteFile(filepath.Join(f.bundle, filepath.FromSlash(f.manifest.Steps[0].Path)), []byte("tampered"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyCampaignReceiptBundle(context.Background(), f.input); err == nil || !strings.Contains(err.Error(), "SHA-256") {
			t.Fatalf("error = %v, want digest mismatch", err)
		}
	})
	t.Run("missing reviewer artifact", func(t *testing.T) {
		f := newReceiptFixture(t)
		path := filepath.Join(sessionartifacts.Dir(f.dataDir, domain.SessionID("session-review")), "review.md")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyCampaignReceiptBundle(context.Background(), f.input); err == nil || !strings.Contains(err.Error(), "reviewer AO artifact") {
			t.Fatalf("error = %v, want missing reviewer AO artifact", err)
		}
	})
	t.Run("unsafe traversal", func(t *testing.T) {
		f := newReceiptFixture(t)
		f.manifest.Steps[0].Path = "../escape.txt"
		writeReceiptManifest(t, f)
		if _, err := VerifyCampaignReceiptBundle(context.Background(), f.input); err == nil || !strings.Contains(err.Error(), "relative path") {
			t.Fatalf("error = %v, want unsafe path rejection", err)
		}
	})
}

func TestVerifyCampaignReceiptBundleRequiresCleanSourceAndEvidenceContainment(t *testing.T) {
	t.Run("tracked source changes", func(t *testing.T) {
		f := newReceiptFixture(t)
		if err := os.WriteFile(filepath.Join(f.input.ProjectRoot, "source.txt"), []byte("changed"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyCampaignReceiptBundle(context.Background(), f.input); err == nil || !strings.Contains(err.Error(), "tracked source changes") {
			t.Fatalf("error = %v, want dirty-source rejection", err)
		}
	})
	t.Run("selected folder outside evidence root", func(t *testing.T) {
		f := newReceiptFixture(t)
		outside := t.TempDir()
		f.input.SelectedBundleDir = outside
		if _, err := VerifyCampaignReceiptBundle(context.Background(), f.input); err == nil || !strings.Contains(err.Error(), "child of the project evidence root") {
			t.Fatalf("error = %v, want containment rejection", err)
		}
	})
}

func TestVerifyCampaignReceiptBundleRejectsSymlinkedArtifact(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks may require elevated Windows privileges")
	}
	f := newReceiptFixture(t)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(f.bundle, "artifacts", "linked.txt")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	f.manifest.Steps[0].Path = "artifacts/linked.txt"
	f.manifest.Steps[0].SHA256 = digest([]byte("outside"))
	writeReceiptManifest(t, f)
	if _, err := VerifyCampaignReceiptBundle(context.Background(), f.input); err == nil || !strings.Contains(err.Error(), "symlinks") {
		t.Fatalf("error = %v, want symlink rejection", err)
	}
}

func newReceiptFixture(t *testing.T) *receiptFixture {
	t.Helper()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	mustMkdir(t, project)
	gitTest(t, project, "init", "-b", "main")
	gitTest(t, project, "config", "user.name", "Receipt Test")
	gitTest(t, project, "config", "user.email", "receipt-test@example.invalid")
	if err := os.WriteFile(filepath.Join(project, "source.txt"), []byte("clean source"), 0600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, project, "add", "source.txt")
	gitTest(t, project, "commit", "-m", "source")
	head := gitTest(t, project, "rev-parse", "HEAD")

	evidenceRoot := filepath.Join(project, ".ao", "evidence", "campaign")
	bundle := filepath.Join(evidenceRoot, "issue-1-run-1")
	mustMkdir(t, filepath.Join(bundle, "artifacts"))
	dataDir := filepath.Join(root, "ao-data")
	reviewerRoot := sessionartifacts.Dir(dataDir, domain.SessionID("session-review"))
	mustMkdir(t, reviewerRoot)
	reviewContent := []byte("Independent reviewer inspected the local implementation artifacts and recorded scoped findings.")
	if err := os.WriteFile(filepath.Join(reviewerRoot, "review.md"), reviewContent, 0600); err != nil {
		t.Fatal(err)
	}
	steps := []campaignReceiptStep{
		{StepNumber: 1, Source: "local-test-run", Summary: "unit behavior recorded", Path: "artifacts/step-1.txt", SHA256: digest([]byte("step one"))},
		{StepNumber: 2, Source: "local-review", Summary: "review artifact recorded", Path: "artifacts/step-2.txt", SHA256: digest([]byte("step two"))},
	}
	for index, step := range steps {
		content := []byte("step one")
		if index == 1 {
			content = []byte("step two")
		}
		if err := os.WriteFile(filepath.Join(bundle, filepath.FromSlash(step.Path)), content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	bindings := []campaign.Binding{
		{ProjectID: "project-1", CampaignID: "campaign-1", WorkerID: "worker-scope", Role: "scope", SessionID: "session-scope", ThreadID: "thread-scope", IssueID: "issue-1", DispatchToken: "dispatch-scope", DispatchConfirmed: true},
		{ProjectID: "project-1", CampaignID: "campaign-1", WorkerID: "worker-implementation", Role: "implementation", SessionID: "session-implementation", ThreadID: "thread-implementation", IssueID: "issue-1", DispatchToken: "dispatch-implementation", DispatchConfirmed: true},
		{ProjectID: "project-1", CampaignID: "campaign-1", WorkerID: "worker-test", Role: "test", SessionID: "session-test", ThreadID: "thread-test", IssueID: "issue-1", DispatchToken: "dispatch-test", DispatchConfirmed: true},
		{ProjectID: "project-1", CampaignID: "campaign-1", WorkerID: "worker-review", Role: "review", SessionID: "session-review", ThreadID: "thread-review", IssueID: "issue-1", DispatchToken: "dispatch-review", DispatchConfirmed: true},
	}
	manifest := campaignReceiptManifest{
		SchemaVersion:     campaignReceiptVersion,
		Scope:             "LOCAL_ISSUE",
		ProjectID:         "project-1",
		CampaignID:        "campaign-1",
		IssueID:           "issue-1",
		IssueRunToken:     "run-token-1",
		SourceRevision:    head,
		ReviewerWorkerID:  "worker-review",
		Bindings:          bindings,
		ReviewerArtifacts: []campaignReceiptFile{{Path: "review.md", SHA256: digest(reviewContent)}},
		Steps:             steps,
	}
	f := &receiptFixture{
		bundle:   bundle,
		dataDir:  dataDir,
		manifest: manifest,
		input: CampaignReceiptVerifyInput{
			DataDir:                dataDir,
			ProjectRoot:            project,
			EvidenceRoot:           evidenceRoot,
			SelectedBundleDir:      bundle,
			ProjectID:              "project-1",
			CampaignID:             "campaign-1",
			Issue:                  campaign.Issue{ID: "issue-1", RunToken: "run-token-1", Steps: []int{1, 2}, RunBindings: append([]campaign.Binding(nil), bindings...)},
			OperatorAttestedReview: true,
		},
	}
	writeReceiptManifest(t, f)
	return f
}

func TestConnectedAuthorityOutputRequiresAllSixtyExactSteps(t *testing.T) {
	steps := make([]int, 60)
	for i := range steps {
		steps[i] = i + 1
	}
	ledger := digest([]byte("fixture ledger"))
	report := digest([]byte("fixture report"))
	output := map[string]any{"source_revision": "source", "connected_run_id": "run", "ledger_sha256": ledger, "journey_report_sha256": report, "verified_steps": steps}
	encode := func() []byte {
		body, err := json.Marshal(output)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	if got, err := validateConnectedAuthorityOutput(encode(), ledger, "source", "run"); err != nil || got != report {
		t.Fatalf("verified proof returned %q: %v", got, err)
	}
	if _, err := validateConnectedAuthorityOutput(encode(), ledger, "source", "other"); err == nil {
		t.Fatal("authority output from a different run passed")
	}
	steps[59] = 59
	if _, err := validateConnectedAuthorityOutput(encode(), ledger, "source", "run"); err == nil {
		t.Fatal("authority output with a duplicate step passed")
	}
}

func writeReceiptManifest(t *testing.T, f *receiptFixture) {
	t.Helper()
	b, err := json.Marshal(f.manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.bundle, campaignReceiptManifestName), b, 0600); err != nil {
		t.Fatal(err)
	}
}

func digest(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func mustMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
}

func gitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestVerifyCampaignReceiptBundleRejectsJourneyIssueLocalScope(t *testing.T) {
	f := newReceiptFixture(t)
	f.input.Issue.JourneyAcceptanceIssue = true
	if _, err := VerifyCampaignReceiptBundle(context.Background(), f.input); err == nil || !strings.Contains(err.Error(), "requires a connected-run receipt") {
		t.Fatalf("error = %v, want connected-run-only journey issue rejection", err)
	}
}
