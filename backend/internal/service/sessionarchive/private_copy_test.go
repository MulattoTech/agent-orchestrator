package sessionarchive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	sqlitestore "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

// This opt-in qualification uses an independently copied private DB. It has no
// default host path and never discovers/opens a live AO data directory. The
// marker binds a pristine SHA and filesystem identity before any write.
func TestMaintenancePrivateCopiedPrimaryDatabase(t *testing.T) {
	dir := os.Getenv("AO_MAINTENANCE_COPY_DIR")
	if dir == "" {
		t.Skip("private copied-primary qualification is explicitly opt-in; no live fixture in source")
	}
	if filepath.Base(dir) != "data" || !strings.HasPrefix(filepath.Base(filepath.Dir(dir)), "ao-maintenance-primary") || !filepath.IsAbs(dir) {
		t.Fatal("copy-only qualification directory naming/absolute-path gate failed")
	}
	base := filepath.Dir(dir)
	var marker struct {
		Mode             string `json:"mode"`
		DatabaseIdentity string `json:"databaseIdentity"`
		PristineSHA256   string `json:"pristineSha256"`
		LiveSource       bool   `json:"liveSource"`
	}
	if err := decodeFile(filepath.Join(base, "qualification-copy.json"), &marker); err != nil {
		t.Fatal(err)
	}
	if marker.Mode != "preserved-primary-private-copy" || marker.LiveSource || !sha256Pattern.MatchString(marker.PristineSHA256) {
		t.Fatal("not a declared pristine private copy")
	}
	identity, err := DatabaseIdentity(dir)
	if err != nil || identity != marker.DatabaseIdentity {
		t.Fatal("copy identity changed", err)
	}
	file, err := os.Open(filepath.Join(dir, "ao.db"))
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	_, err = io.Copy(h, file)
	file.Close()
	if err != nil || hex.EncodeToString(h.Sum(nil)) != marker.PristineSHA256 {
		t.Fatal("copy is not pristine; preserve this run and qualify a new copy", err)
	}
	ctx := context.Background()
	_, schema, err := sqlite.MaintenanceSchema(ctx, dir)
	if err != nil || schema != QualifiedSchema {
		t.Fatal("private copy differs from compiled primary schema", err)
	}
	u := url.URL{Path: filepath.Join(dir, "ao.db")}
	reader, err := sql.Open("ao-sqlite", "file:"+u.EscapedPath()+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	reader.SetMaxOpenConns(1)
	readStore := sqlitestore.NewStore(reader, reader)
	ids, err := readStore.MaintenanceSessionIDs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 106 {
		t.Fatalf("preserved primary current scope=%d, want106", len(ids))
	}
	var snapshots []sqlitestore.MaintenanceSnapshot
	for _, id := range ids {
		snapshot, err := readStore.MaintenanceSnapshot(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		snapshots = append(snapshots, snapshot)
	}
	if err := readStore.Close(); err != nil {
		t.Fatal(err)
	}
	evidence := filepath.Join(base, "copy-only-evidence")
	journal := filepath.Join(base, "copy-only-journal")
	for _, path := range []string{evidence, journal} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	proof := map[string]any{"privateCopyOnly": true, "syntheticEligibility": true, "liveGoalRepresentationClaim": false, "nativeProcessesTouched": false}
	r := Request{Format: Format, SourceCommit: SourceCommit, SchemaSHA256: schema, DataDir: dir, DatabaseIdentity: identity, ProjectID: "mjobs", Preservation: []EvidenceFile{testEvidence(t, evidence, "source-preservation", proof), testEvidence(t, evidence, "native-preservation", proof)}}
	representation := testEvidence(t, evidence, "accepted-main-representation", proof)
	for _, snapshot := range snapshots {
		r.Scope = append(r.Scope, SessionScope{ID: snapshot.ID, NativeID: snapshot.NativeID, NativeIdentityAbsent: snapshot.NativeID == "", RuntimeLaunchID: snapshot.RuntimeLaunchID, WorkspacePath: snapshot.WorkspacePath, AcceptedMain: strings.Repeat("a", 40), Disposition: "accepted-main", Representation: representation})
	}
	r.Quiescence = Quiescence{ObservedAt: now, NoUnknownOwners: true, LaunchersFenced: true, Inventory: testEvidence(t, evidence, "native-owner-inventory", proof), LauncherFence: testEvidence(t, evidence, "launcher-fence", proof), OwnedProcesses: []ProcessIdentity{{PID: 4200000000, Executable: filepath.Join(base, "synthetic-dead-copy-owner.exe"), CreatedAt: now.Add(-time.Hour)}}}
	// Only the process census is substituted for this private-copy test. The
	// actual data-dir OS lock, schema/file gates, store, journal and ACLs are real.
	g, err := open(ctx, r, journal, QualifiedSchema, func(context.Context, Quiescence) ([]ProcessIdentity, error) { return nil, nil }, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := g.Release(); err != nil {
			t.Errorf("release copied-db guard: %v", err)
		}
	}()
	if _, err := g.Plan(ctx, []domain.SessionID{duplicateSession}); err == nil {
		t.Fatal("unstarted native queue did not hold archive")
	}
	externalFile := os.Getenv("AO_MAINTENANCE_REVIEW_EVIDENCE")
	if externalFile == "" {
		t.Fatal("exact external review receipt is required for private duplicate qualification")
	}
	externalData, err := os.ReadFile(externalFile)
	if err != nil {
		t.Fatal(err)
	}
	external := EvidenceFile{Path: externalFile, SHA256: hashBytes(externalData), Kind: "external-reviews"}
	duplicate := DuplicateProof{Format: Format, SessionID: duplicateSession, TurnID: duplicateTurn, RequestSHA256: duplicateRequestHash, Disposition: "cancel-unstarted-duplicate", AgentTurnCompleted: false, ReviewCommit: externalReviewCommit, ReviewIDs: []int64{6213227211, 6213230451}, AcceptedMain: strings.Repeat("a", 40), ExternalReviews: external}
	duplicateRef := testEvidence(t, evidence, "external-review-duplicate", duplicate)
	queuePlan, err := g.PlanDuplicate(ctx, duplicateRef)
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := g.CancelDuplicate(ctx, queuePlan.ID, "copy-only-duplicate")
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.Phase != "DUPLICATE_CANCELLED_NOT_COMPLETED" || cancelled.Queue.RequestHash != duplicateRequestHash || cancelled.Queue.MessageHash != queuePlan.Expected.MessageHash {
		t.Fatal("duplicate cancellation did not preserve original request")
	}
	if _, err := g.CancelDuplicate(ctx, queuePlan.ID, "copy-only-duplicate"); err != nil {
		t.Fatal(err)
	}
	plan, err := g.Plan(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		result, err := g.Apply(ctx, plan.ID, id, "copy-only-"+string(id))
		if err != nil || result.Phase != "APPLIED" {
			t.Fatalf("copy archive %s: %v", id, err)
		}
	}
	remaining, err := g.db.MaintenanceSessionIDs(ctx)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("private copied board did not empty: remaining=%d err=%v", len(remaining), err)
	}
	for _, id := range ids {
		result, err := g.Rollback(ctx, "copy-only-"+string(id))
		if err != nil || result.Phase != "ROLLED_BACK" {
			t.Fatalf("copy rollback %s: %v", id, err)
		}
	}
	restored, err := g.db.MaintenanceSessionIDs(ctx)
	if err != nil || len(restored) != len(ids) {
		t.Fatal("copied board count not restored", err)
	}
	for _, before := range plan.Sessions {
		after, err := g.db.MaintenanceSnapshot(ctx, before.ID)
		if err != nil || after.PreservedHash != before.PreservedHash || !sameState(after.State, before.State) || after.Revision != before.Revision+2*sqlitestore.MaintenanceRevisionDelta {
			t.Fatalf("copy rollback preservation failed for %s: %v", before.ID, err)
		}
	}
	lastQueue, err := g.db.MaintenanceQueuedTurn(ctx, duplicateTurn)
	if err != nil || lastQueue.State != "cancelled" || lastQueue.MessageHash != queuePlan.Expected.MessageHash {
		t.Fatal("archive rollback requeued or changed the original request", err)
	}
	receipt := map[string]any{"privateCopyOnly": true, "liveApplyQualified": false, "schemaSha256": schema, "databaseIdentity": identity, "archives": len(ids), "rollbacks": len(ids), "exactDuplicateCancelled": true, "originalRequestSHA256": lastQueue.RequestHash, "originalMessagePreserved": true, "nativeProcessCensusSubstitutedOnlyForPrivateCopy": true, "liveSourceTouched": false, "sourcePathsWalked": false, "updatedAt": time.Now().UTC()}
	data, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "copy-qualification-result.json"), append(data, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	t.Logf("private copy qualified: %d exact archives, %d exact terminal-facts rollbacks; original queued request retained and cancelled, never completed", len(ids), len(ids))
}
