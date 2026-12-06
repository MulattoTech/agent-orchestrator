package agentaccounts

import (
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"testing"
)

func TestDeviceCodexMeteredClassification(t *testing.T) {
	a := domain.AgentAccount{Provider: domain.AgentAccountProviderCodex}
	if !deviceCodexMetered(a, domain.AgentAccountIdentityCheck{LoggedIn: true}) {
		t.Fatal("metered device misclassified")
	}
	if deviceCodexMetered(a, domain.AgentAccountIdentityCheck{LoggedIn: true, SignedIn: true}) || deviceCodexMetered(a, domain.AgentAccountIdentityCheck{}) {
		t.Fatal("subscription or unknown classified as metered")
	}
	a.Home = "saved-account"
	if deviceCodexMetered(a, domain.AgentAccountIdentityCheck{LoggedIn: true}) {
		t.Fatal("saved account incorrectly inferred")
	}
}
