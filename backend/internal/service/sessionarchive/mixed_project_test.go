package sessionarchive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	sqlitestore "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

func addMixedForeignFixture(t *testing.T, f guardFixture) (domain.SessionID, ExcludedSession) {
	t.Helper()
	ctx := context.Background()
	s, err := sqlite.Open(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.UpsertProject(ctx, domain.ProjectRecord{ID: "foreign", Path: filepath.Join(filepath.Dir(f.dir), "foreign-project"), RegisteredAt: f.now}); err != nil {
		t.Fatal(err)
	}
	x, err := s.CreateSession(ctx, domain.SessionRecord{ProjectID: "foreign", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, Activity: domain.Activity{State: domain.ActivityExited, LastActivityAt: f.now}, CreatedAt: f.now, UpdatedAt: f.now, Metadata: domain.SessionMetadata{AgentSessionID: "foreign-native", RuntimeLaunchID: "foreign-launch"}})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := s.MaintenanceSnapshot(ctx, x.ID)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := sqlitestore.MaintenanceDigest(snap)
	if err != nil {
		t.Fatal(err)
	}
	return x.ID, ExcludedSession{ID: x.ID, ProjectID: "foreign", SnapshotSHA256: digest}
}

func TestMaintenanceMixedProjectArchiveAndRollback(t *testing.T) {
	f := newGuardFixture(t)
	id, excluded := addMixedForeignFixture(t, f)
	ctx := context.Background()
	openFixture := func(r Request) (*Guard, error) {
		return open(ctx, r, f.journal, r.SchemaSHA256, func(context.Context, Quiescence) ([]ProcessIdentity, error) { return nil, nil }, func() time.Time { return f.now })
	}
	if g, err := openFixture(f.request); err == nil {
		g.Release()
		t.Fatal("unclassified foreign session admitted")
	}
	wrong := f.request
	wrong.ExcludedSessions = []ExcludedSession{{ID: f.session, ProjectID: "foreign", SnapshotSHA256: strings.Repeat("b", 64)}}
	if g, err := openFixture(wrong); err == nil {
		g.Release()
		t.Fatal("target session was admitted as excluded")
	}
	wrong.ExcludedSessions = []ExcludedSession{{ID: id, ProjectID: "foreign", SnapshotSHA256: strings.Repeat("b", 64)}}
	if g, err := openFixture(wrong); err == nil {
		g.Release()
		t.Fatal("wrong foreign hash admitted")
	}
	f.request.ExcludedSessions = []ExcludedSession{excluded}
	g := f.open(t)
	if _, err := g.Plan(ctx, []domain.SessionID{id}); err == nil {
		t.Fatal("foreign session selected")
	}
	if _, err := g.PlanDuplicate(ctx, EvidenceFile{}); err == nil {
		t.Fatal("primary duplicate admitted in mixed store")
	}
	plan, err := g.Plan(ctx, []domain.SessionID{f.session})
	if err != nil {
		t.Fatal(err)
	}
	first, err := g.Apply(ctx, plan.ID, f.session, "mixed-test")
	if err != nil || first.Phase != "APPLIED" {
		t.Fatal("target archive", err)
	}
	if _, err = g.Verify(ctx, "mixed-test"); err != nil {
		t.Fatal(err)
	}
	if _, err = g.Rollback(ctx, "mixed-test"); err != nil {
		t.Fatal(err)
	}
	after, err := g.db.MaintenanceSnapshot(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	h, err := sqlitestore.MaintenanceDigest(after)
	if err != nil || h != excluded.SnapshotSHA256 {
		t.Fatal("foreign snapshot changed")
	}
	// Any new foreign row or change to the reviewed foreign row invalidates
	// future writes; it is not silently refreshed or accepted.
	mutateGuardFixture(t, f, "UPDATE sessions SET display_name=? WHERE id=?", "unexpected change", id)
	if _, err = g.Plan(ctx, []domain.SessionID{f.session}); err == nil {
		t.Fatal("changed foreign row admitted")
	}
}

func TestMaintenancePrivateCopiedSecondaryMixedProjects(t *testing.T) {
	dir := os.Getenv("AO_MAINTENANCE_SECONDARY_COPY_DIR")
	if dir == "" {
		t.Skip("explicit disposable secondary copy required")
	}
	base := filepath.Dir(dir)
	if !filepath.IsAbs(dir) || filepath.Base(dir) != "data" || !strings.HasPrefix(filepath.Base(base), "ao-maintenance-secondary-v7-") {
		t.Fatal("copy-only directory gate")
	}
	var marker struct {
		Mode             string `json:"mode"`
		DatabaseIdentity string `json:"databaseIdentity"`
		PristineSHA256   string `json:"pristineSha256"`
		LiveSource       bool   `json:"liveSource"`
		CopyOnly         bool   `json:"copyOnly"`
	}
	if err := decodeFile(filepath.Join(base, "qualification-copy.json"), &marker); err != nil {
		t.Fatal(err)
	}
	if marker.Mode != "preserved-secondary-private-copy-v7" || marker.LiveSource || !marker.CopyOnly || !sha256Pattern.MatchString(marker.PristineSHA256) {
		t.Fatal("unreviewed copy marker")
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
		t.Fatal("pristine copy hash mismatch", err)
	}
	ctx := context.Background()
	_, schema, err := sqlite.MaintenanceSchema(ctx, dir)
	if err != nil || schema != "acf9a58d317776d39c328c16a04567f5644ef79b64c260f7765647b00a9f7297" || QualifiedSchema != "" {
		t.Fatal("copy schema or live-write disable gate", err)
	}
	reader, err := sqlite.OpenReadOnly(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := reader.MaintenanceSessionIDs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var snapshots []sqlitestore.MaintenanceSnapshot
	for _, id := range ids {
		s, e := reader.MaintenanceSnapshot(ctx, id)
		if e != nil {
			t.Fatal(e)
		}
		snapshots = append(snapshots, s)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	evidence, journal := filepath.Join(base, "copy-only-evidence"), filepath.Join(base, "copy-only-journal")
	for _, p := range []string{evidence, journal} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	proof := map[string]any{"privateCopyOnly": true, "syntheticEligibility": true, "liveGoalRepresentationClaim": false, "nativeProcessesTouched": false}
	r := Request{Format: Format, SourceCommit: SourceCommit, SchemaSHA256: schema, DataDir: dir, DatabaseIdentity: identity, ProjectID: "mjobs", Preservation: []EvidenceFile{testEvidence(t, evidence, "source-preservation", proof), testEvidence(t, evidence, "native-preservation", proof)}}
	representation := testEvidence(t, evidence, "accepted-main-representation", proof)
	holds := map[string]int{}
	var eligible []domain.SessionID
	for _, s := range snapshots {
		if s.ProjectID == "mjobs" {
			r.Scope = append(r.Scope, SessionScope{ID: s.ID, NativeID: s.NativeID, NativeIdentityAbsent: s.NativeID == "", RuntimeLaunchID: s.RuntimeLaunchID, WorkspacePath: s.WorkspacePath, AcceptedMain: strings.Repeat("a", 40), Disposition: "accepted-main", Representation: representation})
			if len(s.Holds) == 0 && len(s.PendingTurns) == 0 {
				eligible = append(eligible, s.ID)
			} else {
				for _, v := range s.Holds {
					holds[v]++
				}
				if len(s.PendingTurns) > 0 {
					holds["pending turns"]++
				}
			}
		} else {
			d, e := sqlitestore.MaintenanceDigest(s)
			if e != nil {
				t.Fatal(e)
			}
			r.ExcludedSessions = append(r.ExcludedSessions, ExcludedSession{ID: s.ID, ProjectID: s.ProjectID, SnapshotSHA256: d})
		}
	}
	if len(r.Scope) != 19 || len(r.ExcludedSessions) != 2 {
		t.Fatalf("unexpected copied scope: target=%d foreign=%d", len(r.Scope), len(r.ExcludedSessions))
	}
	r.Quiescence = Quiescence{ObservedAt: now, NoUnknownOwners: true, LaunchersFenced: true, Inventory: testEvidence(t, evidence, "native-owner-inventory", proof), LauncherFence: testEvidence(t, evidence, "launcher-fence", proof), OwnedProcesses: []ProcessIdentity{{PID: 4200000000, Executable: filepath.Join(base, "synthetic-dead-copy-owner.exe"), CreatedAt: now.Add(-time.Hour)}}}
	g, err := open(ctx, r, journal, schema, func(context.Context, Quiescence) ([]ProcessIdentity, error) { return nil, nil }, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if !g.closed {
			if e := g.Release(); e != nil {
				t.Error(e)
			}
		}
	}()
	for _, excluded := range r.ExcludedSessions {
		if _, e := g.Plan(ctx, []domain.SessionID{excluded.ID}); e == nil {
			t.Fatal("foreign target admitted")
		}
	}
	if len(eligible) == 0 {
		t.Fatal("no target session passed copied native holds")
	}
	plan, err := g.Plan(ctx, eligible)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range eligible {
		a, e := g.Apply(ctx, plan.ID, id, "copy-only-"+string(id))
		if e != nil || a.Phase != "APPLIED" {
			t.Fatalf("copy-only target archive %s: %v", id, e)
		}
		if _, e = g.Verify(ctx, "copy-only-"+string(id)); e != nil {
			t.Fatal(e)
		}
	}
	for _, id := range eligible {
		a, e := g.Rollback(ctx, "copy-only-"+string(id))
		if e != nil || a.Phase != "ROLLED_BACK" {
			t.Fatalf("copy-only target rollback %s: %v", id, e)
		}
	}
	for _, excluded := range r.ExcludedSessions {
		s, e := g.db.MaintenanceSnapshot(ctx, excluded.ID)
		if e != nil {
			t.Fatal(e)
		}
		d, e := sqlitestore.MaintenanceDigest(s)
		if e != nil || d != excluded.SnapshotSHA256 {
			t.Fatal("foreign snapshot changed")
		}
	}
	if err = g.Release(); err != nil {
		t.Fatal(err)
	}
	result := map[string]any{"privateCopyOnly": true, "schemaSha256": schema, "targetScope": len(r.Scope), "foreignScope": len(r.ExcludedSessions), "archives": len(eligible), "rollbacks": len(eligible), "heldTargetCount": len(r.Scope) - len(eligible), "holdCategories": holds, "foreignSnapshotsUnchanged": true, "liveSourceTouched": false, "liveApplyQualified": false, "syntheticEligibilityOnly": true, "writePinEmpty": QualifiedSchema == ""}
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(base, "mixed-copy-qualification-result.json"), append(data, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	t.Logf("private secondary copy archives=%d rollbacks=%d foreign unchanged=%d held=%d", len(eligible), len(eligible), len(r.ExcludedSessions), len(r.Scope)-len(eligible))
}
