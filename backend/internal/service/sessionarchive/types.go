// Package sessionarchive implements an explicitly invoked offline maintenance
// capability. It does not construct a daemon, native provider, session manager,
// workspace manager, event bus, or background recovery/cleanup controller.
package sessionarchive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	sqlitestore "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

const Format = "ao-offline-archive/v1"
const SourceCommit = "001f238b0d25ff8055e1a0f941dedb92d594eed3"

// QualifiedSchema is pinned only after the matching source-generated schema and
// the preserved primary database have been independently compared. An empty
// value is deliberately unusable; the CLI never accepts an override.
const QualifiedSchema = "" // Fail closed until secondary copy qualification is reviewed.

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
var operationPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,79}$`)

type EvidenceFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Kind   string `json:"kind"`
}

type ProcessIdentity struct {
	PID        uint32    `json:"pid"`
	Executable string    `json:"executable"`
	CreatedAt  time.Time `json:"createdAt"`
}

// UnrelatedProcess is an explicit, reviewed exclusion for another installation
// or the user's tools. Unknown processes with a monitored executable name hold
// maintenance. PID alone never establishes either ownership or an exclusion.
type UnrelatedProcess struct {
	ProcessIdentity
	Reason string `json:"reason"`
}

type Quiescence struct {
	ObservedAt      time.Time          `json:"observedAt"`
	NoUnknownOwners bool               `json:"noUnknownOwners"`
	LaunchersFenced bool               `json:"launchersFenced"`
	Inventory       EvidenceFile       `json:"inventory"`
	LauncherFence   EvidenceFile       `json:"launcherFence"`
	OwnedProcesses  []ProcessIdentity  `json:"ownedProcesses"`
	Unrelated       []UnrelatedProcess `json:"unrelatedProcesses"`
}

type SessionScope struct {
	ID                   domain.SessionID `json:"id"`
	NativeID             string           `json:"nativeId"`
	NativeIdentityAbsent bool             `json:"nativeIdentityAbsent,omitempty"`
	RuntimeLaunchID      string           `json:"runtimeLaunchId"`
	WorkspacePath        string           `json:"workspacePath"`
	AcceptedMain         string           `json:"acceptedMain"`
	Disposition          string           `json:"disposition"`
	Representation       EvidenceFile     `json:"representation"`
}

// ExcludedSession is an explicitly reviewed, read-only foreign-session
// identity. SnapshotSHA256 binds the complete MaintenanceSnapshot, not just ID.
type ExcludedSession = sqlitestore.MaintenanceForeignSession

type Request struct {
	Format           string            `json:"format"`
	SourceCommit     string            `json:"sourceCommit"`
	SchemaSHA256     string            `json:"schemaSha256"`
	DataDir          string            `json:"dataDir"`
	DatabaseIdentity string            `json:"databaseIdentity"`
	ProjectID        domain.ProjectID  `json:"projectId"`
	Preservation     []EvidenceFile    `json:"preservation"`
	Scope            []SessionScope    `json:"scope"`
	ExcludedSessions []ExcludedSession `json:"excludedSessions,omitempty"`
	Quiescence       Quiescence        `json:"quiescence"`
}

type Plan struct {
	Format       string                            `json:"format"`
	ID           string                            `json:"id"`
	GuardID      string                            `json:"guardId"`
	RequestHash  string                            `json:"requestHash"`
	SourceCommit string                            `json:"sourceCommit"`
	SchemaSHA256 string                            `json:"schemaSha256"`
	CreatedAt    time.Time                         `json:"createdAt"`
	Sessions     []sqlitestore.MaintenanceSnapshot `json:"sessions"`
}

type Status struct {
	Format       string    `json:"format"`
	GuardID      string    `json:"guardId"`
	LockHeld     bool      `json:"lockHeld"`
	SourceCommit string    `json:"sourceCommit"`
	SchemaSHA256 string    `json:"schemaSha256"`
	RequestHash  string    `json:"requestHash"`
	ScopeCount   int       `json:"scopeCount"`
	ObservedAt   time.Time `json:"observedAt"`
}

type Result struct {
	OperationID string                                `json:"operationId"`
	Phase       string                                `json:"phase"`
	ObservedAt  time.Time                             `json:"observedAt"`
	Session     *sqlitestore.MaintenanceSnapshot      `json:"session,omitempty"`
	Queue       *sqlitestore.MaintenanceQueueSnapshot `json:"queue,omitempty"`
	Receipt     string                                `json:"receipt"`
}

func hashBytes(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func verifyEvidence(ctx context.Context, ref EvidenceFile, wantKind string) error {
	if ref.Kind != wantKind || !filepath.IsAbs(ref.Path) || !sha256Pattern.MatchString(ref.SHA256) {
		return fmt.Errorf("invalid %s evidence reference", wantKind)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Lstat(ref.Path)
	if err != nil {
		return fmt.Errorf("read %s evidence: %w", wantKind, err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > 64<<20 {
		return fmt.Errorf("%s evidence must be a bounded regular file", wantKind)
	}
	file, err := os.Open(ref.Path)
	if err != nil {
		return err
	}
	defer file.Close()
	h := sha256.New()
	count, err := io.Copy(h, io.LimitReader(file, (64<<20)+1))
	if err != nil {
		return err
	}
	if count > 64<<20 {
		return fmt.Errorf("evidence exceeds the size limit")
	}
	if hex.EncodeToString(h.Sum(nil)) != ref.SHA256 {
		return fmt.Errorf("%s evidence digest changed", wantKind)
	}
	return ctx.Err()
}

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func sameProcess(a, b ProcessIdentity) bool {
	return a.PID == b.PID && a.CreatedAt.Equal(b.CreatedAt) && samePath(a.Executable, b.Executable)
}
