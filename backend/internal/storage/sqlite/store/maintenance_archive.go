package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"reflect"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

var ErrMaintenanceConflict = errors.New("maintenance state differs from the reviewed snapshot")

// The pinned primary schema records one revision for the terminal CAS and one
// for the timestamp finalization after its native retention trigger. Both revisions and the terminal update
// CDC event remain as legitimate audit history after rollback.
const MaintenanceRevisionDelta int64 = 2

// MaintenanceState contains only terminal facts. No prompt, native identity,
// launch setting, goal, workspace, or conversation content is writable here.
type MaintenanceState struct {
	Terminated   bool                 `json:"terminated"`
	Activity     domain.ActivityState `json:"activity"`
	ActivityAt   time.Time            `json:"activityAt"`
	TerminatedAt *time.Time           `json:"terminatedAt,omitempty"`
	UpdatedAt    time.Time            `json:"updatedAt"`
}

type MaintenancePendingTurn struct {
	ID             string           `json:"id"`
	ConversationID string           `json:"conversationId"`
	State          domain.TurnState `json:"state"`
	RecordHash     string           `json:"recordHash"`
}

// MaintenanceSnapshot hashes the raw generated row, not a normalized domain
// projection. Sensitive prompt/checkpoint data does not enter the receipt.
type MaintenanceSnapshot struct {
	ID              domain.SessionID         `json:"id"`
	ProjectID       domain.ProjectID         `json:"projectId"`
	Revision        int64                    `json:"revision"`
	State           MaintenanceState         `json:"state"`
	RuntimeLaunchID string                   `json:"runtimeLaunchId"`
	NativeID        string                   `json:"nativeId"`
	WorkspacePath   string                   `json:"workspacePath"`
	RecordHash      string                   `json:"recordHash"`
	PreservedHash   string                   `json:"preservedHash"`
	Holds           []string                 `json:"holds"`
	PendingTurns    []MaintenancePendingTurn `json:"pendingTurns"`
}

func MaintenanceDigest(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

// Generated raw rows contain structs, scalars and pointers, with no maps. The
// deterministic encoding below retains exact string bytes (including legacy
// invalid UTF-8) and has no process-global type registry or map iteration order.
// It is a digest format, never an exported serialization of private row data.
func maintenanceRawDigest(row any) (string, error) {
	h := sha256.New()
	_, _ = h.Write([]byte("ao-maintenance-raw-row/v1\n"))
	if err := writeMaintenanceValue(h, reflect.ValueOf(row)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeMaintenanceUint(h hash.Hash, value uint64) {
	var data [8]byte
	binary.BigEndian.PutUint64(data[:], value)
	_, _ = h.Write(data[:])
}

func writeMaintenanceString(h hash.Hash, value string) {
	_, _ = h.Write([]byte{'s'})
	writeMaintenanceUint(h, uint64(len(value)))
	_, _ = h.Write([]byte(value))
}

func writeMaintenanceValue(h hash.Hash, value reflect.Value) error {
	if !value.IsValid() {
		_, _ = h.Write([]byte{'0'})
		return nil
	}
	if value.Type() == reflect.TypeFor[time.Time]() {
		at := value.Interface().(time.Time).UTC()
		_, _ = h.Write([]byte{'t'})
		writeMaintenanceUint(h, uint64(at.Unix()))
		writeMaintenanceUint(h, uint64(at.Nanosecond()))
		return nil
	}
	switch value.Kind() {
	case reflect.Pointer:
		_, _ = h.Write([]byte{'p'})
		if value.IsNil() {
			_, _ = h.Write([]byte{'0'})
			return nil
		}
		_, _ = h.Write([]byte{'1'})
		return writeMaintenanceValue(h, value.Elem())
	case reflect.String:
		writeMaintenanceString(h, value.String())
	case reflect.Bool:
		if value.Bool() {
			_, _ = h.Write([]byte{'b', '1'})
		} else {
			_, _ = h.Write([]byte{'b', '0'})
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		_, _ = h.Write([]byte{'i'})
		writeMaintenanceUint(h, uint64(value.Int()))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		_, _ = h.Write([]byte{'u'})
		writeMaintenanceUint(h, value.Uint())
	case reflect.Struct:
		_, _ = h.Write([]byte{'r'})
		typ := value.Type()
		writeMaintenanceString(h, typ.PkgPath()+"."+typ.Name())
		writeMaintenanceUint(h, uint64(value.NumField()))
		for i := 0; i < value.NumField(); i++ {
			field := typ.Field(i)
			if field.PkgPath != "" {
				return fmt.Errorf("unsupported private raw-row field")
			}
			writeMaintenanceString(h, field.Name)
			if err := writeMaintenanceValue(h, value.Field(i)); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported raw-row value kind %s", value.Kind())
	}
	return nil
}

func (s *Store) MaintenanceSnapshot(ctx context.Context, id domain.SessionID) (MaintenanceSnapshot, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var out MaintenanceSnapshot
	err := s.inTx(ctx, "read maintenance snapshot", func(q *gen.Queries) error {
		var err error
		out, err = maintenanceSnapshot(ctx, q, id)
		return err
	})
	return out, err
}

func maintenanceSnapshot(ctx context.Context, q *gen.Queries, id domain.SessionID) (MaintenanceSnapshot, error) {
	row, err := q.GetMaintenanceSession(ctx, id)
	if err != nil {
		return MaintenanceSnapshot{}, err
	}
	out := MaintenanceSnapshot{
		ID: row.ID, Revision: row.Revision,
		State: MaintenanceState{Terminated: row.IsTerminated, Activity: row.ActivityState,
			ActivityAt: row.ActivityLastAt, UpdatedAt: row.UpdatedAt},
		RuntimeLaunchID: row.RuntimeLaunchID, NativeID: row.AgentSessionID,
		WorkspacePath: row.WorkspacePath, Holds: []string{}, PendingTurns: []MaintenancePendingTurn{},
	}
	if row.ProjectID != nil {
		out.ProjectID = *row.ProjectID
	}
	if row.TerminatedAt.Valid {
		at := row.TerminatedAt.Time
		out.State.TerminatedAt = &at
	}
	out.RecordHash, err = maintenanceRawDigest(row)
	if err != nil {
		return out, err
	}
	// These are the only columns the explicit CAS and existing revision
	// bookkeeping may change. Keep every other raw column in this digest.
	row.IsTerminated = false
	row.ActivityState = ""
	row.ActivityLastAt = time.Time{}
	row.TerminatedAt = sql.NullTime{}
	row.UpdatedAt = time.Time{}
	row.Revision = 0
	out.PreservedHash, err = maintenanceRawDigest(row)
	if err != nil {
		return out, err
	}
	if out.ProjectID == "" {
		out.Holds = append(out.Holds, "standalone session is outside this capability")
	}
	if row.MovedTo != "" || row.MoveStarted != "" {
		out.Holds = append(out.Holds, "session has cloud-move state")
	}
	worktrees, err := q.ListSessionWorktrees(ctx, id)
	if err != nil {
		return out, err
	}
	if len(worktrees) != 0 {
		out.Holds = append(out.Holds, "session worktree/restore rows are retained and require separate review")
	}
	cleanup, err := q.GetSessionCleanupFacts(ctx, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	if err == nil && cleanup.WorkspaceDisposition == "pending" {
		out.Holds = append(out.Holds, "accepted workspace cleanup remains pending")
	}
	if _, err := q.GetActiveSessionInterfaceTransition(ctx, id); err == nil {
		out.Holds = append(out.Holds, "active interface transition")
	} else if !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	if transition, err := q.GetLatestSessionInterfaceTransition(ctx, id); err == nil {
		if transition.Phase == "recovery_required" {
			out.Holds = append(out.Holds, "interface transition requires recovery")
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	turns, err := q.ListMaintenancePendingTurns(ctx, id)
	if err != nil {
		return out, err
	}
	for _, turn := range turns {
		digest, err := maintenanceRawDigest(turn)
		if err != nil {
			return out, err
		}
		out.PendingTurns = append(out.PendingTurns, MaintenancePendingTurn{
			ID: turn.ID, ConversationID: turn.ConversationID, State: turn.State, RecordHash: digest,
		})
	}
	return out, nil
}

func (s *Store) MaintenanceSessionIDs(ctx context.Context) ([]domain.SessionID, error) {
	return s.qr.ListMaintenanceSessionIDs(ctx)
}

// MaintenanceForeignSession is a reviewed foreign-session identity and digest.
// It is never eligible for a write through the target project's transaction.
type MaintenanceForeignSession struct {
	ID             domain.SessionID `json:"id"`
	ProjectID      domain.ProjectID `json:"projectId"`
	SnapshotSHA256 string           `json:"snapshotSha256"`
}

func verifyMaintenanceForeignSessions(ctx context.Context, q *gen.Queries, target MaintenanceSnapshot, foreign []MaintenanceForeignSession) error {
	seen := map[domain.SessionID]bool{}
	for _, excluded := range foreign {
		if excluded.ID == "" || excluded.ID == target.ID || excluded.ProjectID == "" || excluded.ProjectID == target.ProjectID || seen[excluded.ID] {
			return ErrMaintenanceConflict
		}
		seen[excluded.ID] = true
		snapshot, err := maintenanceSnapshot(ctx, q, excluded.ID)
		if err != nil {
			return err
		}
		digest, err := MaintenanceDigest(snapshot)
		if err != nil || snapshot.State.Terminated || snapshot.ProjectID != excluded.ProjectID || digest != excluded.SnapshotSHA256 {
			return ErrMaintenanceConflict
		}
	}
	return nil
}

// CompareAndSwapMaintenanceArchive verifies both the reviewed raw row and
// eligibility inside the write transaction. It never retries against a newer
// revision and never rewrites unrelated columns through UpdateSession.
func (s *Store) CompareAndSwapMaintenanceArchive(ctx context.Context, expected MaintenanceSnapshot, target MaintenanceState, foreign ...MaintenanceForeignSession) (MaintenanceSnapshot, error) {
	if target.Terminated == expected.State.Terminated || target.ActivityAt.IsZero() || target.UpdatedAt.IsZero() {
		return MaintenanceSnapshot{}, fmt.Errorf("invalid maintenance terminal transition")
	}
	if target.Terminated && (target.Activity != domain.ActivityExited || target.TerminatedAt == nil) {
		return MaintenanceSnapshot{}, fmt.Errorf("archive must record exited terminal intent")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var out MaintenanceSnapshot
	err := s.inTx(ctx, "maintenance archive CAS", func(q *gen.Queries) error {
		if err := verifyMaintenanceForeignSessions(ctx, q, expected, foreign); err != nil {
			return err
		}
		current, err := maintenanceSnapshot(ctx, q, expected.ID)
		if err != nil {
			return err
		}
		want, err := MaintenanceDigest(expected)
		if err != nil {
			return err
		}
		got, err := MaintenanceDigest(current)
		if err != nil {
			return err
		}
		if got != want || current.ProjectID != expected.ProjectID || len(current.Holds) != 0 || len(current.PendingTurns) != 0 {
			return ErrMaintenanceConflict
		}
		terminatedAt := sql.NullTime{}
		if target.TerminatedAt != nil {
			terminatedAt = sql.NullTime{Time: *target.TerminatedAt, Valid: true}
		}
		project := expected.ProjectID
		rows, err := q.CompareAndSwapMaintenanceSessionState(ctx, gen.CompareAndSwapMaintenanceSessionStateParams{
			ID: expected.ID, ProjectID: &project, ExpectedRevision: expected.Revision,
			ExpectedIsTerminated: expected.State.Terminated, ExpectedRuntimeLaunchID: expected.RuntimeLaunchID,
			IsTerminated: target.Terminated, ActivityState: target.Activity,
			ActivityLastAt: target.ActivityAt, UpdatedAt: target.UpdatedAt,
		})
		if err != nil {
			return err
		}
		if rows != 1 {
			return ErrMaintenanceConflict
		}
		out, err = maintenanceSnapshot(ctx, q, expected.ID)
		if err != nil {
			return err
		}
		if out.PreservedHash != expected.PreservedHash || out.Revision != expected.Revision+1 {
			return fmt.Errorf("native terminal trigger changed unexpected columns or revisions; transaction rolled back")
		}
		rows, err = q.FinalizeMaintenanceTerminatedAt(ctx, gen.FinalizeMaintenanceTerminatedAtParams{
			ID: expected.ID, ProjectID: &project, ExpectedRevision: out.Revision,
			ExpectedIsTerminated: target.Terminated, ExpectedRuntimeLaunchID: expected.RuntimeLaunchID,
			TerminatedAt: terminatedAt,
		})
		if err != nil {
			return err
		}
		if rows != 1 {
			return ErrMaintenanceConflict
		}
		out, err = maintenanceSnapshot(ctx, q, expected.ID)
		if err != nil {
			return err
		}
		if out.PreservedHash != expected.PreservedHash || out.State.Terminated != target.Terminated ||
			out.State.Activity != target.Activity || !out.State.ActivityAt.Equal(target.ActivityAt) ||
			!out.State.UpdatedAt.Equal(target.UpdatedAt) || !sameMaintenanceTime(out.State.TerminatedAt, target.TerminatedAt) || out.Revision != expected.Revision+MaintenanceRevisionDelta {
			return fmt.Errorf("maintenance preservation check failed; transaction rolled back (preserved=%t, terminatedAt=%t, revisionDelta=%d)", out.PreservedHash == expected.PreservedHash, sameMaintenanceTime(out.State.TerminatedAt, target.TerminatedAt), out.Revision-expected.Revision)
		}
		return verifyMaintenanceForeignSessions(ctx, q, expected, foreign)
	})
	return out, err
}

func sameMaintenanceTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

type MaintenanceQueueSnapshot struct {
	SessionID         domain.SessionID `json:"sessionId"`
	ProjectID         domain.ProjectID `json:"projectId"`
	ConversationID    string           `json:"conversationId"`
	TurnID            string           `json:"turnId"`
	State             domain.TurnState `json:"state"`
	CompletedAt       *time.Time       `json:"completedAt,omitempty"`
	TurnRecordHash    string           `json:"turnRecordHash"`
	TurnPreservedHash string           `json:"turnPreservedHash"`
	MessageID         string           `json:"messageId"`
	MessageRevision   int64            `json:"messageRevision"`
	MessageHash       string           `json:"messageHash"`
	RequestHash       string           `json:"requestHash"`
	Undispatched      bool             `json:"undispatched"`
}

func (s *Store) MaintenanceQueuedTurn(ctx context.Context, id string) (MaintenanceQueueSnapshot, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var out MaintenanceQueueSnapshot
	err := s.inTx(ctx, "read maintenance queue", func(q *gen.Queries) error {
		var err error
		out, err = maintenanceQueuedTurn(ctx, q, id)
		return err
	})
	return out, err
}

func maintenanceQueuedTurn(ctx context.Context, q *gen.Queries, id string) (MaintenanceQueueSnapshot, error) {
	turn, err := q.SelectConversationTurnByID(ctx, id)
	if err != nil {
		return MaintenanceQueueSnapshot{}, err
	}
	session, err := q.GetSession(ctx, turn.HandledBySessionID)
	if err != nil {
		return MaintenanceQueueSnapshot{}, fmt.Errorf("queued turn has no scoped session: %w", err)
	}
	if session.ProjectID == nil {
		return MaintenanceQueueSnapshot{}, fmt.Errorf("queued turn session has no project")
	}
	messages, err := q.ListMaintenanceTurnMessages(ctx, gen.ListMaintenanceTurnMessagesParams{
		ConversationID: turn.ConversationID, TurnID: sql.NullString{String: id, Valid: true},
	})
	if err != nil {
		return MaintenanceQueueSnapshot{}, err
	}
	if len(messages) != 1 || messages[0].Role != "user" || messages[0].Origin != "human" {
		return MaintenanceQueueSnapshot{}, fmt.Errorf("queued request is ambiguous or is not one original human request")
	}
	message := messages[0]
	requestHash := sha256.Sum256([]byte(message.Text))
	out := MaintenanceQueueSnapshot{
		SessionID: session.ID, ProjectID: *session.ProjectID, ConversationID: turn.ConversationID,
		TurnID: turn.ID, State: turn.State, MessageID: message.ID, MessageRevision: message.Revision,
		RequestHash: hex.EncodeToString(requestHash[:]),
		Undispatched: turn.ProviderTurnID == "" && !turn.StartedAt.Valid && !turn.PromotionStartedAt.Valid &&
			!turn.PromotedToTurnID.Valid && !turn.HandledByReviewID.Valid,
	}
	if turn.CompletedAt.Valid {
		at := turn.CompletedAt.Time
		out.CompletedAt = &at
	}
	out.TurnRecordHash, err = maintenanceRawDigest(turn)
	if err != nil {
		return out, err
	}
	out.MessageHash, err = maintenanceRawDigest(message)
	if err != nil {
		return out, err
	}
	turn.State = ""
	turn.CompletedAt = sql.NullTime{}
	out.TurnPreservedHash, err = maintenanceRawDigest(turn)
	return out, err
}

// ReconcileMaintenanceQueuedTurn cancels exactly the reviewed undispatched
// request. The caller must first persist the external-review proof. The original
// request is retained; state is cancelled, never completed. It shares the same
// cancellation primitive as the existing user-facing CancelQueuedTurnByID API.
func (s *Store) ReconcileMaintenanceQueuedTurn(ctx context.Context, expected MaintenanceQueueSnapshot, at time.Time) (MaintenanceQueueSnapshot, error) {
	if expected.State != "queued" || !expected.Undispatched || at.IsZero() {
		return MaintenanceQueueSnapshot{}, ErrQueuedTurnNotAvailable
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var out MaintenanceQueueSnapshot
	err := s.inTx(ctx, "reconcile exact queued duplicate", func(q *gen.Queries) error {
		current, err := maintenanceQueuedTurn(ctx, q, expected.TurnID)
		if err != nil {
			return err
		}
		want, err := MaintenanceDigest(expected)
		if err != nil {
			return err
		}
		got, err := MaintenanceDigest(current)
		if err != nil {
			return err
		}
		if got != want || current.State != "queued" || !current.Undispatched {
			return ErrMaintenanceConflict
		}
		if err := cancelQueuedTurnByID(ctx, q, current.ConversationID, current.TurnID, at); err != nil {
			return err
		}
		out, err = maintenanceQueuedTurn(ctx, q, expected.TurnID)
		if err != nil {
			return err
		}
		if out.State != "cancelled" || out.MessageHash != expected.MessageHash ||
			out.TurnPreservedHash != expected.TurnPreservedHash || out.CompletedAt == nil || !out.CompletedAt.Equal(at) {
			return fmt.Errorf("queue cancellation preservation check failed; transaction rolled back")
		}
		return nil
	})
	return out, err
}
