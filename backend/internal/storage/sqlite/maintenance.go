package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/datadirlock"
	sqlitestore "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

// MaintenanceSchema identifies an existing, version-matched database without
// migrations, repair, search-index initialization or a writable connection.
func MaintenanceSchema(ctx context.Context, dataDir string) (int64, string, error) {
	if _, err := maintenanceDatabaseFile(dataDir); err != nil {
		return 0, "", err
	}
	db, err := sql.Open("ao-sqlite", databaseURI(dataDir)+readOnlyPragmas)
	if err != nil {
		return 0, "", err
	}
	defer db.Close()
	want, err := expectedMigrationVersion()
	if err != nil {
		return 0, "", err
	}
	var got int64
	if err := db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version_id),0) FROM goose_db_version WHERE is_applied=1").Scan(&got); err != nil {
		return 0, "", fmt.Errorf("maintenance schema: %w", err)
	}
	if got != want {
		return got, "", fmt.Errorf("maintenance schema mismatch: database %d, source %d; migration is forbidden", got, want)
	}
	rows, err := db.QueryContext(ctx, "SELECT type,name,tbl_name,COALESCE(sql,'') FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%' ORDER BY type,name")
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	h := sha256.New()
	enc := json.NewEncoder(h)
	for rows.Next() {
		var row [4]string
		if err := rows.Scan(&row[0], &row[1], &row[2], &row[3]); err != nil {
			return 0, "", err
		}
		if err := enc.Encode(row); err != nil {
			return 0, "", err
		}
	}
	if err := rows.Err(); err != nil {
		return 0, "", err
	}
	if err := rows.Close(); err != nil {
		return 0, "", err
	}
	versions, err := db.QueryContext(ctx, "SELECT version_id,is_applied FROM goose_db_version ORDER BY version_id,is_applied")
	if err != nil {
		return 0, "", err
	}
	defer versions.Close()
	for versions.Next() {
		var version int64
		var applied bool
		if err := versions.Scan(&version, &applied); err != nil {
			return 0, "", err
		}
		if err := enc.Encode(struct {
			Version int64
			Applied bool
		}{version, applied}); err != nil {
			return 0, "", err
		}
	}
	if err := versions.Err(); err != nil {
		return 0, "", err
	}
	return got, hex.EncodeToString(h.Sum(nil)), nil
}

// OpenMaintenance opens only an existing reviewed schema, and only while the
// caller retains AO's actual data-directory ownership token. In particular it
// never calls Open, OpenPreMigrated, migrate, repair or withSearchIndex.
func OpenMaintenance(ctx context.Context, dataDir, expectedSchema string, ownership *datadirlock.Lock) (*Store, error) {
	if !ownership.HoldsDirectory(dataDir) {
		return nil, fmt.Errorf("maintenance requires the held daemon data-directory lock")
	}
	before, err := maintenanceDatabaseFile(dataDir)
	if err != nil {
		return nil, err
	}
	_, digest, err := MaintenanceSchema(ctx, dataDir)
	if err != nil {
		return nil, err
	}
	if len(expectedSchema) != 64 || expectedSchema != digest {
		return nil, fmt.Errorf("maintenance schema digest differs from the reviewed plan")
	}
	// mode=rw cannot create a missing database. These connection-local pragmas
	// retain existing journal mode and use FULL durability for the explicit write.
	dsn := databaseURI(dataDir) + "?mode=rw&_pragma=busy_timeout(0)&_pragma=foreign_keys(ON)&_pragma=synchronous(FULL)"
	writer, err := sql.Open("ao-sqlite", dsn)
	if err != nil {
		return nil, err
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)
	if err := writer.PingContext(ctx); err != nil {
		_ = writer.Close()
		return nil, err
	}
	after, err := maintenanceDatabaseFile(dataDir)
	if err != nil || !os.SameFile(before, after) {
		_ = writer.Close()
		return nil, fmt.Errorf("maintenance database identity changed")
	}
	reader, err := sql.Open("ao-sqlite", databaseURI(dataDir)+readOnlyPragmas)
	if err != nil {
		_ = writer.Close()
		return nil, err
	}
	reader.SetMaxOpenConns(1)
	reader.SetMaxIdleConns(1)
	if err := reader.PingContext(ctx); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return nil, err
	}
	if !ownership.HoldsDirectory(dataDir) {
		_ = reader.Close()
		_ = writer.Close()
		return nil, fmt.Errorf("maintenance lock identity changed during open")
	}
	return sqlitestore.NewStore(writer, reader), nil
}

func maintenanceDatabaseFile(dataDir string) (os.FileInfo, error) {
	abs, err := filepath.Abs(filepath.Clean(dataDir))
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("maintenance requires an existing data directory: %w", err)
	}
	same := real == abs
	if runtime.GOOS == "windows" {
		same = strings.EqualFold(real, abs)
	}
	if !same {
		return nil, fmt.Errorf("maintenance refuses a linked data-directory alias")
	}
	directory, err := os.Lstat(abs)
	if err != nil || !directory.IsDir() {
		return nil, fmt.Errorf("maintenance data path is not an existing directory")
	}
	if lock, err := os.Lstat(filepath.Join(abs, "daemon.lock")); err == nil {
		if err := datadirlock.ValidateUniqueFile(filepath.Join(abs, "daemon.lock")); err != nil {
			return nil, err
		}
		if !lock.Mode().IsRegular() || lock.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("maintenance refuses a linked or nonregular daemon lock")
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	info, err := os.Lstat(filepath.Join(abs, "ao.db"))
	if err != nil {
		return nil, fmt.Errorf("maintenance requires an existing database: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("maintenance database must be a regular, unlinked file")
	}
	if err := datadirlock.ValidateUniqueFile(filepath.Join(abs, "ao.db")); err != nil {
		return nil, err
	}
	return info, nil
}

// MaintenanceDatabaseIdentity validates the existing canonical directory and
// regular database before Acquire is allowed to create its diagnostic lock file.
func MaintenanceDatabaseIdentity(dataDir string) (os.FileInfo, error) {
	return maintenanceDatabaseFile(dataDir)
}
