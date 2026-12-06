package campaign

import (
	"context"
	"sync"
	"time"
)

type exitedControllerRecoverer interface {
	RecoverExitedController(context.Context, Binding) error
}

type controllerRecovery struct {
	cancel context.CancelFunc
}

func (s *Service) cancelControllerRecoveryLocked() {
	if s.recovery != nil {
		s.recovery.cancel()
		s.recovery = nil
	}
}

func (s *Service) startControllerRecoveryLocked() {
	runtime, ok := s.runtime.(exitedControllerRecoverer)
	if !ok {
		return
	}
	s.recoveryErrors = nil
	var bindings []Binding
	for _, worker := range s.status.Workers {
		issue, found := findIssue(s.status.Issues, worker.IssueID)
		if !found || worker.State == Finished || (issue.State != Queued && issue.State != Active) || !s.dependenciesAccepted(issue) {
			continue
		}
		binding := worker.Binding
		binding.DispatchToken = worker.DispatchToken
		bindings = append(bindings, binding)
	}
	if len(bindings) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(s.lifetime, 2*time.Minute)
	recovery := &controllerRecovery{cancel: cancel}
	s.recovery = recovery
	go s.recoverControllers(ctx, recovery, runtime, bindings)
}

func (s *Service) recoverControllers(ctx context.Context, recovery *controllerRecovery, runtime exitedControllerRecoverer, bindings []Binding) {
	defer recovery.cancel()
	jobs := make(chan Binding, len(bindings))
	for _, binding := range bindings {
		jobs <- binding
	}
	close(jobs)
	errorsByWorker := make(map[string]error)
	var errorsMu sync.Mutex
	var group sync.WaitGroup
	for range min(len(bindings), 4) {
		group.Go(func() {
			for binding := range jobs {
				attempt, cancel := context.WithTimeout(ctx, 25*time.Second)
				err := attempt.Err()
				if err == nil {
					err = runtime.RecoverExitedController(attempt, binding)
				}
				cancel()
				if err != nil {
					errorsMu.Lock()
					errorsByWorker[binding.WorkerID] = err
					errorsMu.Unlock()
				}
			}
		})
	}
	group.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recovery == recovery {
		s.recovery = nil
		s.recoveryErrors = errorsByWorker
	}
}
