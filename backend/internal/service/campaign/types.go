package campaign

import (
	"context"
	"time"
)

type Mode string

const (
	Paused    Mode = "PAUSED"
	Running   Mode = "RUNNING"
	Completed Mode = "COMPLETED"
)

type WorkerState string

const (
	Standby  WorkerState = "STANDBY"
	Working  WorkerState = "WORKING"
	Blocked  WorkerState = "BLOCKED"
	Finished WorkerState = "FINISHED"
)

type IssueState string

const (
	Queued       IssueState = "QUEUED"
	Active       IssueState = "ACTIVE"
	IssueBlocked IssueState = "BLOCKED"
	Accepted     IssueState = "ACCEPTED"
)

type Evidence struct {
	StepNumber       int    `json:"step_number"`
	Source           string `json:"source"`
	Summary          string `json:"summary"`
	URI              string `json:"uri,omitempty"`
	Kind             string `json:"kind,omitempty"`
	CampaignID       string `json:"campaign_id,omitempty"`
	IssueRunToken    string `json:"issue_run_token,omitempty"`
	ReviewerWorkerID string `json:"reviewer_worker_id,omitempty"`
	SourceRevision   string `json:"source_revision,omitempty"`
	ConnectedRunID   string `json:"connected_run_id,omitempty"`
}

type Step struct {
	Number         int        `json:"number"`
	Objective      string     `json:"objective"`
	Observable     string     `json:"observable"`
	PRs            []int      `json:"prs,omitempty"`
	Status         string     `json:"status"`
	BaselineStatus string     `json:"baseline_status,omitempty"`
	Evidence       []Evidence `json:"evidence,omitempty"`
}

type Issue struct {
	ID                     string            `json:"id"`
	Title                  string            `json:"title"`
	Objective              string            `json:"objective"`
	Constraints            []string          `json:"constraints,omitempty"`
	OwnedPaths             []string          `json:"owned_paths,omitempty"`
	PRs                    []int             `json:"prs,omitempty"`
	RoleObjectives         map[string]string `json:"role_objectives,omitempty"`
	RunToken               string            `json:"issue_run_token,omitempty"`
	BaselineStatus         string            `json:"baseline_status,omitempty"`
	ConnectedAccepted      bool              `json:"connected_accepted,omitempty"`
	AcceptanceScope        string            `json:"acceptance_scope,omitempty"`
	JourneyAcceptanceIssue bool              `json:"journey_acceptance_issue,omitempty"`
	SourceRevision         string            `json:"source_revision,omitempty"`
	ConnectedRunID         string            `json:"connected_run_id,omitempty"`
	ReviewerWorkerID       string            `json:"reviewer_worker_id,omitempty"`
	IndependentArtifacts   []string          `json:"independent_artifacts,omitempty"`
	DependsOn              []string          `json:"depends_on,omitempty"`
	Steps                  []int             `json:"steps,omitempty"`
	AcceptanceCriteria     []string          `json:"acceptance_criteria,omitempty"`
	State                  IssueState        `json:"state,omitempty"`
	WorkerIDs              []string          `json:"worker_ids,omitempty"`
	RunBindings            []Binding         `json:"run_bindings,omitempty"`
	Evidence               []Evidence        `json:"evidence,omitempty"`
	BlockReason            string            `json:"block_reason,omitempty"`
}

type Binding struct {
	AdoptionGoalID    string `json:"adoption_goal_id,omitempty"`
	AllowMissingGoal  bool   `json:"allow_missing_goal,omitempty"`
	AdoptionObjective string `json:"adoption_objective,omitempty"`
	ProjectID         string `json:"project_id,omitempty"`
	CampaignID        string `json:"campaign_id,omitempty"`
	WorkerID          string `json:"id"`
	Role              string `json:"role"`
	SessionID         string `json:"session_id"`
	ThreadID          string `json:"thread_id"`
	IssueID           string `json:"issue_id,omitempty"`
	DispatchToken     string `json:"dispatch_token,omitempty"`
	DispatchConfirmed bool   `json:"dispatch_confirmed,omitempty"`
}

type Plan struct {
	AdoptExisting         bool                   `json:"adopt_existing,omitempty"`
	MaxConcurrentWorkers  int                    `json:"max_concurrent_workers,omitempty"`
	ProjectID             string                 `json:"project_id"`
	CampaignID            string                 `json:"campaign_id"`
	PoolLimit             int                    `json:"pool_limit"`
	MinActiveWorkers      int                    `json:"min_active_workers"`
	Steps                 []Step                 `json:"steps"`
	Issues                []Issue                `json:"issues"`
	Workers               []Binding              `json:"workers"`
	ReadinessAlternatives []ReadinessAlternative `json:"readiness_alternatives,omitempty"`
}

// ReadinessAlternative lets a separately verified preflight satisfy one
// scheduling dependency. It never accepts the original issue or journey steps.
type ReadinessAlternative struct {
	PrerequisiteIssueID string `json:"prerequisite_issue_id"`
	EvidenceIssueID     string `json:"evidence_issue_id"`
}

// PlanExtension is append-only capacity/work added while the campaign is
// paused. The original plan.json remains the immutable base pin.
type PlanExtension struct {
	ID                    string                 `json:"id"`
	BasePlanSHA256        string                 `json:"base_plan_sha256"`
	Digest                string                 `json:"digest"`
	Issues                []Issue                `json:"issues,omitempty"`
	Workers               []Binding              `json:"workers,omitempty"`
	ReadinessAlternatives []ReadinessAlternative `json:"readiness_alternatives,omitempty"`
}

type Worker struct {
	LastRecovery string `json:"last_recovery,omitempty"`

	Binding
	State         WorkerState `json:"state"`
	DispatchToken string      `json:"dispatch_token,omitempty"`
	LastError     string      `json:"last_error,omitempty"`
	Detail        string      `json:"detail,omitempty"`
}

type Shortfall struct {
	ActiveTarget int    `json:"active_target"`
	Working      int    `json:"working"`
	Blocked      int    `json:"blocked"`
	Standby      int    `json:"standby"`
	Unfilled     int    `json:"unfilled"`
	Reason       string `json:"reason,omitempty"`
}

type NudgeOutcome struct {
	GoalID      string `json:"goal_id,omitempty"`
	WorkerID    string `json:"worker_id"`
	IssueID     string `json:"issue_id"`
	Role        string `json:"role"`
	SessionID   string `json:"session_id"`
	ThreadID    string `json:"thread_id"`
	Changed     bool   `json:"changed"`
	Preserved   bool   `json:"preserved"`
	Unavailable bool   `json:"unavailable"`
	Goal        string `json:"goal,omitempty"`
	State       string `json:"state,omitempty"`
	Detail      string `json:"detail,omitempty"`
}

type NudgeReport struct {
	At          time.Time      `json:"at"`
	Changed     int            `json:"changed"`
	Preserved   int            `json:"preserved"`
	Unavailable int            `json:"unavailable"`
	Results     []NudgeOutcome `json:"results"`
}

type Status struct {
	Fleet FleetScaling `json:"fleet,omitempty"`

	LimitsUnrestricted bool `json:"limits_unrestricted"`

	AdoptExisting        bool            `json:"adopt_existing,omitempty"`
	MaxConcurrentWorkers int             `json:"max_concurrent_workers,omitempty"`
	ProjectID            string          `json:"project_id"`
	CampaignID           string          `json:"campaign_id"`
	PlanSHA256           string          `json:"plan_sha256"`
	PlanExtensions       []PlanExtension `json:"plan_extensions,omitempty"`
	Mode                 Mode            `json:"mode"`
	EverStarted          bool            `json:"ever_started"`
	Revision             uint64          `json:"revision"`
	NudgeIntervalMinutes int             `json:"nudge_interval_minutes"`
	LastNudgeAt          time.Time       `json:"last_nudge_at,omitempty"`
	LastNudgeReport      NudgeReport     `json:"last_nudge_report"`
	Steps                []Step          `json:"steps"`
	Issues               []Issue         `json:"issues"`
	Workers              []Worker        `json:"workers"`
	Shortfall            Shortfall       `json:"shortfall"`
	UpdatedAt            time.Time       `json:"updated_at"`
}

type Observation struct {
	AdoptedGoalID     string `json:"-"`
	AdoptedGoalStatus string `json:"-"`
	RecoveryEligible  bool   `json:"-"`

	ControllerUnavailable bool        `json:"-"`
	State                 WorkerState `json:"state"`
	IssueID               string      `json:"issue_id,omitempty"`
	SessionID             string      `json:"session_id"`
	ThreadID              string      `json:"thread_id"`
	DispatchToken         string      `json:"dispatch_token,omitempty"`
	Detail                string      `json:"detail,omitempty"`
	IssueComplete         bool        `json:"issue_complete,omitempty"`
	Evidence              []Evidence  `json:"evidence,omitempty"`
}

type DispatchRequest struct {
	ProjectID     string `json:"project_id"`
	CampaignID    string `json:"campaign_id"`
	IssueID       string `json:"issue_id"`
	WorkerID      string `json:"worker_id"`
	Role          string `json:"role"`
	SessionID     string `json:"session_id"`
	ThreadID      string `json:"thread_id"`
	Token         string `json:"token"`
	IssueRunToken string `json:"issue_run_token"`
	Objective     string `json:"objective"`
}

// VerifiedIssueResult is accepted only from the root-owned receipt importer
// after it independently verifies the connected run and reviewer artifacts.
type VerifiedIssueResult struct {
	Scope                string     `json:"scope"` // LOCAL_ISSUE or CONNECTED_RUN
	CampaignID           string     `json:"campaign_id"`
	IssueID              string     `json:"issue_id"`
	IssueRunToken        string     `json:"issue_run_token"`
	ConnectedRunID       string     `json:"connected_run_id"`
	SourceRevision       string     `json:"source_revision"`
	ReviewerWorkerID     string     `json:"reviewer_worker_id"`
	IndependentArtifacts []string   `json:"independent_artifacts"`
	CurrentBindings      []Binding  `json:"current_bindings"`
	Evidence             []Evidence `json:"evidence"`
}

type DispatchResult struct {
	Accepted  bool        `json:"accepted"`
	SessionID string      `json:"session_id"`
	ThreadID  string      `json:"thread_id"`
	Token     string      `json:"token"`
	State     WorkerState `json:"state"`
	Detail    string      `json:"detail,omitempty"`
}

type NudgeResult struct {
	GoalID  string `json:"goal_id,omitempty"`
	Changed bool   `json:"changed"`
	Goal    string `json:"goal,omitempty"`
	State   string `json:"state,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

type Runtime interface {
	Observe(context.Context, Binding) (Observation, error)
	Dispatch(context.Context, DispatchRequest) (DispatchResult, error)
	Nudge(context.Context, Binding, string, bool) (NudgeResult, error)
}
