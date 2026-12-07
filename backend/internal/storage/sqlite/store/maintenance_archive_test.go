package store_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

func maintenanceFixture(t *testing.T) (*sqlite.Store, *sql.DB, string, domain.SessionID) {
	t.Helper()
	dir := t.TempDir()
	s := sqlitetest.MustOpenAt(t, dir)
	seedProject(t, s, "maint")
	record := sampleRecord("maint")
	record.Metadata.AgentSessionID = "native-preserve"
	record.Metadata.RuntimeLaunchID = "launch-preserve"
	record.Metadata.WorkspacePath = filepath.Join(dir, "worktree")
	created, err := s.CreateSession(context.Background(), record)
	if err != nil {
		t.Fatal(err)
	}
	uri := url.URL{Path: filepath.Join(dir, "ao.db")}
	db, err := sql.Open("sqlite", "file:"+uri.EscapedPath()+"?mode=rw&_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	// Deliberately unusual preserved values catch broad UpdateSession/domain
	// normalization. These are synthetic values, not source credentials/prompts.
	_, err = db.Exec(`UPDATE sessions SET prompt=?, latest_user_prompt=?, reviewer_agent_config=?, launch_options=?, native_checkpoint_evidence=?, conversation_checkpoint_native_id=?, model=?, effort=?, terminate_on_pr_merge=1, auto_inject_ci=1, auto_inject_review=1 WHERE id=?`,
		"synthetic goal\nkeep exact bytes", "synthetic request", ` { "legacy" : "keep whitespace" } `, ` {"fast":true} `, `{"native":"evidence"}`, "checkpoint-native", "synthetic-model", "medium", created.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"worktree/AGENTS.md", "worktree/.git/locked", "worktree/.agents/skills/private/SKILL.md", "worktree/staged.txt", "worktree/untracked.txt", "worktree/ignored.cache", "native/auth.json", "native/history.jsonl"} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("synthetic preserved "+name+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return s, db, dir, created.ID
}

func terminalTarget(at time.Time) store.MaintenanceState {
	at = at.UTC()
	return store.MaintenanceState{Terminated: true, Activity: domain.ActivityExited, ActivityAt: at, TerminatedAt: &at, UpdatedAt: at}
}

// logicalTables hashes every column of every logical table. Only the selected
// session's permitted fields and append-only CDC bookkeeping are normalized.
func logicalTables(t *testing.T, db *sql.DB, target domain.SessionID, normalize bool) map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, name := range names {
		if normalize && name == "change_log" {
			continue
		}
		query := `SELECT * FROM "` + strings.ReplaceAll(name, `"`, `""`) + `"`
		rows, err := db.Query(query)
		if err != nil {
			t.Fatalf("read all columns of %s: %v", name, err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		var records []string
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			row := map[string]any{}
			for i, column := range columns {
				row[column] = values[i]
			}
			if normalize && name == "sessions" && fmt.Sprint(row["id"]) == string(target) {
				for _, column := range []string{"is_terminated", "activity_state", "activity_last_at", "terminated_at", "updated_at", "revision"} {
					delete(row, column)
				}
			}
			encoded, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			records = append(records, string(encoded))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
		sort.Strings(records)
		encoded, _ := json.Marshal(struct {
			Columns []string
			Rows    []string
		}{columns, records})
		h := sha256.Sum256(encoded)
		out[name] = hex.EncodeToString(h[:])
	}
	return out
}

func fixtureFileHashes(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, tree := range []string{"worktree", "native"} {
		err := filepath.WalkDir(filepath.Join(dir, tree), func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			h := sha256.Sum256(data)
			out[path] = hex.EncodeToString(h[:])
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestMaintenanceArchivePreservesEveryLogicalTableAndNonterminalColumn(t *testing.T) {
	s, db, dir, id := maintenanceFixture(t)
	ctx := context.Background()
	before, err := s.MaintenanceSnapshot(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	tables, files := logicalTables(t, db, id, true), fixtureFileHashes(t, dir)
	var changes int64
	if err := db.QueryRow(`SELECT COUNT(*) FROM change_log`).Scan(&changes); err != nil {
		t.Fatal(err)
	}
	after, err := s.CompareAndSwapMaintenanceArchive(ctx, before, terminalTarget(time.Date(2026, 12, 7, 12, 30, 0, 123000, time.UTC)))
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision != before.Revision+store.MaintenanceRevisionDelta || !after.State.Terminated || after.PreservedHash != before.PreservedHash {
		t.Fatalf("unexpected terminal transition: %+v", after)
	}
	if got := logicalTables(t, db, id, true); !reflect.DeepEqual(tables, got) {
		t.Fatalf("a non-allowed logical table/column changed: before=%v after=%v", tables, got)
	}
	if got := fixtureFileHashes(t, dir); !reflect.DeepEqual(files, got) {
		t.Fatal("worktree, generated prompt/skill, or native auth/history fixture changed")
	}
	var now int64
	if err := db.QueryRow(`SELECT COUNT(*) FROM change_log`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	if now != changes+1 {
		t.Fatalf("CDC delta=%d want1", now-changes)
	}
	restored, err := s.CompareAndSwapMaintenanceArchive(ctx, after, before.State)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Revision != before.Revision+2*store.MaintenanceRevisionDelta || restored.State.Terminated || restored.PreservedHash != before.PreservedHash {
		t.Fatal("rollback did not retain prior facts and monotonic audit revision")
	}
	if got := logicalTables(t, db, id, true); !reflect.DeepEqual(tables, got) {
		t.Fatal("rollback changed retained logical data")
	}
}

func TestMaintenanceArchiveRejectsStaleOrForgedSnapshot(t *testing.T) {
	for _, cause := range []string{"revision", "same-revision-raw-field", "project", "runtime", "digest"} {
		t.Run(cause, func(t *testing.T) {
			s, db, _, id := maintenanceFixture(t)
			expected, err := s.MaintenanceSnapshot(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			switch cause {
			case "revision":
				_, err = db.Exec(`UPDATE sessions SET latest_user_prompt='new request' WHERE id=?`, id)
			case "same-revision-raw-field":
				_, err = db.Exec(`DROP TRIGGER sessions_revision_update`)
				if err == nil {
					_, err = db.Exec(`UPDATE sessions SET latest_user_prompt='untracked change' WHERE id=?`, id)
				}
			case "project":
				expected.ProjectID = "other"
			case "runtime":
				expected.RuntimeLaunchID = "other"
			case "digest":
				expected.RecordHash = strings.Repeat("0", 64)
			}
			if err != nil {
				t.Fatal(err)
			}
			before := logicalTables(t, db, id, false)
			if _, err := s.CompareAndSwapMaintenanceArchive(context.Background(), expected, terminalTarget(time.Now())); !errors.Is(err, store.ErrMaintenanceConflict) {
				t.Fatalf("expected stale-snapshot conflict, got %v", err)
			}
			if after := logicalTables(t, db, id, false); !reflect.DeepEqual(before, after) {
				t.Fatal("rejected operation wrote logical data")
			}
		})
	}
}

func TestMaintenanceArchiveRollsBackUnexpectedTriggerMutation(t *testing.T) {
	s, db, _, id := maintenanceFixture(t)
	if _, err := db.Exec(`CREATE TRIGGER maintenance_test_corruption AFTER UPDATE ON sessions WHEN NEW.is_terminated=1 BEGIN UPDATE sessions SET prompt='unexpected mutation' WHERE id=NEW.id; END`); err != nil {
		t.Fatal(err)
	}
	before, err := s.MaintenanceSnapshot(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	tables := logicalTables(t, db, id, false)
	if _, err := s.CompareAndSwapMaintenanceArchive(context.Background(), before, terminalTarget(time.Now())); err == nil {
		t.Fatal("preservation failure was not rejected")
	}
	if got := logicalTables(t, db, id, false); !reflect.DeepEqual(tables, got) {
		t.Fatal("failed preservation check committed a partial change")
	}
}

func TestMaintenanceRawRowHashPreservesInvalidUTF8Bytes(t *testing.T) {
	s, db, _, id := maintenanceFixture(t)
	if _, err := db.Exec(`UPDATE sessions SET prompt=? WHERE id=?`, "legacy-\xff", id); err != nil {
		t.Fatal(err)
	}
	before, err := s.MaintenanceSnapshot(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TRIGGER sessions_revision_update`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE sessions SET prompt=? WHERE id=?`, "legacy-\xfe", id); err != nil {
		t.Fatal(err)
	}
	after, err := s.MaintenanceSnapshot(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision != before.Revision || after.RecordHash == before.RecordHash || after.PreservedHash == before.PreservedHash {
		t.Fatal("different legacy byte strings collapsed to one reviewed row hash")
	}
	if _, err := s.CompareAndSwapMaintenanceArchive(context.Background(), before, terminalTarget(time.Now())); !errors.Is(err, store.ErrMaintenanceConflict) {
		t.Fatalf("invalid UTF-8 source change bypassed CAS: %v", err)
	}
}

func TestMaintenanceRawDigestProcessHelper(t *testing.T) {
	dir := os.Getenv("AO_MAINTENANCE_HASH_HELPER_DIR")
	if dir == "" {
		return
	}
	if os.Getenv("AO_MAINTENANCE_HASH_HELPER_GOB_ACTIVITY") == "1" {
		if err := gob.NewEncoder(io.Discard).Encode(struct{ Unrelated string }{"prior-type-activity"}); err != nil {
			t.Fatal(err)
		}
	}
	u := url.URL{Path: filepath.Join(dir, "ao.db")}
	db, err := sql.Open("ao-sqlite", "file:"+u.EscapedPath()+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	s := store.NewStore(db, db)
	defer s.Close()
	snapshot, err := s.MaintenanceSnapshot(context.Background(), domain.SessionID(os.Getenv("AO_MAINTENANCE_HASH_HELPER_ID")))
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("RAW_ROW_DIGEST:" + snapshot.RecordHash + ":" + snapshot.PreservedHash)
}

func TestMaintenanceRawDigestStableAcrossProcessesAndPriorTypeActivity(t *testing.T) {
	s, db, dir, id := maintenanceFixture(t)
	if _, err := db.Exec(`UPDATE sessions SET prompt=? WHERE id=?`, "raw-\xff-byte", id); err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.MaintenanceSnapshot(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	want := "RAW_ROW_DIGEST:" + snapshot.RecordHash + ":" + snapshot.PreservedHash
	for _, activity := range []string{"0", "1"} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMaintenanceRawDigestProcessHelper$")
		cmd.Env = append(os.Environ(), "AO_MAINTENANCE_HASH_HELPER_DIR="+dir, "AO_MAINTENANCE_HASH_HELPER_ID="+string(id), "AO_MAINTENANCE_HASH_HELPER_GOB_ACTIVITY="+activity)
		out, err := cmd.CombinedOutput()
		cancel()
		if err != nil {
			t.Fatalf("raw digest child: %v %s", err, out)
		}
		if !strings.Contains(string(out), want) {
			t.Fatalf("raw row hash depends on process history: %s", out)
		}
	}
}

func TestMaintenancePendingTurnsAndExactQueueCancellation(t *testing.T) {
	s, session, conversation := conversationFixture(t)
	ctx := context.Background()
	for _, id := range []string{"reviewed", "sibling"} {
		created, err := s.AppendUserMessage(ctx, conversation, session, "gen-1", domain.ConversationMessage{ID: id + "-message", Text: "synthetic retained " + id, Origin: domain.MessageOriginHuman}, id, histClock)
		if err != nil || !created {
			t.Fatalf("seed turn: %v", err)
		}
	}
	snapshot, err := s.MaintenanceSnapshot(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.PendingTurns) != 2 {
		t.Fatalf("pending inventory=%d", len(snapshot.PendingTurns))
	}
	if _, err := s.CompareAndSwapMaintenanceArchive(ctx, snapshot, terminalTarget(histClock.Add(time.Hour))); !errors.Is(err, store.ErrMaintenanceConflict) {
		t.Fatalf("pending work archived: %v", err)
	}
	expected, err := s.MaintenanceQueuedTurn(ctx, "reviewed")
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := s.MaintenanceQueuedTurn(ctx, "sibling")
	if err != nil {
		t.Fatal(err)
	}
	forged := expected
	forged.RequestHash = strings.Repeat("0", 64)
	if _, err := s.ReconcileMaintenanceQueuedTurn(ctx, forged, histClock.Add(time.Minute)); !errors.Is(err, store.ErrMaintenanceConflict) {
		t.Fatalf("changed request was cancelled: %v", err)
	}
	after, err := s.ReconcileMaintenanceQueuedTurn(ctx, expected, histClock.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if after.State != domain.TurnStateCancelled || after.RequestHash != expected.RequestHash || after.MessageHash != expected.MessageHash || after.TurnPreservedHash != expected.TurnPreservedHash {
		t.Fatal("original queued request was changed or marked completed")
	}
	still, err := s.MaintenanceQueuedTurn(ctx, "sibling")
	if err != nil || !reflect.DeepEqual(sibling, still) {
		t.Fatal("sibling queue item changed")
	}
	if _, err := s.ReconcileMaintenanceQueuedTurn(ctx, expected, histClock.Add(time.Minute)); !errors.Is(err, store.ErrMaintenanceConflict) {
		t.Fatalf("cancelled item accepted as still queued: %v", err)
	}
	snapshot, err = s.MaintenanceSnapshot(ctx, session)
	if err != nil || len(snapshot.PendingTurns) != 1 {
		t.Fatalf("sibling pending work no longer blocks archive: %+v %v", snapshot, err)
	}
}

func TestMaintenanceQueueCancellationRefusesDispatchedOrPromotedTurn(t *testing.T) {
	for _, kind := range []string{"running", "reserved"} {
		t.Run(kind, func(t *testing.T) {
			s, session, conversation := conversationFixture(t)
			ctx := context.Background()
			_, err := s.AppendUserMessage(ctx, conversation, session, "gen-1", domain.ConversationMessage{ID: "input", Text: "synthetic", Origin: domain.MessageOriginHuman}, "turn", histClock)
			if err != nil {
				t.Fatal(err)
			}
			expected, err := s.MaintenanceQueuedTurn(ctx, "turn")
			if err != nil {
				t.Fatal(err)
			}
			if kind == "running" {
				err = s.BindTurnToProvider(ctx, "turn", "provider-turn", histClock.Add(time.Second))
			} else {
				_, err = s.ClaimQueuedBatch(ctx, conversation, false, 0, histClock.Add(time.Second))
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.ReconcileMaintenanceQueuedTurn(ctx, expected, histClock.Add(time.Minute)); !errors.Is(err, store.ErrMaintenanceConflict) {
				t.Fatalf("dispatched/promotion-reserved request cancelled: %v", err)
			}
		})
	}
}
