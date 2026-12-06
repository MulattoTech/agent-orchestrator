package chat

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type nativeGoalSessionReader struct{ record domain.SessionRecord }

func (r nativeGoalSessionReader) GetSession(context.Context, domain.SessionID) (domain.SessionRecord, bool, error) {
	return r.record, true, nil
}

type nativeGoalFakeConversation struct {
	ports.ChatConversation
	threadID string
	mu       sync.Mutex
	goal     *ports.NativeGoal
	sets     int
	setErr   error
}

func (c *nativeGoalFakeConversation) ProviderConversationID() string { return c.threadID }
func (c *nativeGoalFakeConversation) GetNativeGoal(_ context.Context, threadID string) (*ports.NativeGoal, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if threadID != c.threadID {
		return nil, errors.New("wrong thread")
	}
	if c.goal == nil {
		return nil, nil
	}
	copy := *c.goal
	return &copy, nil
}
func (c *nativeGoalFakeConversation) SetNativeGoal(_ context.Context, threadID, objective, status string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sets++
	if threadID != c.threadID {
		return errors.New("wrong thread")
	}
	// Simulate an ambiguous transport failure: the provider committed the write
	// even though the caller did not receive its acknowledgement.
	c.goal = &ports.NativeGoal{ThreadID: threadID, Objective: objective, Status: status}
	return c.setErr
}

func newNativeGoalService(c *nativeGoalFakeConversation) *Service {
	id := domain.SessionID("worker-1")
	svc := New(Options{Sessions: nativeGoalSessionReader{record: domain.SessionRecord{
		ID: id, Harness: domain.HarnessCodex, Mode: domain.SessionModeChat,
	}}})
	ctrl := &Controller{
		sessionID: id, harness: domain.HarnessCodex, conv: c,
		conversation: domain.ConversationRecord{ID: "conversation-1", Scope: domain.ConversationScopeSession, SessionID: id},
	}
	svc.controllers[id] = ctrl
	svc.ownerControllers[domain.SessionConversationOwner(id)] = ctrl
	return svc
}

func TestNudgeNativeGoalCreatesPausedGoalAndRepeatedNudgeIsNoop(t *testing.T) {
	conv := &nativeGoalFakeConversation{threadID: "thread-1"}
	svc := newNativeGoalService(conv)
	first, err := svc.NudgeNativeGoal(context.Background(), "worker-1", "thread-1", "Implement issue #42", true)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Changed || first.Status != "paused" || first.Objective != "Implement issue #42" || first.ThreadID != "thread-1" {
		t.Fatalf("first result = %+v", first)
	}
	second, err := svc.NudgeNativeGoal(context.Background(), "worker-1", "thread-1", "different proposed goal", false)
	if err != nil {
		t.Fatal(err)
	}
	if second.Changed || second.Objective != first.Objective || second.Status != first.Status || conv.sets != 1 {
		t.Fatalf("second result = %+v; sets = %d", second, conv.sets)
	}
}

func TestNudgeNativeGoalCreatesActiveGoalWhenRequested(t *testing.T) {
	conv := &nativeGoalFakeConversation{threadID: "thread-1"}
	result, err := newNativeGoalService(conv).NudgeNativeGoal(context.Background(), "worker-1", "thread-1", "Run assigned task", false)
	if err != nil || !result.Changed || result.Status != "active" {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
}

func TestNudgeNativeGoalPreservesExistingStatuses(t *testing.T) {
	for _, status := range []string{"active", "paused", "blocked", "usageLimited", "budgetLimited", "complete"} {
		t.Run(status, func(t *testing.T) {
			conv := &nativeGoalFakeConversation{threadID: "thread-1", goal: &ports.NativeGoal{
				ThreadID: "thread-1", Objective: "owner-authored", Status: status,
			}}
			result, err := newNativeGoalService(conv).NudgeNativeGoal(context.Background(), "worker-1", "thread-1", "replacement", false)
			if err != nil || result.Changed || result.Objective != "owner-authored" || result.Status != status || conv.sets != 0 {
				t.Fatalf("result = %+v, err = %v, sets = %d", result, err, conv.sets)
			}
		})
	}
}

func TestNudgeNativeGoalRefusesMismatchedThread(t *testing.T) {
	conv := &nativeGoalFakeConversation{threadID: "thread-1"}
	if _, err := newNativeGoalService(conv).NudgeNativeGoal(context.Background(), "worker-1", "other-thread", "goal", true); !errors.Is(err, ErrNativeGoalUnavailable) {
		t.Fatalf("error = %v, want ErrNativeGoalUnavailable", err)
	}
	if conv.sets != 0 {
		t.Fatalf("sets = %d, want 0", conv.sets)
	}
}

func TestNudgeNativeGoalDoesNotRetryAmbiguousWrite(t *testing.T) {
	writeErr := errors.New("connection lost after provider commit")
	conv := &nativeGoalFakeConversation{threadID: "thread-1", setErr: writeErr}
	svc := newNativeGoalService(conv)
	if _, err := svc.NudgeNativeGoal(context.Background(), "worker-1", "thread-1", "goal", true); !errors.Is(err, writeErr) {
		t.Fatalf("first error = %v", err)
	}
	conv.setErr = nil
	result, err := svc.NudgeNativeGoal(context.Background(), "worker-1", "thread-1", "replacement", false)
	if err != nil || result.Changed || result.Objective != "goal" || result.Status != "paused" || conv.sets != 1 {
		t.Fatalf("result = %+v, err = %v, sets = %d", result, err, conv.sets)
	}
}

func TestNudgeNativeGoalSerializesConcurrentCalls(t *testing.T) {
	conv := &nativeGoalFakeConversation{threadID: "thread-1"}
	svc := newNativeGoalService(conv)
	const callers = 8
	var wg sync.WaitGroup
	results := make(chan ports.NativeGoalNudgeResult, callers)
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := svc.NudgeNativeGoal(context.Background(), "worker-1", "thread-1", "one goal", true)
			results <- result
			errs <- err
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	changed := 0
	for result := range results {
		if result.Changed {
			changed++
		}
	}
	if conv.sets != 1 || changed != 1 {
		t.Fatalf("sets = %d, changed results = %d; want 1 each", conv.sets, changed)
	}
}
