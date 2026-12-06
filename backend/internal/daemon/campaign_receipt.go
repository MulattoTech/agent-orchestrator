package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	aoprocess "github.com/aoagents/agent-orchestrator/backend/internal/process"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/campaign"
	"github.com/aoagents/agent-orchestrator/backend/internal/sessionartifacts"
)

const (
	campaignReceiptManifestName = "receipt.json"
	campaignReceiptMaxManifest  = 1 << 20
	campaignReceiptMaxArtifact  = 10 << 20
	campaignReceiptMaxFiles     = 70
	campaignReceiptMaxTotal     = 50 << 20
	campaignReceiptVersion      = 1
)

var errConnectedCampaignReceiptAuthorityMissing = errors.New("connected-run receipt import is unavailable: no authoritative same-run MJobs receipt verifier is configured")

func campaignReceiptVerifier(dataDir string, getProject func(context.Context, string) (domain.ProjectRecord, bool, error)) httpd.VerifyCampaignReceipt {
	connectedAuthority := configuredConnectedReceiptAuthority()
	return func(ctx context.Context, status campaign.Status, req controllers.CampaignReceiptRequest) (campaign.VerifiedIssueResult, error) {
		if !isLocalRelativePath(req.Bundle) || filepath.Base(req.Bundle) != req.Bundle {
			return campaign.VerifiedIssueResult{}, errors.New("receipt bundle must be a folder name in the registered evidence directory")
		}
		project, found, err := getProject(ctx, status.ProjectID)
		if err != nil {
			return campaign.VerifiedIssueResult{}, err
		}
		if !found || project.ID != status.ProjectID || !project.ArchivedAt.IsZero() {
			return campaign.VerifiedIssueResult{}, errors.New("registered campaign project is unavailable")
		}
		for _, issue := range status.Issues {
			if issue.ID != req.IssueID {
				continue
			}
			if issue.State != campaign.IssueBlocked && issue.State != campaign.Accepted {
				return campaign.VerifiedIssueResult{}, errors.New("receipt requires an issue awaiting review or an exact replay of an accepted issue")
			}
			evidenceRoot := filepath.Join(project.Path, ".ao-campaign-receipts")
			return VerifyCampaignReceiptBundle(ctx, CampaignReceiptVerifyInput{
				DataDir: dataDir, ProjectRoot: project.Path, EvidenceRoot: evidenceRoot,
				SelectedBundleDir: filepath.Join(evidenceRoot, req.Bundle), ProjectID: status.ProjectID,
				CampaignID: status.CampaignID, Issue: issue, OperatorAttestedReview: req.Reviewed,
				ConnectedAuthority: connectedAuthority,
			})
		}
		return campaign.VerifiedIssueResult{}, errors.New("receipt issue does not belong to the campaign")
	}
}

// CampaignReceiptVerifyInput binds one explicitly selected local receipt bundle
// to the campaign's current issue run. ProjectRoot and EvidenceRoot must come
// from the registered project, never directly from request JSON. SelectedBundleDir
// is the operator-selected folder under EvidenceRoot. The route must set
// OperatorAttestedReview only after the operator confirms inspecting the
// assigned reviewer's AO artifact in the bound session and thread.
type CampaignReceiptVerifyInput struct {
	DataDir                string
	ProjectRoot            string
	EvidenceRoot           string
	SelectedBundleDir      string
	ProjectID              string
	CampaignID             string
	Issue                  campaign.Issue
	OperatorAttestedReview bool
	ConnectedAuthority     ConnectedReceiptAuthority
}

type campaignReceiptManifest struct {
	SchemaVersion     int                   `json:"schema_version"`
	Scope             string                `json:"scope"`
	ProjectID         string                `json:"project_id"`
	CampaignID        string                `json:"campaign_id"`
	IssueID           string                `json:"issue_id"`
	IssueRunToken     string                `json:"issue_run_token"`
	SourceRevision    string                `json:"source_revision"`
	ConnectedRunID    string                `json:"connected_run_id,omitempty"`
	ReviewerWorkerID  string                `json:"reviewer_worker_id"`
	Bindings          []campaign.Binding    `json:"bindings"`
	ReviewerArtifacts []campaignReceiptFile `json:"reviewer_artifacts"`
	Steps             []campaignReceiptStep `json:"steps"`
	Ledger            *campaignReceiptFile  `json:"ledger,omitempty"`
}

type campaignReceiptFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type campaignReceiptStep struct {
	StepNumber int    `json:"step_number"`
	Source     string `json:"source"`
	Summary    string `json:"summary"`
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
}

// VerifyCampaignReceiptBundle verifies a local scoped issue receipt and returns
// the engine input only after checking current source, immutable run bindings,
// materialized step artifact bytes, the assigned reviewer's AO session artifacts,
// and explicit operator review attestation. Connected receipts also require
// the explicitly configured authority for the original MJobs ledger.
func VerifyCampaignReceiptBundle(ctx context.Context, in CampaignReceiptVerifyInput) (campaign.VerifiedIssueResult, error) {
	if err := ctx.Err(); err != nil {
		return campaign.VerifiedIssueResult{}, err
	}
	if !in.OperatorAttestedReview {
		return campaign.VerifiedIssueResult{}, errors.New("operator must confirm independent review of the assigned reviewer's AO artifact")
	}
	if in.ProjectID == "" || in.CampaignID == "" || in.Issue.ID == "" || in.Issue.RunToken == "" {
		return campaign.VerifiedIssueResult{}, errors.New("current project, campaign, issue, and issue-run token are required")
	}
	if len(in.Issue.Steps) == 0 {
		return campaign.VerifiedIssueResult{}, errors.New("issue has no linked acceptance steps")
	}
	bindings, reviewer, err := verifiedIssueBindings(in)
	if err != nil {
		return campaign.VerifiedIssueResult{}, err
	}
	projectRoot, evidenceRoot, bundleDir, err := selectedReceiptDirectories(in)
	if err != nil {
		return campaign.VerifiedIssueResult{}, err
	}
	sourceRevision, err := currentProjectRevision(ctx, projectRoot, evidenceRoot)
	if err != nil {
		return campaign.VerifiedIssueResult{}, err
	}
	manifestBytes, err := readCampaignReceiptFile(bundleDir, campaignReceiptManifestName, campaignReceiptMaxManifest)
	if err != nil {
		return campaign.VerifiedIssueResult{}, fmt.Errorf("read receipt manifest: %w", err)
	}
	var manifest campaignReceiptManifest
	dec := json.NewDecoder(bytes.NewReader(manifestBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return campaign.VerifiedIssueResult{}, fmt.Errorf("decode receipt manifest: %w", err)
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return campaign.VerifiedIssueResult{}, errors.New("receipt manifest contains trailing JSON data")
	}
	if manifest.SchemaVersion != campaignReceiptVersion {
		return campaign.VerifiedIssueResult{}, fmt.Errorf("unsupported receipt schema_version %d", manifest.SchemaVersion)
	}
	switch manifest.Scope {
	case "LOCAL_ISSUE":
		if in.Issue.JourneyAcceptanceIssue {
			return campaign.VerifiedIssueResult{}, errors.New("journey acceptance issue requires a connected-run receipt and is not eligible for local issue import")
		}
		if manifest.ConnectedRunID != "" || manifest.Ledger != nil {
			return campaign.VerifiedIssueResult{}, errors.New("local issue receipt cannot name a connected run or ledger")
		}
	case "CONNECTED_RUN":
		if in.ConnectedAuthority == nil {
			return campaign.VerifiedIssueResult{}, errConnectedCampaignReceiptAuthorityMissing
		}
		if !in.Issue.JourneyAcceptanceIssue || strings.TrimSpace(manifest.ConnectedRunID) == "" || manifest.Ledger == nil || len(in.Issue.Steps) != 60 {
			return campaign.VerifiedIssueResult{}, errors.New("connected receipt requires the designated 60-step journey and its run ledger")
		}
	default:
		return campaign.VerifiedIssueResult{}, errors.New("receipt scope must be LOCAL_ISSUE or CONNECTED_RUN")
	}
	if manifest.ProjectID != in.ProjectID || manifest.CampaignID != in.CampaignID || manifest.IssueID != in.Issue.ID {
		return campaign.VerifiedIssueResult{}, errors.New("receipt project, campaign, or issue identity does not match the current issue")
	}
	if manifest.IssueRunToken != in.Issue.RunToken {
		return campaign.VerifiedIssueResult{}, errors.New("receipt issue-run token is stale or mismatched")
	}
	if manifest.SourceRevision != sourceRevision {
		return campaign.VerifiedIssueResult{}, errors.New("receipt source revision does not match the clean current project HEAD")
	}
	if manifest.ReviewerWorkerID != reviewer.WorkerID {
		return campaign.VerifiedIssueResult{}, errors.New("receipt reviewer is not the assigned reviewer for this issue run")
	}
	if !sameCampaignBindings(manifest.Bindings, bindings) {
		return campaign.VerifiedIssueResult{}, errors.New("receipt quartet does not match the persisted issue-run bindings")
	}

	manifestHash := sha256Hex(manifestBytes)
	bundleRel, err := filepath.Rel(evidenceRoot, bundleDir)
	if err != nil || !isLocalRelativePath(filepath.ToSlash(bundleRel)) {
		return campaign.VerifiedIssueResult{}, errors.New("selected receipt folder is outside project evidence")
	}
	bundleRel = filepath.ToSlash(bundleRel)
	independentArtifacts := []string{receiptReference(bundleRel+"/"+campaignReceiptManifestName, manifestHash)}
	reviewerArtifacts, err := verifyReviewerArtifacts(ctx, in.DataDir, reviewer, manifest.ReviewerArtifacts)
	if err != nil {
		return campaign.VerifiedIssueResult{}, err
	}
	independentArtifacts = append(independentArtifacts, reviewerArtifacts...)

	evidence, err := verifyStepArtifacts(ctx, bundleDir, bundleRel, manifest.Steps, in.Issue.Steps)
	if err != nil {
		return campaign.VerifiedIssueResult{}, err
	}
	if manifest.Scope == "CONNECTED_RUN" {
		ledger := *manifest.Ledger
		if _, _, err := readAndVerifyDigest(bundleDir, ledger.Path, ledger.SHA256, campaignReceiptMaxManifest); err != nil {
			return campaign.VerifiedIssueResult{}, fmt.Errorf("connected ledger: %w", err)
		}
		ledgerRelative, err := filepath.Rel(projectRoot, filepath.Join(bundleDir, filepath.FromSlash(ledger.Path)))
		if err != nil {
			return campaign.VerifiedIssueResult{}, err
		}
		validatedReport, err := in.ConnectedAuthority(ctx, projectRoot, filepath.ToSlash(ledgerRelative), ledger.SHA256, sourceRevision, manifest.ConnectedRunID)
		if err != nil {
			return campaign.VerifiedIssueResult{}, err
		}
		for idx := range evidence {
			evidence[idx].Source = "verified-connected-journey"
			evidence[idx].Summary = fmt.Sprintf("Step %d verified by the protected MJobs acceptance ledger for this journey report (sha256:%s).", evidence[idx].StepNumber, validatedReport)
		}
		independentArtifacts = append(independentArtifacts, receiptReference(bundleRel+"/"+ledger.Path, ledger.SHA256))
	}
	return campaign.VerifiedIssueResult{
		Scope:                manifest.Scope,
		CampaignID:           in.CampaignID,
		IssueID:              in.Issue.ID,
		IssueRunToken:        in.Issue.RunToken,
		SourceRevision:       sourceRevision,
		ConnectedRunID:       manifest.ConnectedRunID,
		ReviewerWorkerID:     reviewer.WorkerID,
		IndependentArtifacts: independentArtifacts,
		CurrentBindings:      bindings,
		Evidence:             evidence,
	}, nil
}

func verifiedIssueBindings(in CampaignReceiptVerifyInput) ([]campaign.Binding, campaign.Binding, error) {
	if len(in.Issue.RunBindings) != 4 {
		return nil, campaign.Binding{}, errors.New("issue has no persisted four-worker run bindings")
	}
	wantRoles := map[string]bool{"scope": false, "implementation": false, "test": false, "review": false}
	seenWorker := make(map[string]bool, 4)
	bindings := append([]campaign.Binding(nil), in.Issue.RunBindings...)
	var reviewer campaign.Binding
	for _, b := range bindings {
		if b.WorkerID == "" || b.SessionID == "" || b.ThreadID == "" || b.DispatchToken == "" || !b.DispatchConfirmed {
			return nil, campaign.Binding{}, fmt.Errorf("worker %q has no confirmed immutable issue-run binding", b.WorkerID)
		}
		if b.ProjectID != in.ProjectID || b.CampaignID != in.CampaignID || b.IssueID != in.Issue.ID {
			return nil, campaign.Binding{}, fmt.Errorf("worker %q is bound to a different project, campaign, or issue", b.WorkerID)
		}
		if _, ok := wantRoles[b.Role]; !ok || wantRoles[b.Role] || seenWorker[b.WorkerID] {
			return nil, campaign.Binding{}, fmt.Errorf("issue-run quartet has a duplicate or unknown worker role %q", b.Role)
		}
		wantRoles[b.Role] = true
		seenWorker[b.WorkerID] = true
		if b.Role == "review" {
			reviewer = b
		}
	}
	for role, present := range wantRoles {
		if !present {
			return nil, campaign.Binding{}, fmt.Errorf("issue-run quartet is missing role %q", role)
		}
	}
	return bindings, reviewer, nil
}

func selectedReceiptDirectories(in CampaignReceiptVerifyInput) (projectRoot, evidenceRoot, bundleDir string, err error) {
	projectRoot, err = canonicalDirectory(in.ProjectRoot)
	if err != nil {
		return "", "", "", fmt.Errorf("project root: %w", err)
	}
	evidenceAbs, err := filepath.Abs(in.EvidenceRoot)
	if err != nil || !pathWithin(projectRoot, evidenceAbs) {
		return "", "", "", errors.New("project evidence root must be a child of the registered project root")
	}
	if err := rejectSymlinkDescendants(projectRoot, evidenceAbs); err != nil {
		return "", "", "", fmt.Errorf("project evidence root: %w", err)
	}
	evidenceRoot, err = canonicalDirectory(evidenceAbs)
	if err != nil {
		return "", "", "", fmt.Errorf("project evidence root: %w", err)
	}
	if !samePath(evidenceAbs, evidenceRoot) || samePath(projectRoot, evidenceRoot) {
		return "", "", "", errors.New("project evidence root must be a direct path under the registered project root without symlinks")
	}
	selectedAbs, err := filepath.Abs(in.SelectedBundleDir)
	if err != nil || !pathWithin(evidenceRoot, selectedAbs) || samePath(evidenceRoot, selectedAbs) {
		return "", "", "", errors.New("selected receipt folder must be a child of the project evidence root")
	}
	if err := rejectSymlinkDescendants(evidenceRoot, selectedAbs); err != nil {
		return "", "", "", fmt.Errorf("selected receipt folder: %w", err)
	}
	bundleDir, err = canonicalDirectory(selectedAbs)
	if err != nil {
		return "", "", "", fmt.Errorf("selected receipt folder: %w", err)
	}
	if !samePath(selectedAbs, bundleDir) || !pathWithin(evidenceRoot, bundleDir) {
		return "", "", "", errors.New("selected receipt folder must be a nonsymlink child of the project evidence root")
	}
	return projectRoot, evidenceRoot, bundleDir, nil
}

func canonicalDirectory(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("path is required")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("path is not a directory")
	}
	return filepath.Clean(resolved), nil
}

func pathWithin(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil || rel == "." || !isLocalRelativePath(filepath.ToSlash(rel)) {
		return false
	}
	return true
}

func rejectSymlinkDescendants(root, candidate string) error {
	rel, err := filepath.Rel(root, candidate)
	if err != nil || !isLocalRelativePath(filepath.ToSlash(rel)) {
		return errors.New("folder is not a safe child path")
	}
	current := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("folder path must not contain symlinks")
		}
	}
	return nil
}

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func isLocalRelativePath(path string) bool {
	if path == "" || strings.Contains(path, "\\") || strings.Contains(path, ":") || strings.IndexByte(path, 0) >= 0 || filepath.IsAbs(path) || filepath.VolumeName(path) != "" || !filepath.IsLocal(path) {
		return false
	}
	return filepath.Clean(path) != "."
}

func currentProjectRevision(ctx context.Context, projectRoot, evidenceRoot string) (string, error) {
	top, err := gitOutput(ctx, projectRoot, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("verify registered project git root: %w", err)
	}
	top, err = canonicalDirectory(top)
	if err != nil || !samePath(top, projectRoot) {
		return "", errors.New("registered project path is not the git worktree root")
	}
	head, err := gitOutput(ctx, projectRoot, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || !isHexObjectID(head) {
		return "", errors.New("cannot verify current project source revision")
	}
	if err := gitQuiet(ctx, projectRoot, "diff", "--quiet", "HEAD", "--"); err != nil {
		return "", errors.New("project has tracked source changes; receipt source revision is not current")
	}
	untracked, err := gitOutputBytes(ctx, projectRoot, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", fmt.Errorf("inspect untracked project files: %w", err)
	}
	for _, name := range strings.Split(string(untracked), "\x00") {
		if name == "" {
			continue
		}
		candidate := filepath.Join(projectRoot, filepath.FromSlash(name))
		if !pathWithinOrSame(evidenceRoot, candidate) {
			return "", fmt.Errorf("project has untracked non-evidence file %q", name)
		}
	}
	return head, nil
}

func gitOutput(ctx context.Context, projectRoot string, args ...string) (string, error) {
	out, err := gitOutputBytes(ctx, projectRoot, args...)
	return strings.TrimSpace(string(out)), err
}

func gitOutputBytes(ctx context.Context, projectRoot string, args ...string) ([]byte, error) {
	argv := append([]string{"-C", projectRoot}, args...)
	cmd := aoprocess.CommandContext(ctx, "git", argv...)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return out, nil
}

func gitQuiet(ctx context.Context, projectRoot string, args ...string) error {
	argv := append([]string{"-C", projectRoot}, args...)
	cmd := aoprocess.CommandContext(ctx, "git", argv...)
	return cmd.Run()
}

func isHexObjectID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func pathWithinOrSame(root, candidate string) bool {
	if samePath(root, candidate) {
		return true
	}
	return pathWithin(root, candidate)
}

func verifyReviewerArtifacts(ctx context.Context, dataDir string, reviewer campaign.Binding, files []campaignReceiptFile) ([]string, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("AO data directory is required to verify reviewer artifacts")
	}
	if len(files) == 0 || len(files) > 10 {
		return nil, errors.New("receipt must reference 1 to 10 artifacts from the assigned reviewer AO session")
	}
	dataRoot, err := canonicalDirectory(dataDir)
	if err != nil {
		return nil, fmt.Errorf("AO data directory: %w", err)
	}
	expectedRoot := sessionartifacts.Dir(dataRoot, domain.SessionID(reviewer.SessionID))
	root, err := canonicalDirectory(expectedRoot)
	if err != nil {
		return nil, fmt.Errorf("reviewer AO artifact directory: %w", err)
	}
	if !samePath(root, expectedRoot) {
		return nil, errors.New("reviewer AO artifact directory must not contain symlinks")
	}
	var refs []string
	var total int64
	seen := make(map[string]bool, len(files))
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if seen[file.Path] {
			return nil, fmt.Errorf("duplicate reviewer artifact path %q", file.Path)
		}
		seen[file.Path] = true
		content, digest, err := readAndVerifyDigest(root, file.Path, file.SHA256, campaignReceiptMaxArtifact)
		if err != nil {
			return nil, fmt.Errorf("reviewer AO artifact %q: %w", file.Path, err)
		}
		total += int64(len(content))
		if total > campaignReceiptMaxTotal {
			return nil, errors.New("reviewer artifacts exceed the total receipt size limit")
		}
		refs = append(refs, reviewerReference(reviewer, file.Path, digest))
	}
	return refs, nil
}

func verifyStepArtifacts(ctx context.Context, bundleDir, bundleRel string, files []campaignReceiptStep, issueSteps []int) ([]campaign.Evidence, error) {
	if len(files) != len(issueSteps) || len(files) == 0 || len(files) > campaignReceiptMaxFiles {
		return nil, errors.New("local receipt must provide one materialized artifact for every linked issue step")
	}
	wantSteps := make(map[int]bool, len(issueSteps))
	for _, step := range issueSteps {
		if step <= 0 || wantSteps[step] {
			return nil, errors.New("current issue has invalid or duplicate linked steps")
		}
		wantSteps[step] = false
	}
	seenPath := make(map[string]bool, len(files))
	seenStep := make(map[int]bool, len(files))
	var total int64
	out := make([]campaign.Evidence, 0, len(files))
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, ok := wantSteps[file.StepNumber]; !ok || seenStep[file.StepNumber] {
			return nil, fmt.Errorf("receipt has duplicate or out-of-scope step %d", file.StepNumber)
		}
		if strings.TrimSpace(file.Source) == "" || strings.TrimSpace(file.Summary) == "" || len(file.Summary) > 500 {
			return nil, fmt.Errorf("step %d requires a short source and summary", file.StepNumber)
		}
		if seenPath[file.Path] {
			return nil, fmt.Errorf("duplicate step artifact path %q", file.Path)
		}
		seenStep[file.StepNumber] = true
		seenPath[file.Path] = true
		content, digest, err := readAndVerifyDigest(bundleDir, file.Path, file.SHA256, campaignReceiptMaxArtifact)
		if err != nil {
			return nil, fmt.Errorf("step %d artifact %q: %w", file.StepNumber, file.Path, err)
		}
		total += int64(len(content))
		if total > campaignReceiptMaxTotal {
			return nil, errors.New("receipt artifact bundle exceeds the total size limit")
		}
		out = append(out, campaign.Evidence{
			StepNumber: file.StepNumber,
			Source:     "operator-verified-local-receipt",
			Summary:    fmt.Sprintf("Operator-reviewed local receipt artifact verified (sha256:%s): %s", digest, strings.TrimSpace(file.Summary)),
			URI:        receiptReference(bundleRel+"/"+filepath.ToSlash(file.Path), digest),
		})
	}
	for step := range wantSteps {
		if !seenStep[step] {
			return nil, fmt.Errorf("local receipt is missing linked issue step %d", step)
		}
	}
	return out, nil
}

func readCampaignReceiptFile(rootPath, rel string, maxBytes int64) ([]byte, error) {
	if !isLocalRelativePath(rel) {
		return nil, errors.New("artifact path must be a clean relative path")
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, fmt.Errorf("open artifact root: %w", err)
	}
	defer root.Close()
	clean := filepath.Clean(filepath.FromSlash(rel))
	parts := strings.Split(clean, string(filepath.Separator))
	walk := ""
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, errors.New("artifact path contains an unsafe component")
		}
		if walk == "" {
			walk = part
		} else {
			walk = filepath.Join(walk, part)
		}
		info, err := root.Lstat(walk)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("artifact path must not contain symlinks")
		}
		if i < len(parts)-1 && !info.IsDir() {
			return nil, errors.New("artifact path parent is not a directory")
		}
		if i == len(parts)-1 && !info.Mode().IsRegular() {
			return nil, errors.New("artifact is not a regular file")
		}
	}
	info, err := root.Lstat(clean)
	if err != nil {
		return nil, err
	}
	if info.Size() < 0 || info.Size() > maxBytes {
		return nil, fmt.Errorf("artifact exceeds %d-byte limit", maxBytes)
	}
	f, err := root.Open(clean)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, errors.New("artifact changed while it was being opened")
	}
	content, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(content)) > maxBytes {
		return nil, fmt.Errorf("artifact exceeds %d-byte limit", maxBytes)
	}
	return content, nil
}

func readAndVerifyDigest(rootPath, rel, expected string, maxBytes int64) ([]byte, string, error) {
	want, err := hex.DecodeString(strings.TrimSpace(expected))
	if err != nil || len(want) != sha256.Size {
		return nil, "", errors.New("SHA-256 must be 64 hexadecimal characters")
	}
	content, err := readCampaignReceiptFile(rootPath, rel, maxBytes)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(content)
	got := hex.EncodeToString(sum[:])
	if !bytes.Equal(want, sum[:]) {
		return nil, "", errors.New("artifact SHA-256 does not match receipt")
	}
	return content, got, nil
}

func sameCampaignBindings(got, want []campaign.Binding) bool {
	if len(got) != 4 || len(want) != 4 {
		return false
	}
	byWorker := make(map[string]campaign.Binding, len(want))
	for _, b := range want {
		if b.WorkerID == "" || byWorker[b.WorkerID].WorkerID != "" {
			return false
		}
		byWorker[b.WorkerID] = b
	}
	seen := make(map[string]bool, len(got))
	for _, b := range got {
		w, ok := byWorker[b.WorkerID]
		if !ok || seen[b.WorkerID] || b.ProjectID != w.ProjectID || b.CampaignID != w.CampaignID || b.Role != w.Role || b.SessionID != w.SessionID || b.ThreadID != w.ThreadID || b.IssueID != w.IssueID || b.DispatchToken != w.DispatchToken || b.DispatchConfirmed != w.DispatchConfirmed {
			return false
		}
		seen[b.WorkerID] = true
	}
	return true
}

func sha256Hex(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func receiptReference(path, digest string) string {
	return "ao-receipt://local/" + strings.TrimPrefix(filepath.ToSlash(path), "/") + "#sha256=" + digest
}

func reviewerReference(binding campaign.Binding, path, digest string) string {
	u := url.URL{Scheme: "ao-artifact", Host: "reviewer", Path: "/" + binding.WorkerID + "/" + binding.SessionID + "/" + binding.ThreadID + "/" + filepath.ToSlash(path)}
	return u.String() + "#sha256=" + digest
}
