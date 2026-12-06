package httpd

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/campaign"
	"github.com/go-chi/chi/v5"
)

func TestCampaignLocalControlsOnIsolatedPlan(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "campaign"), 0700); err != nil {
		t.Fatal(err)
	}
	plan := campaign.Plan{ProjectID: "fixture", CampaignID: "fixture-run", Steps: []campaign.Step{{Number: 1, Objective: "exercise controls", Observable: "mode readback", Status: "NOT_RUN"}}, Issues: []campaign.Issue{{ID: "local", Title: "test", Objective: "test controls", Steps: []int{1}}}}
	plan.Issues[0].JourneyAcceptanceIssue = true
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "campaign", "plan.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	svc, err := campaign.New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	api := NewAPI(config.Config{AllowedOrigins: []string{"app://renderer"}}, APIDeps{Campaign: func(_ context.Context, id string) (*campaign.Service, error) {
		if id != "fixture" {
			return nil, fs.ErrNotExist
		}
		return svc, nil
	}, CampaignReceipt: func(_ context.Context, current campaign.Status, in controllers.CampaignReceiptRequest) (campaign.VerifiedIssueResult, error) {
		if current.ProjectID != "fixture" || in.IssueID != "local" || in.Bundle != "local-proof" || !in.Reviewed {
			t.Fatal("receipt request lost its verified project or operator input")
		}
		return campaign.VerifiedIssueResult{}, nil
	}})
	api.campaignRoutes(router)
	for _, tc := range []struct {
		method, path, peer, origin, body string
		code                             int
		mode                             campaign.Mode
	}{
		{"GET", "/projects/fixture/campaign", "127.0.0.1:12345", "", "", 200, campaign.Paused},
		{"GET", "/projects/elsewhere/campaign", "127.0.0.1:12345", "", "", 404, ""},
		{"POST", "/projects/fixture/campaign/start", "127.0.0.1:12345", "", "{}", 403, ""},
		{"POST", "/projects/fixture/campaign/limits", "127.0.0.1:12345", "", "{}", 403, ""},
		{"POST", "/projects/fixture/campaign/limits", "192.0.2.1:12345", "app://renderer", "{}", 403, ""},
		{"POST", "/projects/fixture/campaign/limits", "127.0.0.1:12345", "app://renderer", "{}", 400, ""},
		{"POST", "/projects/fixture/campaign/recover", "127.0.0.1:12345", "", "{}", 403, ""},
		{"POST", "/projects/fixture/campaign/recover", "192.0.2.1:12345", "app://renderer", "{}", 403, ""},
		{"POST", "/projects/fixture/campaign/recover", "127.0.0.1:12345", "app://renderer", "{}", 400, ""},
		{"POST", "/projects/fixture/campaign/resume", "127.0.0.1:12345", "https://unrelated.example", "{}", 403, ""},
		{"POST", "/projects/fixture/campaign/start", "192.0.2.1:12345", "app://renderer", "{}", 403, ""},
		{"POST", "/projects/fixture/campaign/start", "127.0.0.1:12345", "app://renderer", `{"override":true}`, 400, ""},
		{"POST", "/projects/fixture/campaign/interval", "127.0.0.1:12345", "", `{"minutes":2}`, 400, ""},
		{"POST", "/projects/fixture/campaign/interval", "127.0.0.1:12345", "", `{"minutes":5}`, 200, campaign.Paused},
		{"POST", "/projects/fixture/campaign/receipts", "127.0.0.1:12345", "app://renderer", `{"issue_id":"local","bundle":"local-proof","reviewed":true}`, 403, ""},
		{"POST", "/projects/fixture/campaign/receipts", "127.0.0.1:12345", "", `{"issue_id":"local","bundle":"local-proof"}`, 400, ""},
		{"POST", "/projects/fixture/campaign/receipts", "127.0.0.1:12345", "", `{"issue_id":"local","bundle":"local-proof","reviewed":true,"preview":true}`, 200, campaign.Paused},
		{"POST", "/projects/fixture/campaign/receipts", "127.0.0.1:12345", "", `{"issue_id":"local","bundle":"local-proof","reviewed":true}`, 409, ""},
		{"POST", "/projects/fixture/campaign/start", "127.0.0.1:12345", "app://renderer", "{}", 200, campaign.Running},
		{"POST", "/projects/fixture/campaign/pause", "127.0.0.1:12345", "app://renderer", "{}", 200, campaign.Paused},
		{"POST", "/projects/fixture/campaign/resume", "127.0.0.1:12345", "app://renderer", "{}", 200, campaign.Running},
	} {
		req := httptest.NewRequest(tc.method, "http://127.0.0.1"+tc.path, bytes.NewBufferString(tc.body))
		req.RemoteAddr = tc.peer
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != tc.code {
			t.Fatalf("%s %s [%s] returned %d, expected %d: %s", tc.method, tc.path, tc.origin, rec.Code, tc.code, rec.Body.String())
		}
		if tc.code == http.StatusOK {
			var s campaign.Status
			if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil || s.Mode != tc.mode {
				t.Fatalf("mode %s, expected %s; error %v", s.Mode, tc.mode, err)
			}
		}
	}
}
