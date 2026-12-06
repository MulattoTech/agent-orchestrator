package campaign

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// planExtensionDigest returns the stable identity of an extension payload.
// Digest itself is excluded so a persisted extension can be checked on replay.
func planExtensionDigest(extension PlanExtension) (string, error) {
	payload := struct {
		ID                    string                 `json:"id"`
		BasePlanSHA256        string                 `json:"base_plan_sha256"`
		Issues                []Issue                `json:"issues,omitempty"`
		Workers               []Binding              `json:"workers,omitempty"`
		ReadinessAlternatives []ReadinessAlternative `json:"readiness_alternatives,omitempty"`
	}{
		ID:                    extension.ID,
		BasePlanSHA256:        extension.BasePlanSHA256,
		Issues:                extension.Issues,
		Workers:               extension.Workers,
		ReadinessAlternatives: extension.ReadinessAlternatives,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode campaign extension: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// applyPlanExtensions rebuilds the effective in-memory plan from an immutable
// plan.json and its status-persisted append-only extension records. Replaying
// the same record is a no-op; reusing an ID with another digest is rejected.
func applyPlanExtensions(base Plan, basePlanSHA256 string, extensions []PlanExtension) (Plan, error) {
	plan, err := clonePlanForExtension(base)
	if err != nil {
		return Plan{}, fmt.Errorf("clone campaign plan: %w", err)
	}
	seen := make(map[string]string, len(extensions))
	for _, extension := range extensions {
		if extension.ID == "" || extension.ID != strings.TrimSpace(extension.ID) {
			return Plan{}, errors.New("retained campaign extension requires a nonempty trimmed id")
		}
		if extension.BasePlanSHA256 != basePlanSHA256 {
			return Plan{}, fmt.Errorf("campaign extension %q belongs to a different immutable plan", extension.ID)
		}
		digest, err := planExtensionDigest(extension)
		if err != nil {
			return Plan{}, err
		}
		if extension.Digest == "" || extension.Digest != digest {
			return Plan{}, fmt.Errorf("campaign extension %q has an invalid payload digest", extension.ID)
		}
		if oldDigest, exists := seen[extension.ID]; exists {
			if oldDigest != extension.Digest {
				return Plan{}, fmt.Errorf("campaign extension id %q was reused with a different payload", extension.ID)
			}
			continue
		}
		seen[extension.ID] = extension.Digest
		if err := validateExtensionPayload(plan, extension); err != nil {
			return Plan{}, fmt.Errorf("invalid retained campaign extension %q: %w", extension.ID, err)
		}
		ownedExtension, err := clonePlanExtension(extension)
		if err != nil {
			return Plan{}, fmt.Errorf("clone retained campaign extension %q: %w", extension.ID, err)
		}
		for _, issue := range ownedExtension.Issues {
			issue.State = Queued
			issue.BaselineStatus = ""
			issue.RunToken = ""
			issue.ConnectedAccepted = false
			issue.AcceptanceScope = ""
			issue.ConnectedRunID = ""
			issue.ReviewerWorkerID = ""
			issue.WorkerIDs = nil
			issue.Evidence = nil
			issue.BlockReason = ""
			plan.Issues = append(plan.Issues, issue)
		}
		for _, worker := range ownedExtension.Workers {
			plan.Workers = append(plan.Workers, worker)
		}
		plan.ReadinessAlternatives = append(plan.ReadinessAlternatives, ownedExtension.ReadinessAlternatives...)
		if err := validateReadinessAlternatives(plan); err != nil {
			return Plan{}, fmt.Errorf("campaign extension %q readiness alternatives: %w", extension.ID, err)
		}
		if err := validatePlan(&plan); err != nil {
			return Plan{}, fmt.Errorf("campaign extension %q makes the plan invalid: %w", extension.ID, err)
		}
		if err := validateDependencyDAG(plan.Issues); err != nil {
			return Plan{}, fmt.Errorf("campaign extension %q makes the dependency graph invalid: %w", extension.ID, err)
		}
	}
	return plan, nil
}

// ExtendPlan appends previously unavailable issues and exact idle worker
// bindings while the campaign is paused. The original plan file and its hash
// remain immutable; the extension record and matching status rows are
// persisted together through the existing atomic status.json replacement.
func (s *Service) ExtendPlan(ctx context.Context, projectID string, extension PlanExtension) (Status, error) {
	if err := ctx.Err(); err != nil {
		return Status{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.plan.AdoptExisting {
		return Status{}, errors.New("adopted roster changes require a separately validated immutable plan")
	}
	if projectID != s.plan.ProjectID {
		return Status{}, fmt.Errorf("campaign not found for project %q", projectID)
	}
	if extension.BasePlanSHA256 != s.status.PlanSHA256 {
		return Status{}, errors.New("campaign extension base plan SHA-256 does not match the immutable plan")
	}
	if strings.TrimSpace(extension.ID) == "" || extension.ID != strings.TrimSpace(extension.ID) {
		return Status{}, errors.New("campaign extension requires a nonempty trimmed id")
	}
	if len(extension.Issues) == 0 && len(extension.Workers) == 0 && len(extension.ReadinessAlternatives) == 0 {
		return Status{}, errors.New("campaign extension must append an issue, worker, or readiness alternative")
	}
	computedDigest, err := planExtensionDigest(extension)
	if err != nil {
		return Status{}, err
	}
	if extension.Digest != "" && extension.Digest != computedDigest {
		return Status{}, errors.New("campaign extension digest does not match its payload")
	}
	extension.Digest = computedDigest
	extension, err = clonePlanExtension(extension)
	if err != nil {
		return Status{}, fmt.Errorf("clone campaign extension: %w", err)
	}

	for _, existing := range s.status.PlanExtensions {
		if existing.ID != extension.ID {
			continue
		}
		if existing.BasePlanSHA256 != extension.BasePlanSHA256 || existing.Digest != extension.Digest {
			return Status{}, fmt.Errorf("campaign extension id %q was already used with a different payload", extension.ID)
		}
		// Exact retries are idempotent: return the current state without
		// changing its revision, timestamps, goals, or dispatch history.
		return cloneStatus(s.status), nil
	}
	if s.status.Mode != Paused {
		return Status{}, errors.New("campaign plan extensions require PAUSED mode")
	}

	if err := validateExtensionPayload(s.plan, extension); err != nil {
		return Status{}, err
	}
	updatedPlan, err := applyPlanExtensions(s.plan, s.status.PlanSHA256, []PlanExtension{extension})
	if err != nil {
		return Status{}, err
	}
	updatedStatus := cloneStatus(s.status)
	updatedStatus.PlanExtensions = append(updatedStatus.PlanExtensions, extension)
	for _, issue := range extension.Issues {
		updatedStatus.Issues = append(updatedStatus.Issues, statusIssueFromExtension(issue, extension.Workers))
	}
	for _, binding := range extension.Workers {
		updatedStatus.Workers = append(updatedStatus.Workers, Worker{Binding: binding, State: Standby})
	}
	updatedStatus.Revision++

	oldPlan, oldStatus := s.plan, s.status
	s.plan, s.status = updatedPlan, updatedStatus
	if err := s.persistLocked(); err != nil {
		s.plan, s.status = oldPlan, oldStatus
		return Status{}, err
	}
	return cloneStatus(s.status), nil
}

func validateReadinessAlternatives(plan Plan) error {
	prerequisites := make(map[string]bool)
	for _, issue := range plan.Issues {
		for _, id := range issue.DependsOn {
			prerequisites[id] = true
		}
	}
	used := make(map[string]bool)
	for _, alt := range plan.ReadinessAlternatives {
		original, originalFound := findIssue(plan.Issues, alt.PrerequisiteIssueID)
		evidence, evidenceFound := findIssue(plan.Issues, alt.EvidenceIssueID)
		if !originalFound || !evidenceFound || original.ID == evidence.ID ||
			original.JourneyAcceptanceIssue || evidence.JourneyAcceptanceIssue ||
			!prerequisites[original.ID] || len(evidence.DependsOn) != 0 ||
			len(original.Steps) == 0 || !sameInts(original.Steps, evidence.Steps) {
			return fmt.Errorf("invalid readiness evidence issue %q for prerequisite %q", alt.EvidenceIssueID, alt.PrerequisiteIssueID)
		}
		if used[original.ID] {
			return fmt.Errorf("prerequisite %q already has an alternative", original.ID)
		}
		used[original.ID] = true
	}
	return nil
}

func validateExtensionPayload(base Plan, extension PlanExtension) error {
	existingIssues := make(map[string]struct{}, len(base.Issues))
	for _, issue := range base.Issues {
		existingIssues[issue.ID] = struct{}{}
	}
	newIssues := make(map[string]struct{}, len(extension.Issues))
	for _, issue := range extension.Issues {
		if issue.ID == "" || issue.ID != strings.TrimSpace(issue.ID) {
			return errors.New("campaign extension issues require nonempty trimmed ids")
		}
		if _, exists := existingIssues[issue.ID]; exists {
			return fmt.Errorf("campaign extension cannot replace existing issue %q", issue.ID)
		}
		if _, exists := newIssues[issue.ID]; exists {
			return fmt.Errorf("campaign extension contains duplicate issue %q", issue.ID)
		}
		newIssues[issue.ID] = struct{}{}
		if issue.State != "" && issue.State != Queued {
			return fmt.Errorf("new issue %q must be unstarted and queued", issue.ID)
		}
		if issue.RunToken != "" || issue.ConnectedAccepted || issue.AcceptanceScope != "" || issue.ConnectedRunID != "" || issue.ReviewerWorkerID != "" || len(issue.WorkerIDs) != 0 || issue.BlockReason != "" {
			return fmt.Errorf("new issue %q cannot import campaign execution or acceptance state", issue.ID)
		}
		if len(issue.AcceptanceCriteria) == 0 {
			return fmt.Errorf("new issue %q requires observable acceptance criteria", issue.ID)
		}
		if err := validateDistinctRoleObjectives(issue.ID, issue.RoleObjectives); err != nil {
			return err
		}
	}

	newWorkerIDs := make(map[string]struct{}, len(extension.Workers))
	newSessionIDs := make(map[string]struct{}, len(extension.Workers))
	newThreadIDs := make(map[string]struct{}, len(extension.Workers))
	existingWorkerIDs := make(map[string]struct{}, len(base.Workers))
	existingSessionIDs := make(map[string]struct{}, len(base.Workers))
	existingThreadIDs := make(map[string]struct{}, len(base.Workers))
	for _, worker := range base.Workers {
		existingWorkerIDs[worker.WorkerID] = struct{}{}
		existingSessionIDs[worker.SessionID] = struct{}{}
		existingThreadIDs[worker.ThreadID] = struct{}{}
	}
	assignedRoles := make(map[string]map[string]struct{})
	for _, worker := range extension.Workers {
		if worker.ProjectID != base.ProjectID || worker.CampaignID != base.CampaignID {
			return fmt.Errorf("new worker %q must be explicitly bound to project %q and campaign %q", worker.WorkerID, base.ProjectID, base.CampaignID)
		}
		if worker.DispatchToken != "" {
			return fmt.Errorf("new worker %q cannot import a dispatch token", worker.WorkerID)
		}
		if worker.WorkerID == "" || worker.SessionID == "" || worker.ThreadID == "" {
			return errors.New("new worker bindings require exact worker, session, and thread ids")
		}
		if _, exists := existingWorkerIDs[worker.WorkerID]; exists {
			return fmt.Errorf("campaign extension cannot replace existing worker %q", worker.WorkerID)
		}
		if _, exists := existingSessionIDs[worker.SessionID]; exists {
			return fmt.Errorf("campaign extension cannot reuse existing session %q", worker.SessionID)
		}
		if _, exists := existingThreadIDs[worker.ThreadID]; exists {
			return fmt.Errorf("campaign extension cannot reuse existing provider thread %q", worker.ThreadID)
		}
		if _, exists := newWorkerIDs[worker.WorkerID]; exists {
			return fmt.Errorf("campaign extension contains duplicate worker %q", worker.WorkerID)
		}
		if _, exists := newSessionIDs[worker.SessionID]; exists {
			return fmt.Errorf("campaign extension contains duplicate session %q", worker.SessionID)
		}
		if _, exists := newThreadIDs[worker.ThreadID]; exists {
			return fmt.Errorf("campaign extension contains duplicate provider thread %q", worker.ThreadID)
		}
		newWorkerIDs[worker.WorkerID] = struct{}{}
		newSessionIDs[worker.SessionID] = struct{}{}
		newThreadIDs[worker.ThreadID] = struct{}{}
		if worker.IssueID == "" {
			continue
		}
		if _, exists := existingIssues[worker.IssueID]; !exists {
			if _, exists := newIssues[worker.IssueID]; !exists {
				return fmt.Errorf("new worker %q references issue %q that is not in the campaign", worker.WorkerID, worker.IssueID)
			}
		}
		if assignedRoles[worker.IssueID] == nil {
			assignedRoles[worker.IssueID] = make(map[string]struct{}, len(roleOrder))
		}
		if _, exists := assignedRoles[worker.IssueID][worker.Role]; exists {
			return fmt.Errorf("campaign extension assigns duplicate role %q to issue %q", worker.Role, worker.IssueID)
		}
		assignedRoles[worker.IssueID][worker.Role] = struct{}{}
	}
	for issueID, roles := range assignedRoles {
		for _, role := range roleOrder {
			if _, exists := roles[role]; !exists {
				return fmt.Errorf("campaign extension must assign a complete four-role quartet to issue %q", issueID)
			}
		}
		issueObjectives := roleObjectivesForIssue(base, extension.Issues, issueID)
		if err := validateDistinctRoleObjectives(issueID, issueObjectives); err != nil {
			return err
		}
	}
	if base.PoolLimit > 0 && len(base.Workers)+len(extension.Workers) > base.PoolLimit {
		return fmt.Errorf("campaign extension exceeds immutable pool limit %d", base.PoolLimit)
	}

	return nil
}

func validateDependencyDAG(issues []Issue) error {
	byID := make(map[string]Issue, len(issues))
	for _, issue := range issues {
		byID[issue.ID] = issue
	}
	state := make(map[string]uint8, len(issues))
	var visit func(string) error
	visit = func(id string) error {
		switch state[id] {
		case 1:
			return fmt.Errorf("dependency cycle includes issue %q", id)
		case 2:
			return nil
		}
		state[id] = 1
		for _, dependency := range byID[id].DependsOn {
			if _, ok := byID[dependency]; !ok {
				return fmt.Errorf("issue %q references unknown dependency %q", id, dependency)
			}
			if err := visit(dependency); err != nil {
				return err
			}
		}
		state[id] = 2
		return nil
	}
	for id := range byID {
		if err := visit(id); err != nil {
			return err
		}
	}
	return nil
}

func validateDistinctRoleObjectives(issueID string, objectives map[string]string) error {
	seen := make(map[string]string, len(roleOrder))
	for _, role := range roleOrder {
		objective := strings.TrimSpace(objectives[role])
		if objective == "" {
			return fmt.Errorf("issue %q requires a distinct objective for role %q", issueID, role)
		}
		key := strings.ToLower(objective)
		if previous, exists := seen[key]; exists {
			return fmt.Errorf("issue %q role objectives for %q and %q must be distinct", issueID, previous, role)
		}
		seen[key] = role
	}
	return nil
}

func roleObjectivesForIssue(base Plan, added []Issue, issueID string) map[string]string {
	for _, issue := range added {
		if issue.ID == issueID {
			return issue.RoleObjectives
		}
	}
	for _, issue := range base.Issues {
		if issue.ID == issueID {
			return issue.RoleObjectives
		}
	}
	return nil
}

func statusIssueFromExtension(issue Issue, workers []Binding) Issue {
	issue.Evidence = append([]Evidence(nil), issue.Evidence...)
	issue.BaselineStatus = string(issue.State)
	issue.State = Queued
	issue.RunToken = ""
	issue.ConnectedAccepted = false
	issue.AcceptanceScope = ""
	issue.ConnectedRunID = ""
	issue.ReviewerWorkerID = ""
	issue.WorkerIDs = nil
	issue.BlockReason = ""
	for i := range issue.Evidence {
		issue.Evidence[i].Kind = "BASELINE"
		issue.Evidence[i].CampaignID = ""
		issue.Evidence[i].IssueRunToken = ""
		issue.Evidence[i].ReviewerWorkerID = ""
		issue.Evidence[i].SourceRevision = ""
		issue.Evidence[i].ConnectedRunID = ""
	}
	for _, worker := range workers {
		if worker.IssueID == issue.ID {
			issue.WorkerIDs = append(issue.WorkerIDs, worker.WorkerID)
		}
	}
	return issue
}

func clonePlanForExtension(plan Plan) (Plan, error) {
	data, err := json.Marshal(plan)
	if err != nil {
		return Plan{}, err
	}
	var clone Plan
	if err := json.Unmarshal(data, &clone); err != nil {
		return Plan{}, err
	}
	return clone, nil
}

func clonePlanExtension(extension PlanExtension) (PlanExtension, error) {
	data, err := json.Marshal(extension)
	if err != nil {
		return PlanExtension{}, err
	}
	var clone PlanExtension
	if err := json.Unmarshal(data, &clone); err != nil {
		return PlanExtension{}, err
	}
	return clone, nil
}
