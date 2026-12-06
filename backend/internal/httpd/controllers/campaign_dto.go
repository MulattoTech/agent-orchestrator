package controllers

// CampaignReceiptRequest identifies a locally reviewed bundle within the
// registered project's receipt directory.
type CampaignReceiptRequest struct {
	IssueID  string `json:"issue_id"`
	Bundle   string `json:"bundle"`
	Reviewed bool   `json:"reviewed"`
	Preview  bool   `json:"preview,omitempty"`
}

// CampaignIntervalRequest sets the optional campaign goal-nudge interval.
// Zero disables periodic nudges; supported positive values are constrained by
// the campaign service.
type CampaignRecoverRequest struct {
	WorkerID string `json:"worker_id"`
}

type CampaignIntervalRequest struct {
	Minutes int `json:"minutes" description:"Goal nudge interval in minutes; zero disables the timer."`
}

// CampaignEmptyRequest is accepted as an empty object or an omitted body by
// campaign lifecycle operations that do not need additional input.
type CampaignEmptyRequest struct{}

type CampaignLimitsRequest struct {
	Unrestricted *bool `json:"unrestricted"`
}

type CampaignFleetModeRequest struct {
	Mode string `json:"mode"`
}
