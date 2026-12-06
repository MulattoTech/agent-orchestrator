package daemon

import (
	"errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/campaign"
	"testing"
)

func TestMjobsFleetSendRefusalClassification(t *testing.T) {
	for _, code := range []string{"SESSION_COMPOSER_BUSY", "SESSION_AWAITING_DECISION", "SESSION_STARTUP_PENDING"} {
		if !errors.Is(classifyFleetSendError(apierr.Conflict(code, "held", nil)), campaign.ErrFleetNotDelivered) {
			t.Fatal(code)
		}
	}
	for _, code := range []string{"SESSION_DELIVERY_UNCONFIRMED", "UNRELATED"} {
		if errors.Is(classifyFleetSendError(apierr.Conflict(code, "unknown", nil)), campaign.ErrFleetNotDelivered) {
			t.Fatal("ambiguous send misclassified", code)
		}
	}
}
