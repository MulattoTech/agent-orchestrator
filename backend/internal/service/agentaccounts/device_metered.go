package agentaccounts

import "github.com/aoagents/agent-orchestrator/backend/internal/domain"

// The device account has no stored kind. Codex's native identity probe distinguishes
// a verified metered login from a ChatGPT subscription without importing credentials.
func deviceCodexMetered(a domain.AgentAccount, i domain.AgentAccountIdentityCheck) bool {
	return a.Device() && a.Provider == domain.AgentAccountProviderCodex && i.LoggedIn && !i.SignedIn
}
