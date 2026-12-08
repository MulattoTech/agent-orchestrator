package sqlite_test

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/datadirlock"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func closedMaintenanceFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	s, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

func mutateMaintenanceFixture(t *testing.T, dir, query string) {
	t.Helper()
	u := url.URL{Path: filepath.Join(dir, "ao.db")}
	db, err := sql.Open("sqlite", "file:"+u.EscapedPath()+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceSchemaAndOpenRequireExactExistingOwnership(t *testing.T) {
	dir := closedMaintenanceFixture(t)
	ctx := context.Background()
	version, digest, err := sqlite.MaintenanceSchema(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("source-generated schema version=%d digest=%s", version, digest)
	if version != 20261205090000000 || len(digest) != 64 {
		t.Fatal("source schema mismatch")
	}
	if _, err := sqlite.OpenMaintenance(ctx, dir, digest, nil); err == nil {
		t.Fatal("writer opened without ownership")
	}
	lock, err := datadirlock.Acquire(ctx, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if _, err := sqlite.OpenMaintenance(ctx, dir, strings.Repeat("0", 64), lock); err == nil {
		t.Fatal("unreviewed schema accepted")
	}
	other := closedMaintenanceFixture(t)
	if _, err := sqlite.OpenMaintenance(ctx, other, digest, lock); err == nil {
		t.Fatal("different directory accepted under unrelated token")
	}
	// A maintenance open must not initialize the optional search index.
	for _, name := range []string{"search.db", "search.db-wal", "search.db-shm"} {
		err := os.Remove(filepath.Join(dir, name))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	store, err := sqlite.OpenMaintenance(ctx, dir, digest, lock)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "search.db")); !os.IsNotExist(err) {
		t.Fatalf("maintenance initialized search: %v", err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlite.OpenMaintenance(ctx, dir, digest, lock); err == nil {
		t.Fatal("released token accepted")
	}
}

func TestMaintenanceOpenNeverMigratesOrRepairsUnknownSchema(t *testing.T) {
	for _, query := range []string{
		`UPDATE goose_db_version SET version_id=20261206090000000 WHERE version_id=20261205090000000`,
		`DELETE FROM goose_db_version WHERE version_id=(SELECT MIN(version_id) FROM goose_db_version WHERE version_id>0)`,
		`DROP TRIGGER sessions_revision_update`,
		`CREATE INDEX maintenance_unreviewed_index ON sessions(model)`,
	} {
		t.Run(query, func(t *testing.T) {
			dir := closedMaintenanceFixture(t)
			ctx := context.Background()
			_, digest, err := sqlite.MaintenanceSchema(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			mutateMaintenanceFixture(t, dir, query)
			before, err := os.ReadFile(filepath.Join(dir, "ao.db"))
			if err != nil {
				t.Fatal(err)
			}
			lock, err := datadirlock.Acquire(ctx, dir, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Release()
			if store, err := sqlite.OpenMaintenance(ctx, dir, digest, lock); err == nil {
				store.Close()
				t.Fatal("altered schema/history accepted")
			}
			after, err := os.ReadFile(filepath.Join(dir, "ao.db"))
			if err != nil {
				t.Fatal(err)
			}
			if string(before) != string(after) {
				t.Fatal("refused maintenance open changed database bytes")
			}
		})
	}
}

func TestMaintenanceMissingOrAliasedDatabaseIsRejected(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")
	if _, _, err := sqlite.MaintenanceSchema(context.Background(), missing); err == nil {
		t.Fatal("missing source accepted")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("inspection created source directory")
	}
	dir := closedMaintenanceFixture(t)
	alias := filepath.Join(t.TempDir(), "ao.db")
	if err := os.Link(filepath.Join(dir, "ao.db"), alias); err != nil {
		t.Skipf("hard-link fixture unsupported: %v", err)
	}
	if _, _, err := sqlite.MaintenanceSchema(context.Background(), dir); err == nil {
		t.Fatal("hard-linked database accepted")
	}
}
