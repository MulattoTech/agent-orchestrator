package sessionarchive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/datadirlock"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
	sqlitestore "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

type guardFixture struct {
	request Request
	journal string
	session domain.SessionID
	now     time.Time
	dir     string
}

func testEvidence(t *testing.T, dir, kind string, value any) EvidenceFile {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, kind+".json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return EvidenceFile{Path: path, SHA256: hashBytes(data), Kind: kind}
}

func newGuardFixture(t *testing.T) guardFixture {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "data")
	journal := filepath.Join(root, "journal")
	evidence := filepath.Join(root, "evidence")
	for _, path := range []string{dir, journal, evidence} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	s, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 16, 0, 0, 123000, time.UTC)
	if err := s.UpsertProject(ctx, domain.ProjectRecord{ID: "maint", Path: filepath.Join(root, "project"), RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	record := domain.SessionRecord{ProjectID: "maint", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, Activity: domain.Activity{State: domain.ActivityActive, LastActivityAt: now}, CreatedAt: now, UpdatedAt: now, Metadata: domain.SessionMetadata{AgentSessionID: "native-thread", RuntimeLaunchID: "native-launch", WorkspacePath: filepath.Join(root, "workspace")}}
	created, err := s.CreateSession(ctx, record)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.MaintenanceSnapshot(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	_, schema, err := sqlite.MaintenanceSchema(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	fileID, err := DatabaseIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	proof := map[string]any{"syntheticFixture": true, "actualSourceClaim": false}
	r := Request{Format: Format, SourceCommit: SourceCommit, SchemaSHA256: schema, DataDir: dir, DatabaseIdentity: fileID, ProjectID: "maint", Preservation: []EvidenceFile{testEvidence(t, evidence, "source-preservation", proof), testEvidence(t, evidence, "native-preservation", proof)}}
	r.Scope = []SessionScope{{ID: created.ID, NativeID: snapshot.NativeID, RuntimeLaunchID: snapshot.RuntimeLaunchID, WorkspacePath: snapshot.WorkspacePath, AcceptedMain: strings.Repeat("a", 40), Disposition: "accepted-main", Representation: testEvidence(t, evidence, "accepted-main-representation", proof)}}
	r.Quiescence = Quiescence{ObservedAt: now, NoUnknownOwners: true, LaunchersFenced: true, Inventory: testEvidence(t, evidence, "native-owner-inventory", proof), LauncherFence: testEvidence(t, evidence, "launcher-fence", proof), OwnedProcesses: []ProcessIdentity{{PID: 4200000000, Executable: filepath.Join(root, "synthetic-ao.exe"), CreatedAt: now.Add(-time.Hour)}}}
	return guardFixture{request: r, journal: journal, session: created.ID, now: now, dir: dir}
}

func (f guardFixture) open(t *testing.T) *Guard {
	t.Helper()
	g, err := open(context.Background(), f.request, f.journal, f.request.SchemaSHA256, func(context.Context, Quiescence) ([]ProcessIdentity, error) { return nil, nil }, func() time.Time { return f.now })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !g.closed {
			if err := g.Release(); err != nil {
				_ = g.db.Close()
				_ = g.lock.Release()
				t.Errorf("release fixture guard: %v", err)
			}
		}
	})
	return g
}

func mutateGuardFixture(t *testing.T, f guardFixture, query string, args ...any) {
	t.Helper()
	u := url.URL{Path: filepath.Join(f.dir, "ao.db")}
	db, err := sql.Open("sqlite", "file:"+u.EscapedPath()+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceGuardArchiveReplayVerifyRollback(t *testing.T) {
	f := newGuardFixture(t)
	g := f.open(t)
	ctx := context.Background()
	plan, err := g.Plan(ctx, []domain.SessionID{f.session})
	if err != nil {
		t.Fatal(err)
	}
	first, err := g.Apply(ctx, plan.ID, f.session, "archive-1")
	if err != nil {
		t.Fatal(err)
	}
	if first.Phase != "APPLIED" || first.Session == nil || !first.Session.State.Terminated {
		t.Fatalf("bad result %+v", first)
	}
	replay, err := g.Apply(ctx, plan.ID, f.session, "archive-1")
	if err != nil || !reflect.DeepEqual(first, replay) {
		t.Fatalf("non-idempotent replay %+v %v", replay, err)
	}
	verified, err := g.Verify(ctx, "archive-1")
	if err != nil || verified.Phase != "APPLIED" {
		t.Fatal(verified, err)
	}
	restored, err := g.Rollback(ctx, "archive-1")
	if err != nil {
		t.Fatal(err)
	}
	if restored.Phase != "ROLLED_BACK" || restored.Session.State.Terminated || restored.Session.Revision != plan.Sessions[0].Revision+2*sqlitestore.MaintenanceRevisionDelta || restored.Session.PreservedHash != plan.Sessions[0].PreservedHash {
		t.Fatalf("bad rollback %+v", restored)
	}
	if _, err := g.Rollback(ctx, "archive-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Apply(ctx, plan.ID, f.session, "archive-1"); !errors.Is(err, sqlitestore.ErrMaintenanceConflict) {
		t.Fatalf("rolled-back operation silently reapplied: %v", err)
	}
	if _, err := g.Verify(ctx, "archive-1"); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceGuardConcurrentReplayWritesOnce(t *testing.T) {
	f := newGuardFixture(t)
	g := f.open(t)
	ctx := context.Background()
	plan, err := g.Plan(ctx, []domain.SessionID{f.session})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := g.Apply(ctx, plan.ID, f.session, "one-operation"); errs <- err }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	current, err := g.db.MaintenanceSnapshot(ctx, f.session)
	if err != nil || current.Revision != plan.Sessions[0].Revision+sqlitestore.MaintenanceRevisionDelta {
		t.Fatal("concurrent replay wrote more than once", err)
	}
}

func TestMaintenanceGuardRejectsStalePlanAndOperationCollision(t *testing.T) {
	f := newGuardFixture(t)
	g := f.open(t)
	ctx := context.Background()
	plan, err := g.Plan(ctx, []domain.SessionID{f.session})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Apply(ctx, plan.ID, f.session, "collision"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Rollback(ctx, "collision"); err != nil {
		t.Fatal(err)
	}
	newPlan, err := g.Plan(ctx, []domain.SessionID{f.session})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Apply(ctx, newPlan.ID, f.session, "collision"); err == nil {
		t.Fatal("same operation ID rebound to new plan")
	}
	mutateGuardFixture(t, f, `UPDATE sessions SET latest_user_prompt='new goal' WHERE id=?`, f.session)
	if _, err := g.Apply(ctx, newPlan.ID, f.session, "stale"); !errors.Is(err, sqlitestore.ErrMaintenanceConflict) {
		t.Fatalf("stale plan accepted: %v", err)
	}
	current, err := g.db.MaintenanceSnapshot(ctx, f.session)
	if err != nil || current.State.Terminated {
		t.Fatal("stale plan changed terminal state", err)
	}
}

func TestMaintenanceGuardRefusesLiveUnknownOrChangedProcess(t *testing.T) {
	for _, kind := range []string{"owned", "unknown", "pid-reused", "inaccessible"} {
		t.Run(kind, func(t *testing.T) {
			f := newGuardFixture(t)
			g := f.open(t)
			ctx := context.Background()
			plan, err := g.Plan(ctx, []domain.SessionID{f.session})
			if err != nil {
				t.Fatal(err)
			}
			p := f.request.Quiescence.OwnedProcesses[0]
			if kind == "unknown" {
				p.PID--
			}
			if kind == "pid-reused" {
				p.CreatedAt = p.CreatedAt.Add(time.Second)
			}
			g.processes = func(context.Context, Quiescence) ([]ProcessIdentity, error) {
				if kind == "inaccessible" {
					return nil, fmt.Errorf("identity unavailable")
				}
				return []ProcessIdentity{p}, nil
			}
			if _, err := g.Apply(ctx, plan.ID, f.session, "blocked"); err == nil {
				t.Fatal("unproved native quiescence admitted")
			}
			if _, err := os.Stat(g.journal.path("operation-blocked.intent")); !os.IsNotExist(err) {
				t.Fatal("intent written before ownership proof")
			}
			current, err := g.db.MaintenanceSnapshot(ctx, f.session)
			if err != nil || current.State.Terminated {
				t.Fatal("blocked operation mutated source", err)
			}
		})
	}
}

func TestMaintenanceGuardRejectsIncompleteEvidenceAndCandidateWork(t *testing.T) {
	for _, kind := range []string{"stale-census", "missing-native-backup", "changed-evidence", "wrong-file", "unknown-scope", "candidate"} {
		t.Run(kind, func(t *testing.T) {
			f := newGuardFixture(t)
			switch kind {
			case "stale-census":
				f.request.Quiescence.ObservedAt = f.now.Add(-6 * time.Minute)
			case "missing-native-backup":
				f.request.Preservation = f.request.Preservation[:1]
			case "changed-evidence":
				os.WriteFile(f.request.Quiescence.Inventory.Path, []byte("changed"), 0600)
			case "wrong-file":
				f.request.DatabaseIdentity = "other"
			case "unknown-scope":
				f.request.Scope[0].ID = "other-1"
			case "candidate":
				f.request.Scope[0].Disposition = "pending-main"
			}
			g, err := open(context.Background(), f.request, f.journal, f.request.SchemaSHA256, func(context.Context, Quiescence) ([]ProcessIdentity, error) { return nil, nil }, func() time.Time { return f.now })
			if kind == "candidate" {
				if err != nil {
					t.Fatal(err)
				}
				defer g.Release()
				if _, err := g.Plan(context.Background(), []domain.SessionID{f.session}); err == nil {
					t.Fatal("candidate treated as accepted-main")
				}
				return
			}
			if err == nil {
				g.Release()
				t.Fatal("incomplete evidence admitted")
			}
		})
	}
}

func TestMaintenanceGuardReceiptLossRecoveryAndStaleRollback(t *testing.T) {
	f := newGuardFixture(t)
	g := f.open(t)
	ctx := context.Background()
	plan, err := g.Plan(ctx, []domain.SessionID{f.session})
	if err != nil {
		t.Fatal(err)
	}
	before := plan.Sessions[0]
	at := f.now
	target := sqlitestore.MaintenanceState{Terminated: true, Activity: domain.ActivityExited, ActivityAt: at, TerminatedAt: &at, UpdatedAt: at}
	in := intent{Format: Format, OperationID: "crash-window", Kind: "archive", PlanID: plan.ID, RequestHash: g.requestHash, SchemaSHA256: g.request.SchemaSHA256, At: at, Before: &before, Target: &target}
	if _, err := g.journal.write("operation-crash-window.intent", in); err != nil {
		t.Fatal(err)
	}
	if result, err := g.Verify(ctx, "crash-window"); err != nil || result.Phase != "PREPARED_NOT_APPLIED" {
		t.Fatal(result, err)
	}
	if _, err := g.db.CompareAndSwapMaintenanceArchive(ctx, before, target); err != nil {
		t.Fatal(err)
	}
	// Simulate the durable state after the process dies between DB commit and
	// result receipt, then acquire a new guard with a refreshed process census.
	if err := g.Release(); err != nil {
		t.Fatal(err)
	}
	f.request.Quiescence.ObservedAt = f.now.Add(time.Minute)
	f.now = f.now.Add(time.Minute)
	recovered := f.open(t)
	if result, err := recovered.Verify(ctx, "crash-window"); err != nil || result.Phase != "APPLIED" {
		t.Fatal(result, err)
	}
	if _, err := recovered.Apply(ctx, plan.ID, f.session, "crash-window"); err == nil {
		t.Fatal("old guard's plan admitted for a new write")
	}
	mutateGuardFixture(t, f, `UPDATE sessions SET prompt='new preserved work' WHERE id=?`, f.session)
	if _, err := recovered.Rollback(ctx, "crash-window"); !errors.Is(err, sqlitestore.ErrMaintenanceConflict) {
		t.Fatalf("stale rollback overwrote newer work: %v", err)
	}
}

func TestMaintenanceGuardPartialIntentPreventsMutation(t *testing.T) {
	f := newGuardFixture(t)
	g := f.open(t)
	ctx := context.Background()
	plan, err := g.Plan(ctx, []domain.SessionID{f.session})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(g.journal.path("operation-interrupted.intent"), []byte(`{"format":`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Apply(ctx, plan.ID, f.session, "interrupted"); err == nil {
		t.Fatal("partial intent replaced or ignored")
	}
	current, err := g.db.MaintenanceSnapshot(ctx, f.session)
	if err != nil || !sameSnapshot(current, plan.Sessions[0]) {
		t.Fatal("partial receipt failure changed source", err)
	}
}

func TestMaintenanceGuardHeldLockExcludesAnotherOwner(t *testing.T) {
	f := newGuardFixture(t)
	g := f.open(t)
	if lock, err := datadirlock.Acquire(context.Background(), f.dir, 0); err == nil {
		lock.Release()
		t.Fatal("second data-dir owner admitted")
	}
	if err := g.Release(); err != nil {
		t.Fatal(err)
	}
	lock, err := datadirlock.Acquire(context.Background(), f.dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	lock.Release()
}

func TestMaintenanceGuardUnapprovedDuplicateProofNeverCancels(t *testing.T) {
	f := newGuardFixture(t)
	g := f.open(t)
	ref := testEvidence(t, filepath.Dir(f.request.Quiescence.Inventory.Path), "external-review-duplicate", DuplicateProof{Format: Format, SessionID: duplicateSession, TurnID: duplicateTurn, RequestSHA256: duplicateRequestHash, Disposition: "cancel-unstarted-duplicate", AgentTurnCompleted: true})
	if _, err := g.PlanDuplicate(context.Background(), ref); err == nil {
		t.Fatal("unreviewed or fake-completion proof accepted")
	}
}

func TestMaintenanceGuardRejectsIntentStateTampering(t *testing.T) {
	for _, kind := range []string{"original-before", "rollback-target"} {
		t.Run(kind, func(t *testing.T) {
			f := newGuardFixture(t)
			g := f.open(t)
			ctx := context.Background()
			plan, err := g.Plan(ctx, []domain.SessionID{f.session})
			if err != nil {
				t.Fatal(err)
			}
			applied, err := g.Apply(ctx, plan.ID, f.session, "tamper")
			if err != nil {
				t.Fatal(err)
			}
			original, err := g.readIntent("tamper")
			if err != nil {
				t.Fatal(err)
			}
			path := g.journal.path("operation-tamper.intent")
			if kind == "original-before" {
				original.Before.State.Activity = "idle"
				data, _ := json.Marshal(original)
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				target := plan.Sessions[0].State
				target.UpdatedAt = target.UpdatedAt.Add(time.Hour)
				reversal := intent{Format: Format, OperationID: "tamper", Kind: "rollback", PlanID: plan.ID, RequestHash: g.requestHash, SchemaSHA256: g.request.SchemaSHA256, At: f.now, Before: applied.Session, Target: &target}
				if _, err := g.journal.write("operation-tamper.rollback-intent", reversal); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := g.Rollback(ctx, "tamper"); err == nil {
				t.Fatal("tampered intent changed reviewed state")
			}
			current, err := g.db.MaintenanceSnapshot(ctx, f.session)
			if err != nil || !sameSnapshot(current, *applied.Session) {
				t.Fatal("tampered intent wrote source", err)
			}
		})
	}
}

func TestMaintenanceJournalRejectsOversizedRecordPrefix(t *testing.T) {
	f := newGuardFixture(t)
	g := f.open(t)
	path := g.journal.path("oversize")
	if err := os.WriteFile(path, []byte("{}"+strings.Repeat(" ", 8<<20)+`{"hidden":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := g.journal.read("oversize", &value); err == nil {
		t.Fatal("oversized journal prefix accepted")
	}
}
