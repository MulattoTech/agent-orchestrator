package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const campaignView = `{"mode":"paused","last_nudge":{"changed":2,"preserved":3},"workers":[{"session_id":"worker-1","goal_state":"set"}],"shortfall":36}`

func TestCampaignNudgeGoalsPostsEmptyJSONAndReturnsView(t *testing.T) {
	t.Setenv("AO_PROJECT_ID", "")
	t.Setenv("AO_SESSION_ID", "")
	cfg := setConfigEnv(t)
	var requests []string
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/telemetry/cli-invoked" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		requests = append(requests, r.Method+" "+r.URL.Path)
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/projects/fresh/campaign/nudge" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		body = string(payload)
		if got := r.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, campaignView)
	}))
	t.Cleanup(server.Close)
	writeRunFileFor(t, cfg, server)

	out, stderr, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "campaign", "nudge-goals", "fresh")
	if err != nil {
		t.Fatalf("nudge-goals: %v stderr=%s", err, stderr)
	}
	if body != "{}" {
		t.Fatalf("POST body = %q, want empty JSON object", body)
	}
	if strings.TrimSpace(out) != campaignView {
		// The CLI pretty-prints JSON, so compare the meaningful contract fields.
		for _, field := range []string{`"mode": "paused"`, `"last_nudge":`, `"workers":`, `"shortfall": 36`} {
			if !strings.Contains(out, field) {
				t.Fatalf("output missing %s: %s", field, out)
			}
		}
	}
	if len(requests) != 1 || requests[0] != "POST /api/v1/projects/fresh/campaign/nudge" {
		t.Fatalf("campaign requests = %v; nudge must not refresh or start", requests)
	}
}

func TestCampaignStatusGetsViewWithoutMutation(t *testing.T) {
	t.Setenv("AO_PROJECT_ID", "")
	t.Setenv("AO_SESSION_ID", "")
	cfg := setConfigEnv(t)
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/telemetry/cli-invoked" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		requests = append(requests, r.Method+" "+r.URL.Path)
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/projects/fresh/campaign" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, campaignView)
	}))
	t.Cleanup(server.Close)
	writeRunFileFor(t, cfg, server)

	out, stderr, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "campaign", "status", "fresh")
	if err != nil || !strings.Contains(out, `"mode": "paused"`) || !strings.Contains(out, `"shortfall": 36`) {
		t.Fatalf("status: err=%v stderr=%s output=%q", err, stderr, out)
	}
	if len(requests) != 1 || requests[0] != "GET /api/v1/projects/fresh/campaign" {
		t.Fatalf("campaign requests = %v; status must be read-only", requests)
	}
}

func TestCampaignCommandsRejectMissingProjectID(t *testing.T) {
	for _, args := range [][]string{{"campaign", "status"}, {"campaign", "status", "  "}, {"campaign", "nudge-goals"}, {"campaign", "nudge-goals", " "}} {
		_, _, err := executeCLI(t, Deps{}, args...)
		if err == nil || ExitCode(err) != 2 {
			t.Errorf("args=%v err=%v exit=%d, want usage error", args, err, ExitCode(err))
		}
	}
}

func TestCampaignStatusSurfacesMissingCampaignError(t *testing.T) {
	t.Setenv("AO_PROJECT_ID", "")
	t.Setenv("AO_SESSION_ID", "")
	cfg := setConfigEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/telemetry/cli-invoked" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"code":"CAMPAIGN_NOT_FOUND","message":"campaign not found","requestId":"req-1"}`)
	}))
	t.Cleanup(server.Close)
	writeRunFileFor(t, cfg, server)

	_, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "campaign", "status", "fresh")
	if err == nil || !strings.Contains(err.Error(), "CAMPAIGN_NOT_FOUND") || !strings.Contains(err.Error(), "req-1") {
		t.Fatalf("status error = %v, want daemon error envelope", err)
	}
}
