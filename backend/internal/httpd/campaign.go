package httpd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/campaign"
	"github.com/go-chi/chi/v5"
)

// ResolveCampaign returns only the configured project in this daemon's own data directory.
type ResolveCampaign func(context.Context, string) (*campaign.Service, error)
type VerifyCampaignReceipt func(context.Context, campaign.Status, controllers.CampaignReceiptRequest) (campaign.VerifiedIssueResult, error)

func (a *API) campaignRoutes(r chi.Router) {
	allowed := exactAllowedOrigins(a.cfg.AllowedOrigins)
	handler := func(action string) http.HandlerFunc {
		return func(w http.ResponseWriter, req *http.Request) {
			host, _, err := net.SplitHostPort(req.RemoteAddr)
			peer := net.ParseIP(host)
			_, desktopOrigin := allowed[req.Header.Get("Origin")]
			localCLI := localControlRequest(req)
			manual := action == "start" || action == "resume" || action == "recover" || action == "limits" || action == "fleet-mode" || action == "release-workers"
			operatorOnly := action == "extend" || action == "receipts"
			if err != nil || !peer.IsLoopback() || authenticatedLANBearer(req) || (operatorOnly && !localCLI) || (!desktopOrigin && (!localCLI || manual)) {
				envelope.WriteAPIError(w, req, http.StatusForbidden, "forbidden", "CAMPAIGN_LOCAL_CONTROL", "Use the local Orchestrator desktop for campaign Start and Resume.", nil)
				return
			}
			id := chi.URLParam(req, "id")
			var svc *campaign.Service
			if a.deps.Campaign != nil {
				svc, err = a.deps.Campaign(req.Context(), id)
			}
			if (err == nil && svc == nil) || errors.Is(err, fs.ErrNotExist) {
				envelope.WriteAPIError(w, req, http.StatusNotFound, "not_found", "CAMPAIGN_NOT_CONFIGURED", "No campaign is configured for this project.", nil)
				return
			}
			if err != nil {
				envelope.WriteAPIError(w, req, http.StatusServiceUnavailable, "unavailable", "CAMPAIGN_LOAD_FAILED", err.Error(), nil)
				return
			}
			var status campaign.Status
			switch action {
			case "status":
				status, err = svc.View(req.Context(), id)
			case "receipts":
				var in controllers.CampaignReceiptRequest
				if decodeCampaignJSON(w, req, &in, false, 4096) != nil || strings.TrimSpace(in.IssueID) == "" || strings.TrimSpace(in.Bundle) == "" || !in.Reviewed {
					envelope.WriteAPIError(w, req, http.StatusBadRequest, "bad_request", "CAMPAIGN_RECEIPT_INVALID", "Choose an issue and local bundle, and confirm you reviewed the independent evidence.", nil)
					return
				}
				if a.deps.CampaignReceipt == nil {
					envelope.WriteAPIError(w, req, http.StatusServiceUnavailable, "unavailable", "CAMPAIGN_RECEIPT_UNAVAILABLE", "Campaign receipt verification is unavailable.", nil)
					return
				}
				status, err = svc.View(req.Context(), id)
				if err == nil {
					var verified campaign.VerifiedIssueResult
					verified, err = a.deps.CampaignReceipt(req.Context(), status, in)
					if err == nil && !in.Preview {
						status, err = svc.RecordVerifiedIssueResult(req.Context(), id, verified)
					}
				}
			case "extend":
				var extension campaign.PlanExtension
				if err := decodeCampaignJSON(w, req, &extension, false, 1<<20); err != nil {
					envelope.WriteAPIError(w, req, http.StatusBadRequest, "bad_request", "CAMPAIGN_EXTENSION_INVALID", "Invalid campaign roster extension.", nil)
					return
				}
				status, err = svc.ExtendPlan(req.Context(), id, extension)
			case "fleet-mode":
				var in controllers.CampaignFleetModeRequest
				if decodeCampaignAction(w, req, &in, false) != nil {
					envelope.WriteAPIError(w, req, http.StatusBadRequest, "bad_request", "CAMPAIGN_FLEET_INVALID", "Choose a fleet mode.", nil)
					return
				}
				status, err = svc.SetFleetMode(req.Context(), id, in.Mode)
			case "release-workers":
				if decodeCampaignAction(w, req, &struct{}{}, true) != nil {
					envelope.WriteAPIError(w, req, http.StatusBadRequest, "bad_request", "CAMPAIGN_FLEET_INVALID", "Release takes no arguments.", nil)
					return
				}
				status, err = svc.ReleaseFleet(req.Context(), id)
			case "limits":
				var in controllers.CampaignLimitsRequest
				if decodeCampaignAction(w, req, &in, false) != nil || in.Unrestricted == nil {
					envelope.WriteAPIError(w, req, http.StatusBadRequest, "bad_request", "CAMPAIGN_LIMITS_INVALID", "Explicitly choose local limits on or off.", nil)
					return
				}
				status, err = svc.SetLimitsUnrestricted(req.Context(), id, *in.Unrestricted)
			case "recover":
				var in controllers.CampaignRecoverRequest
				if decodeCampaignAction(w, req, &in, false) != nil || strings.TrimSpace(in.WorkerID) == "" {
					envelope.WriteAPIError(w, req, http.StatusBadRequest, "bad_request", "CAMPAIGN_RECOVERY_INVALID", "Select an existing blocked worker.", nil)
					return
				}
				status, err = svc.AttemptBlockedRecovery(req.Context(), id, in.WorkerID)
			case "interval":
				var in struct {
					Minutes *int `json:"minutes"`
				}
				if decodeCampaignAction(w, req, &in, false) != nil || in.Minutes == nil || (*in.Minutes != 0 && *in.Minutes != 5 && *in.Minutes != 10 && *in.Minutes != 15) {
					envelope.WriteAPIError(w, req, http.StatusBadRequest, "bad_request", "CAMPAIGN_INTERVAL", "Choose Off, 5, 10, or 15 minutes.", nil)
					return
				}
				status, err = svc.Action(req.Context(), id, "NUDGE_INTERVAL", *in.Minutes)
			default:
				if parseErr := decodeCampaignAction(w, req, &struct{}{}, true); parseErr != nil {
					envelope.WriteAPIError(w, req, http.StatusBadRequest, "bad_request", "INVALID_JSON", "This command takes no arguments.", nil)
					return
				}
				if action == "nudge" {
					_, err = svc.Nudge(req.Context(), id)
					if err == nil {
						status, err = svc.View(req.Context(), id)
					}
				} else {
					commands := map[string]string{"start": "START", "pause": "PAUSE", "resume": "RESUME"}
					status, err = svc.Action(req.Context(), id, commands[action], 0)
				}
			}
			if err != nil {
				envelope.WriteAPIError(w, req, http.StatusConflict, "conflict", "CAMPAIGN_OPERATION", err.Error(), nil)
				return
			}
			envelope.WriteJSON(w, http.StatusOK, status)
		}
	}
	const base = "/projects/{id}/campaign"
	r.Get(base, handler("status"))
	for _, action := range []string{"nudge", "start", "pause", "resume", "interval", "extend", "receipts", "recover", "limits", "fleet-mode", "release-workers"} {
		r.Post(base+"/"+action, handler(action))
	}
}

func decodeCampaignAction(w http.ResponseWriter, req *http.Request, out any, emptyOK bool) error {
	return decodeCampaignJSON(w, req, out, emptyOK, 1024)
}

func decodeCampaignJSON(w http.ResponseWriter, req *http.Request, out any, emptyOK bool, limit int64) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		if emptyOK && errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing campaign command data")
	}
	return nil
}
