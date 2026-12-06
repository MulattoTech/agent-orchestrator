package campaign

import (
	"testing"
	"time"
)

func TestCampaignBoardAuditReadyRegressionAndMerge(t *testing.T) {
	b := BoardAudit{}
	now := time.Now()
	b.Observe(now, []BoardCard{{SessionID: "a", Column: "ready"}, {SessionID: "b", Column: "ready"}})
	b.Observe(now.Add(time.Minute), []BoardCard{{SessionID: "a", Column: "validating", Reason: "CI failing", PRs: []BoardPR{{Number: 1, CI: "failing"}}}, {SessionID: "b", Column: "archive", Reason: "Merged", PRs: []BoardPR{{Number: 2, Merged: true}}}})
	if len(b.Transitions) != 2 || b.Transitions[0].PRs[0].Merged || !b.Transitions[1].PRs[0].Merged {
		t.Fatal("transition evidence lost")
	}
}
