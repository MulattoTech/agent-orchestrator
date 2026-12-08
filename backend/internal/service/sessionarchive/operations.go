package sessionarchive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	sqlitestore "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

type intent struct {
	Format        string                                `json:"format"`
	OperationID   string                                `json:"operationId"`
	Kind          string                                `json:"kind"`
	PlanID        string                                `json:"planId"`
	RequestHash   string                                `json:"requestHash"`
	SchemaSHA256  string                                `json:"schemaSha256"`
	At            time.Time                             `json:"at"`
	Before        *sqlitestore.MaintenanceSnapshot      `json:"before,omitempty"`
	Target        *sqlitestore.MaintenanceState         `json:"target,omitempty"`
	Queue         *sqlitestore.MaintenanceQueueSnapshot `json:"queue,omitempty"`
	ExternalProof *EvidenceFile                         `json:"externalProof,omitempty"`
}

func (g *Guard) readPlan(id string) (Plan, error) {
	return g.readBoundPlan(id, false)
}

func (g *Guard) readBoundPlan(id string, allowPreviousGuard bool) (Plan, error) {
	if !sha256Pattern.MatchString(id) {
		return Plan{}, fmt.Errorf("invalid plan identity")
	}
	var plan Plan
	if err := g.journal.read("plan-"+id, &plan); err != nil {
		return Plan{}, err
	}
	claimed := plan.ID
	plan.ID = ""
	digest, err := sqlitestore.MaintenanceDigest(plan)
	plan.ID = claimed
	if err != nil || claimed != id || digest != id || plan.Format != Format || plan.SourceCommit != SourceCommit || plan.SchemaSHA256 != g.request.SchemaSHA256 || plan.RequestHash != g.requestHash || (!allowPreviousGuard && plan.GuardID != g.id) || plan.GuardID == "" {
		return Plan{}, fmt.Errorf("plan integrity, guard identity, or request binding changed; make a new plan")
	}
	return plan, nil
}

func (g *Guard) readIntent(operationID string) (intent, error) {
	if !operationPattern.MatchString(operationID) {
		return intent{}, fmt.Errorf("invalid explicit operation ID")
	}
	var in intent
	if err := g.journal.read("operation-"+operationID+".intent", &in); err != nil {
		return intent{}, err
	}
	if in.Format != Format || in.OperationID != operationID || in.SchemaSHA256 != g.request.SchemaSHA256 || in.RequestHash != g.requestHash {
		return intent{}, fmt.Errorf("operation intent does not belong to this reviewed request")
	}
	if in.At.IsZero() {
		return intent{}, fmt.Errorf("operation has no durable intent timestamp")
	}
	switch in.Kind {
	case "archive":
		if in.Before == nil || in.Target == nil || in.Queue != nil || in.ExternalProof != nil {
			return intent{}, fmt.Errorf("invalid archive intent shape")
		}
		plan, err := g.readBoundPlan(in.PlanID, true)
		if err != nil {
			return intent{}, err
		}
		found := false
		for _, selected := range plan.Sessions {
			if sameSnapshot(selected, *in.Before) {
				found = true
				break
			}
		}
		if !found || !sameState(*in.Target, archiveTarget(in.At)) || in.At.Before(plan.CreatedAt) {
			return intent{}, fmt.Errorf("archive intent differs from its immutable reviewed plan")
		}
	case "cancel-exact-duplicate":
		if err := g.validateQueueIntent(in); err != nil {
			return intent{}, err
		}
	default:
		return intent{}, fmt.Errorf("unknown operation intent kind")
	}
	return in, nil
}

func archiveTarget(at time.Time) sqlitestore.MaintenanceState {
	at = at.UTC()
	return sqlitestore.MaintenanceState{Terminated: true, Activity: domain.ActivityExited, ActivityAt: at, TerminatedAt: &at, UpdatedAt: at}
}

func sameState(a, b sqlitestore.MaintenanceState) bool {
	x, err := sqlitestore.MaintenanceDigest(a)
	if err != nil {
		return false
	}
	y, err := sqlitestore.MaintenanceDigest(b)
	return err == nil && x == y
}

// Apply archives one explicitly selected session. Each worker has its own
// durable intent/receipt, so a later failure never masquerades as an atomic
// fleet-wide archive. A source change causes a conflict, never a retry against
// a newer revision.
func (g *Guard) Apply(ctx context.Context, planID string, sessionID domain.SessionID, operationID string) (Result, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.checkFence(ctx); err != nil {
		return Result{}, err
	}
	if !operationPattern.MatchString(operationID) {
		return Result{}, fmt.Errorf("invalid explicit operation ID")
	}
	plan, err := g.readPlan(planID)
	if err != nil {
		return Result{}, err
	}
	var before *sqlitestore.MaintenanceSnapshot
	for _, s := range plan.Sessions {
		if s.ID == sessionID {
			copy := s
			before = &copy
			break
		}
	}
	if before == nil {
		return Result{}, fmt.Errorf("session is not selected in this plan")
	}
	in, err := g.readIntent(operationID)
	if errors.Is(err, os.ErrNotExist) {
		at := g.now().UTC()
		target := archiveTarget(at)
		in = intent{Format: Format, OperationID: operationID, Kind: "archive", PlanID: planID, RequestHash: g.requestHash, SchemaSHA256: g.request.SchemaSHA256, At: at, Before: before, Target: &target}
		if _, err := g.journal.write("operation-"+operationID+".intent", in); err != nil {
			return Result{}, err
		}
	} else if err != nil {
		return Result{}, err
	}
	if in.Kind != "archive" || in.PlanID != planID || in.Before == nil || in.Target == nil || !sameSnapshot(*in.Before, *before) {
		return Result{}, fmt.Errorf("operation ID is already bound to a different action")
	}
	current, err := g.db.MaintenanceSnapshot(ctx, sessionID)
	if err != nil {
		return Result{}, err
	}
	if matchesTransition(current, *before, *in.Target, sqlitestore.MaintenanceRevisionDelta) {
		return g.recordResult(Result{OperationID: operationID, Phase: "APPLIED", Session: &current})
	}
	if !sameSnapshot(current, *before) {
		return Result{}, sqlitestore.ErrMaintenanceConflict
	}
	if err := g.checkIdentity(ctx); err != nil {
		return Result{}, err
	}
	after, err := g.db.CompareAndSwapMaintenanceArchive(ctx, *before, *in.Target, g.request.ExcludedSessions...)
	if err != nil {
		return Result{}, err
	}
	return g.recordResult(Result{OperationID: operationID, Phase: "APPLIED", Session: &after})
}

func sameSnapshot(a, b sqlitestore.MaintenanceSnapshot) bool {
	left, err := sqlitestore.MaintenanceDigest(a)
	if err != nil {
		return false
	}
	right, err := sqlitestore.MaintenanceDigest(b)
	return err == nil && left == right
}

func matchesTransition(current, before sqlitestore.MaintenanceSnapshot, state sqlitestore.MaintenanceState, revisionDelta int64) bool {
	if current.Revision != before.Revision+revisionDelta {
		return false
	}
	a, err := sqlitestore.MaintenanceDigest(current.State)
	if err != nil {
		return false
	}
	b, err := sqlitestore.MaintenanceDigest(state)
	if err != nil || a != b {
		return false
	}
	// A completed intent must account for every field, including all raw columns
	// represented by PreservedHash, holds, and pending-turn identities.
	current.State = before.State
	current.Revision = before.Revision
	current.RecordHash = before.RecordHash
	return sameSnapshot(current, before)
}

func (g *Guard) recordResult(result Result) (Result, error) {
	name := "operation-" + result.OperationID + "." + result.Phase
	result.ObservedAt = g.now().UTC()
	result.Receipt = g.journal.path(name)
	_, err := g.journal.write(name, result)
	if errors.Is(err, os.ErrExist) {
		var existing Result
		if err := g.journal.read(name, &existing); err != nil {
			return Result{}, err
		}
		left, right := existing, result
		left.ObservedAt, right.ObservedAt = time.Time{}, time.Time{}
		a, _ := sqlitestore.MaintenanceDigest(left)
		b, _ := sqlitestore.MaintenanceDigest(right)
		if a != b {
			return Result{}, fmt.Errorf("durable result conflicts with observed state")
		}
		return existing, nil
	}
	return result, err
}

func (g *Guard) Verify(ctx context.Context, operationID string) (Result, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.checkFence(ctx); err != nil {
		return Result{}, err
	}
	in, err := g.readIntent(operationID)
	if err != nil {
		return Result{}, err
	}
	if in.Kind == "cancel-exact-duplicate" {
		return g.verifyQueue(ctx, in)
	}
	if in.Kind != "archive" || in.Before == nil || in.Target == nil {
		return Result{}, fmt.Errorf("invalid archive intent")
	}
	current, err := g.db.MaintenanceSnapshot(ctx, in.Before.ID)
	if err != nil {
		return Result{}, err
	}
	if matchesTransition(current, *in.Before, *in.Target, sqlitestore.MaintenanceRevisionDelta) {
		return g.recordResult(Result{OperationID: operationID, Phase: "APPLIED", Session: &current})
	}
	if matchesTransition(current, *in.Before, in.Before.State, 2*sqlitestore.MaintenanceRevisionDelta) {
		var rollback intent
		if err := g.journal.read("operation-"+operationID+".rollback-intent", &rollback); err != nil {
			return Result{}, fmt.Errorf("restored state has no matching rollback intent: %w", err)
		}
		if err := g.validateRollbackIntent(rollback, in); err != nil {
			return Result{}, err
		}
		return g.recordResult(Result{OperationID: operationID, Phase: "ROLLED_BACK", Session: &current})
	}
	if sameSnapshot(current, *in.Before) {
		return Result{OperationID: operationID, Phase: "PREPARED_NOT_APPLIED", ObservedAt: g.now().UTC(), Session: &current, Receipt: g.journal.path("operation-" + operationID + ".intent")}, nil
	}
	return Result{}, sqlitestore.ErrMaintenanceConflict
}

// Rollback restores only the prior terminal facts while retaining new revision
// and CDC audit entries. It never starts a provider, restores/deletes a worktree,
// replaces a database, or requeues the separately cancelled duplicate request.
func (g *Guard) Rollback(ctx context.Context, operationID string) (Result, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.checkFence(ctx); err != nil {
		return Result{}, err
	}
	in, err := g.readIntent(operationID)
	if err != nil {
		return Result{}, err
	}
	if in.Kind != "archive" || in.Before == nil || in.Target == nil {
		return Result{}, fmt.Errorf("only a recorded archive has a terminal-facts rollback")
	}
	current, err := g.db.MaintenanceSnapshot(ctx, in.Before.ID)
	if err != nil {
		return Result{}, err
	}
	name := "operation-" + operationID + ".rollback-intent"
	var reversal intent
	err = g.journal.read(name, &reversal)
	if errors.Is(err, os.ErrNotExist) {
		if !matchesTransition(current, *in.Before, *in.Target, sqlitestore.MaintenanceRevisionDelta) {
			return Result{}, sqlitestore.ErrMaintenanceConflict
		}
		target := in.Before.State
		reversal = intent{Format: Format, OperationID: operationID, Kind: "rollback", PlanID: in.PlanID, RequestHash: g.requestHash, SchemaSHA256: g.request.SchemaSHA256, At: g.now().UTC(), Before: &current, Target: &target}
		if _, err := g.journal.write(name, reversal); err != nil {
			return Result{}, err
		}
	} else if err != nil {
		return Result{}, err
	}
	if err := g.validateRollbackIntent(reversal, in); err != nil {
		return Result{}, err
	}
	if matchesTransition(current, *in.Before, in.Before.State, 2*sqlitestore.MaintenanceRevisionDelta) {
		return g.recordResult(Result{OperationID: operationID, Phase: "ROLLED_BACK", Session: &current})
	}
	if !sameSnapshot(current, *reversal.Before) {
		return Result{}, sqlitestore.ErrMaintenanceConflict
	}
	after, err := g.db.CompareAndSwapMaintenanceArchive(ctx, current, *reversal.Target, g.request.ExcludedSessions...)
	if err != nil {
		return Result{}, err
	}
	return g.recordResult(Result{OperationID: operationID, Phase: "ROLLED_BACK", Session: &after})
}

func (g *Guard) validateRollbackIntent(reversal, original intent) error {
	if reversal.Format != Format || reversal.Kind != "rollback" || reversal.OperationID != original.OperationID || reversal.PlanID != original.PlanID || reversal.RequestHash != g.requestHash || reversal.SchemaSHA256 != g.request.SchemaSHA256 || reversal.Before == nil || reversal.Target == nil || reversal.Queue != nil || reversal.ExternalProof != nil || reversal.At.IsZero() || reversal.At.Before(original.At) || !sameState(*reversal.Target, original.Before.State) || !matchesTransition(*reversal.Before, *original.Before, *original.Target, sqlitestore.MaintenanceRevisionDelta) {
		return fmt.Errorf("rollback intent differs from the immutable original state")
	}
	return nil
}
