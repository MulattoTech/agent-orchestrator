package sessionarchive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	sqlitestore "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

// The only cancellation authorized for this maintenance release. General queue
// admission/cleanup is intentionally absent. The original text is not embedded
// in the source or receipt; its exact bytes are checked inside the transaction.
const duplicateSession domain.SessionID = "mjobs-74"
const duplicateTurn = "77e8a747-c9b3-4139-a4dd-0fded00c255f"
const duplicateConversation = "4ce6661d-5a0a-4139-8e5b-558e092f99e1"
const duplicateMessage = "0f7c0cb1-be08-4166-b23f-b4f0ba48f3a1"
const duplicateRequestHash = "66f1ffa178b8f8836fefe773960a3b11ba64203953c3a66b724d044976477f9a"
const externalReviewCommit = "60c0c066302cedff4e1109b18e4e9969527d979a"

type DuplicateProof struct {
	Format             string           `json:"format"`
	SessionID          domain.SessionID `json:"sessionId"`
	TurnID             string           `json:"turnId"`
	RequestSHA256      string           `json:"requestSha256"`
	Disposition        string           `json:"disposition"`
	AgentTurnCompleted bool             `json:"agentTurnCompleted"`
	ReviewCommit       string           `json:"reviewCommit"`
	ReviewIDs          []int64          `json:"reviewIds"`
	AcceptedMain       string           `json:"acceptedMain"`
	ExternalReviews    EvidenceFile     `json:"externalReviews"`
}

type QueuePlan struct {
	Format      string                               `json:"format"`
	ID          string                               `json:"id"`
	GuardID     string                               `json:"guardId"`
	RequestHash string                               `json:"requestHash"`
	CreatedAt   time.Time                            `json:"createdAt"`
	Expected    sqlitestore.MaintenanceQueueSnapshot `json:"expected"`
	Proof       EvidenceFile                         `json:"proof"`
}

func (g *Guard) validateQueueIntent(in intent) error {
	if !sha256Pattern.MatchString(in.PlanID) || in.Queue == nil || in.ExternalProof == nil || in.Before != nil || in.Target != nil {
		return fmt.Errorf("invalid exact-duplicate intent shape")
	}
	var plan QueuePlan
	if err := g.journal.read("queue-plan-"+in.PlanID, &plan); err != nil {
		return err
	}
	claimed := plan.ID
	plan.ID = ""
	digest, err := sqlitestore.MaintenanceDigest(plan)
	plan.ID = claimed
	if err != nil || claimed != in.PlanID || digest != in.PlanID || plan.Format != Format || plan.GuardID == "" || plan.RequestHash != g.requestHash || !sameQueue(plan.Expected, *in.Queue) || plan.Proof != *in.ExternalProof || in.At.Before(plan.CreatedAt) {
		return fmt.Errorf("duplicate intent differs from its immutable reviewed plan")
	}
	return nil
}

func decodeFile(path string, out any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (8<<20)+1))
	if err != nil {
		return err
	}
	if len(data) > 8<<20 {
		return fmt.Errorf("proof exceeds the size limit")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return fmt.Errorf("unexpected trailing JSON")
	}
	return nil
}

func (g *Guard) validateDuplicateProof(ctx context.Context, ref EvidenceFile) error {
	if len(g.request.ExcludedSessions) != 0 {
		return fmt.Errorf("primary-only duplicate cancellation is not available for mixed-project archives")
	}
	if err := verifyEvidence(ctx, ref, "external-review-duplicate"); err != nil {
		return err
	}
	var proof DuplicateProof
	if err := decodeFile(ref.Path, &proof); err != nil {
		return err
	}
	scope, ok := g.scope[duplicateSession]
	if !ok || scope.Disposition != "accepted-main" || !commitPattern.MatchString(scope.AcceptedMain) || proof.AcceptedMain != scope.AcceptedMain {
		return fmt.Errorf("duplicate task has no accepted-main representation")
	}
	if err := verifyEvidence(ctx, scope.Representation, "accepted-main-representation"); err != nil {
		return err
	}
	ids := append([]int64(nil), proof.ReviewIDs...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if proof.Format != Format || proof.SessionID != duplicateSession || proof.TurnID != duplicateTurn || proof.RequestSHA256 != duplicateRequestHash || proof.Disposition != "cancel-unstarted-duplicate" || proof.AgentTurnCompleted || proof.ReviewCommit != externalReviewCommit || len(ids) != 2 || ids[0] != 6213227211 || ids[1] != 6213230451 {
		return fmt.Errorf("external review proof is not the exact authorized duplicate disposition")
	}
	return verifyEvidence(ctx, proof.ExternalReviews, "external-reviews")
}

func (g *Guard) PlanDuplicate(ctx context.Context, proof EvidenceFile) (QueuePlan, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.checkFence(ctx); err != nil {
		return QueuePlan{}, err
	}
	if err := g.validateDuplicateProof(ctx, proof); err != nil {
		return QueuePlan{}, err
	}
	current, err := g.db.MaintenanceQueuedTurn(ctx, duplicateTurn)
	if err != nil {
		return QueuePlan{}, err
	}
	if current.ProjectID != g.request.ProjectID || current.SessionID != duplicateSession || current.ConversationID != duplicateConversation || current.MessageID != duplicateMessage || current.RequestHash != duplicateRequestHash || current.MessageRevision != 0 || current.State != "queued" || !current.Undispatched || current.CompletedAt != nil {
		return QueuePlan{}, fmt.Errorf("queued request no longer matches the exact unstarted duplicate")
	}
	plan := QueuePlan{Format: Format, GuardID: g.id, RequestHash: g.requestHash, CreatedAt: g.now().UTC(), Expected: current, Proof: proof}
	plan.ID, err = sqlitestore.MaintenanceDigest(plan)
	if err != nil {
		return QueuePlan{}, err
	}
	if _, err := g.journal.write("queue-plan-"+plan.ID, plan); err != nil {
		return QueuePlan{}, err
	}
	return plan, nil
}

func (g *Guard) CancelDuplicate(ctx context.Context, planID, operationID string) (Result, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.checkFence(ctx); err != nil {
		return Result{}, err
	}
	if !sha256Pattern.MatchString(planID) || !operationPattern.MatchString(operationID) {
		return Result{}, fmt.Errorf("invalid explicit plan/operation identity")
	}
	var plan QueuePlan
	if err := g.journal.read("queue-plan-"+planID, &plan); err != nil {
		return Result{}, err
	}
	plan.ID = ""
	digest, err := sqlitestore.MaintenanceDigest(plan)
	plan.ID = planID
	if err != nil || digest != planID || plan.Format != Format || plan.GuardID != g.id || plan.RequestHash != g.requestHash || plan.Expected.TurnID != duplicateTurn || plan.Expected.RequestHash != duplicateRequestHash {
		return Result{}, fmt.Errorf("queue plan integrity or guard identity changed")
	}
	if err := g.validateDuplicateProof(ctx, plan.Proof); err != nil {
		return Result{}, err
	}
	in, err := g.readIntent(operationID)
	if errors.Is(err, os.ErrNotExist) {
		in = intent{Format: Format, OperationID: operationID, Kind: "cancel-exact-duplicate", PlanID: planID, RequestHash: g.requestHash, SchemaSHA256: g.request.SchemaSHA256, At: g.now().UTC(), Queue: &plan.Expected, ExternalProof: &plan.Proof}
		if _, err := g.journal.write("operation-"+operationID+".intent", in); err != nil {
			return Result{}, err
		}
	} else if err != nil {
		return Result{}, err
	}
	if in.Kind != "cancel-exact-duplicate" || in.PlanID != planID || in.Queue == nil || in.ExternalProof == nil || !sameQueue(*in.Queue, plan.Expected) || *in.ExternalProof != plan.Proof {
		return Result{}, fmt.Errorf("operation ID is bound to a different action")
	}
	current, err := g.db.MaintenanceQueuedTurn(ctx, duplicateTurn)
	if err != nil {
		return Result{}, err
	}
	if matchesCancellation(current, *in.Queue, in.At) {
		return g.recordResult(Result{OperationID: operationID, Phase: "DUPLICATE_CANCELLED_NOT_COMPLETED", Queue: &current})
	}
	if !sameQueue(current, *in.Queue) {
		return Result{}, sqlitestore.ErrMaintenanceConflict
	}
	after, err := g.db.ReconcileMaintenanceQueuedTurn(ctx, *in.Queue, in.At)
	if err != nil {
		return Result{}, err
	}
	return g.recordResult(Result{OperationID: operationID, Phase: "DUPLICATE_CANCELLED_NOT_COMPLETED", Queue: &after})
}

func sameQueue(a, b sqlitestore.MaintenanceQueueSnapshot) bool {
	x, err := sqlitestore.MaintenanceDigest(a)
	if err != nil {
		return false
	}
	y, err := sqlitestore.MaintenanceDigest(b)
	return err == nil && x == y
}

func matchesCancellation(current, before sqlitestore.MaintenanceQueueSnapshot, at time.Time) bool {
	if current.State != "cancelled" || current.CompletedAt == nil || !current.CompletedAt.Equal(at) {
		return false
	}
	current.State, current.CompletedAt, current.TurnRecordHash = before.State, before.CompletedAt, before.TurnRecordHash
	return sameQueue(current, before)
}

func (g *Guard) verifyQueue(ctx context.Context, in intent) (Result, error) {
	if in.Queue == nil || in.ExternalProof == nil || in.Queue.TurnID != duplicateTurn || in.Queue.RequestHash != duplicateRequestHash {
		return Result{}, fmt.Errorf("invalid exact-duplicate intent")
	}
	if err := g.validateDuplicateProof(ctx, *in.ExternalProof); err != nil {
		return Result{}, err
	}
	current, err := g.db.MaintenanceQueuedTurn(ctx, in.Queue.TurnID)
	if err != nil {
		return Result{}, err
	}
	if matchesCancellation(current, *in.Queue, in.At) {
		return g.recordResult(Result{OperationID: in.OperationID, Phase: "DUPLICATE_CANCELLED_NOT_COMPLETED", Queue: &current})
	}
	if sameQueue(current, *in.Queue) {
		return Result{OperationID: in.OperationID, Phase: "PREPARED_NOT_APPLIED", ObservedAt: g.now().UTC(), Queue: &current, Receipt: g.journal.path("operation-" + in.OperationID + ".intent")}, nil
	}
	return Result{}, sqlitestore.ErrMaintenanceConflict
}
