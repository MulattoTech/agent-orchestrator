package chat

import (
	"context"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// ProviderWorkAdmission reserves a shared project slot until a provider call has
// returned. An admission refusal leaves the durable prompt in the queue.
type ProviderWorkAdmission func(context.Context, domain.SessionID) (func(), error)

// SetProviderWorkAdmission is startup-only: call before any controllers publish.
func (s *Service) SetProviderWorkAdmission(a ProviderWorkAdmission) { s.providerAdmission = a }

// HasPendingProviderWork includes accepted-but-not-yet-observed provider turns.
func (s *Service) HasPendingProviderWork(id domain.SessionID) bool {
	c, e := s.Controller(id)
	if e != nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pendingTurnID != "" || c.dispatchingTurnID != "" || c.compactionPending
}

// ProviderSwitchPolicy is checked before any handoff or interruption.
type ProviderSwitchPolicy func(context.Context, domain.SessionID, domain.ProviderSwitchRequest) error

func (s *Service) SetProviderSwitchPolicy(p ProviderSwitchPolicy) { s.providerSwitchPolicy = p }
