package sessionarchive

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/datadirlock"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	sqlitestore "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

type Guard struct {
	mu          sync.Mutex
	request     Request
	requestHash string
	id          string
	lock        *datadirlock.Lock
	db          *sqlite.Store
	dbIdentity  os.FileInfo
	journal     *journal
	scope       map[domain.SessionID]SessionScope
	excluded    map[domain.SessionID]ExcludedSession
	processes   func(context.Context, Quiescence) ([]ProcessIdentity, error)
	now         func() time.Time
	closed      bool
}

func Open(ctx context.Context, request Request, journalDir string) (*Guard, error) {
	if !supportedPlatform() {
		return nil, fmt.Errorf("this maintenance build is qualified for Windows only")
	}
	return open(ctx, request, journalDir, QualifiedSchema, nativeProcesses, time.Now)
}

// InspectProcesses returns identity-only native/runtime candidates for preparing
// exact unrelated-owner exclusions. It does not read commands, tokens, native
// histories, or working directories, and never stops a process.
func InspectProcesses(ctx context.Context) ([]ProcessIdentity, error) {
	return nativeProcesses(ctx, Quiescence{})
}

func open(ctx context.Context, request Request, journalDir, qualifiedSchema string, processes func(context.Context, Quiescence) ([]ProcessIdentity, error), now func() time.Time) (_ *Guard, resultErr error) {
	if request.Format != Format || request.SourceCommit != SourceCommit || !sha256Pattern.MatchString(qualifiedSchema) || request.SchemaSHA256 != qualifiedSchema {
		return nil, fmt.Errorf("request is not bound to the source and independently qualified primary schema")
	}
	if !filepath.IsAbs(request.DataDir) || request.ProjectID == "" || len(request.Scope) == 0 {
		return nil, fmt.Errorf("explicit existing data directory, project, and complete session scope are required")
	}
	identity, err := sqlite.MaintenanceDatabaseIdentity(request.DataDir)
	if err != nil {
		return nil, err
	}
	fileID, err := DatabaseIdentity(request.DataDir)
	if err != nil || request.DatabaseIdentity != fileID {
		return nil, fmt.Errorf("source database identity is not the explicitly reviewed file")
	}
	j, err := openJournal(journalDir, request.DataDir)
	if err != nil {
		return nil, err
	}
	if err := validateEvidence(ctx, request, now().UTC()); err != nil {
		return nil, err
	}
	idBytes := make([]byte, 24)
	if _, err := rand.Read(idBytes); err != nil {
		return nil, err
	}
	authorization := request
	// A later guard may refresh the process census while recovering the same
	// durable operation. All source/file/scope/preservation bindings stay exact.
	authorization.Quiescence = Quiescence{}
	digest, err := sqlitestore.MaintenanceDigest(authorization)
	if err != nil {
		return nil, err
	}
	g := &Guard{request: request, requestHash: digest, id: hex.EncodeToString(idBytes), dbIdentity: identity, journal: j, scope: map[domain.SessionID]SessionScope{}, excluded: map[domain.SessionID]ExcludedSession{}, processes: processes, now: now}
	for _, s := range request.Scope {
		if s.ID == "" || (s.NativeID == "") != s.NativeIdentityAbsent || g.scope[s.ID].ID != "" {
			return nil, fmt.Errorf("session scope has missing identity or duplicates")
		}
		g.scope[s.ID] = s
	}
	for _, s := range request.ExcludedSessions {
		if s.ID == "" || s.ProjectID == "" || s.ProjectID == request.ProjectID ||
			!sha256Pattern.MatchString(s.SnapshotSHA256) || g.scope[s.ID].ID != "" || g.excluded[s.ID].ID != "" {
			return nil, fmt.Errorf("foreign session exclusion is incomplete, overlapping, or belongs to target project")
		}
		g.excluded[s.ID] = s
	}
	if err := g.checkProcesses(ctx); err != nil {
		return nil, err
	}
	g.lock, err = datadirlock.Acquire(ctx, request.DataDir, 0)
	if err != nil {
		return nil, fmt.Errorf("exclusive source ownership unavailable; no writer opened: %w", err)
	}
	defer func() {
		if resultErr != nil {
			if g.db != nil {
				_ = g.db.Close()
			}
			_ = g.lock.Release()
		}
	}()
	if err := g.checkIdentity(ctx); err != nil {
		return nil, err
	}
	g.db, err = sqlite.OpenMaintenance(ctx, request.DataDir, qualifiedSchema, g.lock)
	if err != nil {
		return nil, err
	}
	if err := g.checkScope(ctx); err != nil {
		return nil, err
	}
	if err := g.checkProcesses(ctx); err != nil {
		return nil, err
	}
	if _, err := j.write("guard-"+g.id, struct {
		Status  Status  `json:"status"`
		Request Request `json:"request"`
	}{g.status(), request}); err != nil {
		return nil, err
	}
	return g, nil
}

func validateEvidence(ctx context.Context, request Request, now time.Time) error {
	q := request.Quiescence
	if !q.NoUnknownOwners || !q.LaunchersFenced || q.ObservedAt.IsZero() || q.ObservedAt.After(now.Add(time.Second)) || now.Sub(q.ObservedAt) > 5*time.Minute {
		return fmt.Errorf("fresh complete native-owner inventory and launcher fence are required")
	}
	if len(q.OwnedProcesses) == 0 {
		return fmt.Errorf("owned daemon/native process identities must be explicitly inventoried")
	}
	if err := verifyEvidence(ctx, q.Inventory, "native-owner-inventory"); err != nil {
		return err
	}
	if err := verifyEvidence(ctx, q.LauncherFence, "launcher-fence"); err != nil {
		return err
	}
	for _, p := range q.OwnedProcesses {
		if p.PID == 0 || p.CreatedAt.IsZero() || !filepath.IsAbs(p.Executable) {
			return fmt.Errorf("owned process identity is incomplete")
		}
	}
	for _, p := range q.Unrelated {
		if p.PID == 0 || p.CreatedAt.IsZero() || !filepath.IsAbs(p.Executable) || p.Reason == "" {
			return fmt.Errorf("unrelated-process exclusion is incomplete")
		}
	}
	seen := map[string]bool{}
	for _, ref := range request.Preservation {
		if ref.Kind != "source-preservation" && ref.Kind != "native-preservation" {
			return fmt.Errorf("unknown preservation evidence kind")
		}
		if seen[ref.Kind] {
			return fmt.Errorf("duplicate preservation evidence kind")
		}
		if err := verifyEvidence(ctx, ref, ref.Kind); err != nil {
			return err
		}
		seen[ref.Kind] = true
	}
	if !seen["source-preservation"] || !seen["native-preservation"] {
		return fmt.Errorf("verified source and native-state preservation receipts are required")
	}
	return nil
}

func (g *Guard) checkProcesses(ctx context.Context) error {
	current, err := g.processes(ctx, g.request.Quiescence)
	if err != nil {
		return err
	}
	for _, process := range current {
		for _, owned := range g.request.Quiescence.OwnedProcesses {
			if sameProcess(process, owned) {
				return fmt.Errorf("owned process %d is still active; no cancellation or stop is attempted", process.PID)
			}
		}
		excluded := false
		for _, other := range g.request.Quiescence.Unrelated {
			if sameProcess(process, other.ProcessIdentity) {
				excluded = true
				break
			}
		}
		if !excluded {
			return fmt.Errorf("relevant process %d has no exact reviewed unrelated-owner exclusion", process.PID)
		}
	}
	return nil
}

func (g *Guard) checkIdentity(ctx context.Context) error {
	if g.closed || !g.lock.HoldsDirectory(g.request.DataDir) {
		return fmt.Errorf("source ownership token no longer protects the original directory")
	}
	current, err := sqlite.MaintenanceDatabaseIdentity(g.request.DataDir)
	if err != nil || !os.SameFile(current, g.dbIdentity) {
		return fmt.Errorf("source database file identity changed")
	}
	fileID, err := DatabaseIdentity(g.request.DataDir)
	if err != nil || fileID != g.request.DatabaseIdentity {
		return fmt.Errorf("source database durable file identity changed")
	}
	_, digest, err := sqlite.MaintenanceSchema(ctx, g.request.DataDir)
	if err != nil {
		return err
	}
	if digest != g.request.SchemaSHA256 {
		return fmt.Errorf("source schema or migration history changed")
	}
	return nil
}

func (g *Guard) checkScope(ctx context.Context) error {
	ids, err := g.db.MaintenanceSessionIDs(ctx)
	if err != nil {
		return err
	}
	seenForeign := map[domain.SessionID]bool{}
	for _, id := range ids {
		snapshot, err := g.db.MaintenanceSnapshot(ctx, id)
		if err != nil {
			return err
		}
		if excluded, ok := g.excluded[id]; ok {
			digest, err := sqlitestore.MaintenanceDigest(snapshot)
			if err != nil || snapshot.ProjectID != excluded.ProjectID || snapshot.ProjectID == g.request.ProjectID ||
				snapshot.State.Terminated || digest != excluded.SnapshotSHA256 {
				return fmt.Errorf("foreign session %s differs from its reviewed read-only snapshot", id)
			}
			seenForeign[id] = true
			continue
		}
		scope, exists := g.scope[id]
		if !exists {
			return fmt.Errorf("unarchived session %s is outside the reviewed native-owner inventory", id)
		}
		if snapshot.ProjectID != g.request.ProjectID || snapshot.NativeID != scope.NativeID || snapshot.RuntimeLaunchID != scope.RuntimeLaunchID || snapshot.WorkspacePath != scope.WorkspacePath {
			return fmt.Errorf("session %s identity changed or belongs to another project", id)
		}
	}
	if len(seenForeign) != len(g.excluded) {
		return fmt.Errorf("a reviewed foreign session disappeared or was terminated")
	}
	return nil
}

func (g *Guard) checkFence(ctx context.Context) error {
	if err := g.checkIdentity(ctx); err != nil {
		return err
	}
	if err := g.checkScope(ctx); err != nil {
		return err
	}
	return g.checkProcesses(ctx)
}

func (g *Guard) status() Status {
	return Status{Format: Format, GuardID: g.id, LockHeld: !g.closed && g.lock.HoldsDirectory(g.request.DataDir), SourceCommit: SourceCommit, SchemaSHA256: g.request.SchemaSHA256, RequestHash: g.requestHash, ScopeCount: len(g.scope), ObservedAt: g.now().UTC()}
}

func (g *Guard) Status(ctx context.Context) (Status, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.checkFence(ctx); err != nil {
		return g.status(), err
	}
	return g.status(), nil
}

func (g *Guard) Plan(ctx context.Context, ids []domain.SessionID) (Plan, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.checkFence(ctx); err != nil {
		return Plan{}, err
	}
	if len(ids) == 0 {
		return Plan{}, fmt.Errorf("explicit session IDs are required; there is no all or force operation")
	}
	ids = append([]domain.SessionID(nil), ids...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	p := Plan{Format: Format, GuardID: g.id, RequestHash: g.requestHash, SourceCommit: SourceCommit, SchemaSHA256: g.request.SchemaSHA256, CreatedAt: g.now().UTC(), Sessions: []sqlitestore.MaintenanceSnapshot{}}
	for i, id := range ids {
		if i > 0 && ids[i-1] == id {
			return Plan{}, fmt.Errorf("duplicate session selection")
		}
		scope, ok := g.scope[id]
		if !ok {
			return Plan{}, fmt.Errorf("session is outside the reviewed scope")
		}
		if scope.Disposition != "accepted-main" || !commitPattern.MatchString(scope.AcceptedMain) {
			return Plan{}, fmt.Errorf("session %s has no accepted-main representation; candidate work remains held", id)
		}
		if err := verifyEvidence(ctx, scope.Representation, "accepted-main-representation"); err != nil {
			return Plan{}, err
		}
		snapshot, err := g.db.MaintenanceSnapshot(ctx, id)
		if err != nil {
			return Plan{}, err
		}
		if snapshot.ProjectID != g.request.ProjectID || snapshot.NativeID != scope.NativeID ||
			snapshot.RuntimeLaunchID != scope.RuntimeLaunchID || snapshot.WorkspacePath != scope.WorkspacePath {
			return Plan{}, fmt.Errorf("selected session identity or project changed")
		}
		if snapshot.State.Terminated || len(snapshot.Holds) > 0 || len(snapshot.PendingTurns) > 0 {
			return Plan{}, fmt.Errorf("session %s is not eligible: terminated=%t holds=%v pendingTurns=%d", id, snapshot.State.Terminated, snapshot.Holds, len(snapshot.PendingTurns))
		}
		p.Sessions = append(p.Sessions, snapshot)
	}
	id, err := sqlitestore.MaintenanceDigest(p)
	if err != nil {
		return Plan{}, err
	}
	p.ID = id
	if _, err := g.journal.write("plan-"+id, p); err != nil {
		return Plan{}, err
	}
	return p, nil
}

// Release only closes this offline store and its OS ownership token. It never
// starts an AO daemon/provider or releases a Git worktree lock. The caller must
// keep the separate launcher fence in place; this token ends on release/crash.
func (g *Guard) Release() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil
	}
	if _, err := g.journal.write("release-"+g.id, struct {
		GuardID       string    `json:"guardId"`
		At            time.Time `json:"at"`
		OwnershipEnds bool      `json:"ownershipEnds"`
	}{g.id, g.now().UTC(), true}); err != nil {
		return err
	}
	if err := g.db.Close(); err != nil {
		return err
	}
	if err := g.lock.Release(); err != nil {
		return err
	}
	g.closed = true
	return nil
}
