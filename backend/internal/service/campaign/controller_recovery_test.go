package campaign

import (
	"context"
	"testing"
	"time"
)

type recoveringRuntime struct {
	*fakeRuntime
	started   chan Binding
	release   chan struct{}
	cancelled chan struct{}
}

func (r *recoveringRuntime) RecoverExitedController(ctx context.Context, binding Binding) error {
	r.started <- binding
	select {
	case <-ctx.Done():
		r.cancelled <- struct{}{}
		return ctx.Err()
	case <-r.release:
		return nil
	}
}

func TestExplicitControllerRecoveryPreservesBindingsAndFencesDispatch(t *testing.T) {
	dir, plan := fixture(t, 4)
	runtime := &recoveringRuntime{&fakeRuntime{}, make(chan Binding, 4), make(chan struct{}), make(chan struct{}, 4)}
	ctx := t.Context()
	svc, err := NewWithLifecycle(ctx, dir, runtime)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case binding := <-runtime.started:
		t.Fatalf("startup attempted recovery: %+v", binding)
	default:
	}
	startRecovery := func(action string) map[string]Binding {
		t.Helper()
		previousDispatches := len(runtime.dispatches)
		if _, err := svc.Action(ctx, plan.ProjectID, action, 0); err != nil {
			t.Fatal(err)
		}
		seen := make(map[string]Binding)
		for range plan.Workers {
			select {
			case binding := <-runtime.started:
				seen[binding.WorkerID] = binding
			case <-time.After(2 * time.Second):
				t.Fatal("timed out awaiting a bound recovery attempt")
			}
		}
		for _, worker := range plan.Workers {
			binding := seen[worker.WorkerID]
			if binding.SessionID != worker.SessionID || binding.ThreadID != worker.ThreadID || binding.IssueID != worker.IssueID {
				t.Fatalf("recovery changed assignment: %+v", binding)
			}
		}
		if _, err := svc.Tick(ctx); err != nil || len(runtime.dispatches) != previousDispatches {
			t.Fatalf("dispatch was not held during recovery: %v, %d", err, len(runtime.dispatches))
		}
		return seen
	}
	startRecovery("START")
	if _, err := svc.Action(ctx, plan.ProjectID, "PAUSE", 0); err != nil {
		t.Fatal(err)
	}
	for range plan.Workers {
		select {
		case <-runtime.cancelled:
		case <-time.After(2 * time.Second):
			t.Fatal("pause failed to cancel recovery")
		}
	}
	if _, err := svc.Tick(ctx); err != nil || len(runtime.dispatches) != 0 {
		t.Fatalf("dispatch was not held on pause: %v, %d", err, len(runtime.dispatches))
	}
	startRecovery("RESUME")
	close(runtime.release)
	deadline := time.Now().Add(2 * time.Second)
	for len(runtime.dispatches) < len(plan.Workers) && time.Now().Before(deadline) {
		if _, err := svc.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := svc.Tick(ctx); err != nil || len(runtime.dispatches) != len(plan.Workers) {
		t.Fatalf("expected a single quartet of dispatches: %v, %d", err, len(runtime.dispatches))
	}
	if _, err := svc.Action(ctx, plan.ProjectID, "PAUSE", 0); err != nil {
		t.Fatal(err)
	}
	runtime.release = make(chan struct{})
	bindings := startRecovery("RESUME")
	for _, request := range runtime.dispatches {
		if bindings[request.WorkerID].DispatchToken != request.Token {
			t.Fatalf("recovery lost the original dispatch token for %s", request.WorkerID)
		}
	}
	close(runtime.release)
	deadline = time.Now().Add(2 * time.Second)
	for {
		svc.mu.Lock()
		recovering := svc.recovery != nil
		svc.mu.Unlock()
		if !recovering {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the existing token recovery")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := svc.Tick(ctx); err != nil || len(runtime.dispatches) != len(plan.Workers) {
		t.Fatalf("resuming observed work repeated a dispatch: %v, %d", err, len(runtime.dispatches))
	}
}
