package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const mjobsProjectID domain.ProjectID = "mjobs"
const mjobsProfileDir = `C:\Orchestrator-API-Testing\ao-data`
const mjobsCodexDir = `C:\Orchestrator-API-Testing\codex`
const mjobsAccountID = "device-codex"

type mjobsAdmissionStore interface {
	GetSession(context.Context, domain.SessionID) (domain.SessionRecord, bool, error)
	ListSessions(context.Context, domain.ProjectID) ([]domain.SessionRecord, error)
	GetSessionAgentAccount(context.Context, domain.SessionID, domain.AgentAccountProvider) (string, bool, error)
	AgentAccountUsageSince(context.Context, time.Time) ([]domain.AgentAccountUsage, error)
}
type mjobsBudget struct {
	ProjectID        string    `json:"project_id"`
	AccountID        string    `json:"account_id"`
	CredentialSHA256 string    `json:"credential_sha256"`
	Since            time.Time `json:"since"`
	ExpiresAt        time.Time `json:"expires_at"`
	MaxCostNanos     int64     `json:"max_cost_nanos"`
	ReserveNanos     int64     `json:"reserve_nanos"`
}
type mjobsAdmission struct {
	readFile          func(string) ([]byte, error)
	activeGoals       func(context.Context) (map[string]bool, error)
	mu                sync.Mutex
	store             mjobsAdmissionStore
	dataDir, codexDir string
	pending           func(domain.SessionID) bool
	now               func() time.Time
	reserved          map[domain.SessionID]bool
}

func isMjobsAdmissionProfile(dataDir string) bool {
	return strings.EqualFold(filepath.Clean(dataDir), filepath.Clean(mjobsProfileDir))
}
func newMjobsAdmission(store mjobsAdmissionStore, dataDir, codexDir string, pending func(domain.SessionID) bool) *mjobsAdmission {
	return &mjobsAdmission{store: store, dataDir: dataDir, codexDir: codexDir, pending: pending, now: time.Now, reserved: map[domain.SessionID]bool{}, readFile: os.ReadFile, activeGoals: func(ctx context.Context) (map[string]bool, error) { return readNativeActiveGoals(ctx, codexDir) }}
}

// Persistent opt-in is separate from the existing budget, which is never overwritten.
func (g *mjobsAdmission) limitsMode() (bool, error) {
	raw, err := g.readFile(filepath.Join(g.dataDir, "mjobs-admission-unrestricted.json"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var p struct {
		ProjectID    string
		Unrestricted *bool
	}
	if json.Unmarshal(raw, &p) != nil || p.ProjectID != string(mjobsProjectID) || p.Unrestricted == nil {
		return false, errors.New("invalid local limits mode")
	}
	return *p.Unrestricted, nil
}
func (g *mjobsAdmission) LimitsUnrestricted(ctx context.Context) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return g.limitsMode()
}
func (g *mjobsAdmission) SetLimitsUnrestricted(ctx context.Context, enable bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Validate the existing project/account/credential binding even when the old
	// quantitative budget is exhausted or expired. Turning limits on never stops agents.
	if enable {
		if err := g.budgetWithMode(ctx, true); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(struct {
		ProjectID    string
		Unrestricted bool
	}{string(mjobsProjectID), enable})
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(g.dataDir, ".mjobs-limits-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(g.dataDir, "mjobs-admission-unrestricted.json"))
}
func (g *mjobsAdmission) budget(ctx context.Context) error {
	unrestricted, err := g.limitsMode()
	if err != nil {
		return err
	}
	return g.budgetWithMode(ctx, unrestricted)
}
func (g *mjobsAdmission) budgetWithMode(ctx context.Context, unrestricted bool) error {
	if !strings.EqualFold(filepath.Clean(g.codexDir), filepath.Clean(mjobsCodexDir)) {
		return errors.New("isolated Codex profile identity changed")
	}
	raw, e := g.readFile(filepath.Join(g.dataDir, "mjobs-admission-budget.json"))
	if e != nil {
		return errors.New("owner-approved API budget is not configured")
	}
	var p mjobsBudget
	if json.Unmarshal(raw, &p) != nil {
		return errors.New("invalid API budget policy")
	}
	now := g.now().UTC()
	if p.ProjectID != string(mjobsProjectID) || p.AccountID != mjobsAccountID || (!unrestricted && (p.Since.IsZero() || p.Since.After(now) || !p.ExpiresAt.After(now) || p.MaxCostNanos <= 0 || p.ReserveNanos <= 0 || p.ReserveNanos >= p.MaxCostNanos)) {
		return errors.New("API budget policy is missing, expired or invalid")
	}
	raw, e = g.readFile(filepath.Join(g.codexDir, "auth.json"))
	if e != nil {
		return errors.New("Codex credential profile unreadable")
	}
	var auth struct {
		Mode   string          `json:"auth_mode"`
		Key    string          `json:"OPENAI_API_KEY"`
		Tokens json.RawMessage `json:"tokens"`
	}
	if json.Unmarshal(raw, &auth) != nil || auth.Mode != "apikey" || auth.Key == "" || (len(auth.Tokens) > 0 && string(auth.Tokens) != "null") {
		return errors.New("Codex credential is not the verified API-key profile")
	}
	sum := sha256.Sum256([]byte(auth.Key))
	if p.CredentialSHA256 != hex.EncodeToString(sum[:]) {
		return errors.New("API budget credential binding changed")
	}
	if unrestricted {
		return nil
	}
	rows, e := g.store.AgentAccountUsageSince(ctx, p.Since)
	if e != nil {
		return errors.New("account usage unavailable")
	}
	var cost int64
	matched := false
	for _, x := range rows {
		if x.AccountID != p.AccountID {
			continue
		}
		matched = true
		if x.CostNanos < 0 || cost > math.MaxInt64-x.CostNanos {
			return errors.New("account usage invalid")
		}
		cost += x.CostNanos
	}
	if !matched {
		return errors.New("account usage coverage unavailable")
	}
	if cost >= p.MaxCostNanos-p.ReserveNanos {
		return errors.New("local API spending reserve reached")
	}
	return nil
}

// Admit applies to the isolated MJobs instance only. Serialize reservation and
// roster observation; count pending provider acknowledgements as well as activity.
func (g *mjobsAdmission) Admit(ctx context.Context, id domain.SessionID) (func(), error) {
	noop := func() {}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	record, found, err := g.store.GetSession(ctx, id)
	if err != nil || !found {
		return nil, errors.New("session admission identity unavailable")
	}
	if record.ProjectID != mjobsProjectID {
		return noop, nil
	}
	if record.IsTerminated || record.Harness != domain.HarnessCodex || domain.NormalizeSessionMode(record.Mode) != domain.SessionModeChat {
		return nil, errors.New("unsupported MJobs dispatch identity")
	}
	account, ok, err := g.store.GetSessionAgentAccount(ctx, id, domain.AgentAccountProviderCodex)
	if err != nil || !ok || account != mjobsAccountID {
		return nil, errors.New("MJobs API account binding unavailable or changed")
	}
	unrestricted, err := g.limitsMode()
	if err != nil {
		return nil, err
	}
	if err = g.budgetWithMode(ctx, unrestricted); err != nil {
		return nil, err
	}
	if g.reserved[id] {
		return nil, errors.New("session admission already reserved")
	}
	rows, err := g.store.ListSessions(ctx, mjobsProjectID)
	if err != nil {
		return nil, errors.New("project capacity unavailable")
	}
	goals, err := g.activeGoals(ctx)
	if err != nil {
		return nil, errors.New("native goal capacity inventory unavailable")
	}
	active := map[domain.SessionID]bool{}
	for _, row := range rows {
		if row.Kind != domain.KindWorker || row.IsTerminated {
			continue
		}
		if row.Activity.State == domain.ActivityActive || goals[row.Metadata.ProviderConversationID] || g.reserved[row.ID] || (g.pending != nil && g.pending(row.ID)) {
			active[row.ID] = true
		}
	}
	if !unrestricted && ((record.Kind == domain.KindWorker && !active[id] && len(active) >= 8) || len(active) > 8) {
		return nil, fmt.Errorf("MJobs worker admission capacity reached (%d/8)", len(active))
	}
	g.reserved[id] = true
	var once sync.Once
	return func() { once.Do(func() { g.mu.Lock(); delete(g.reserved, id); g.mu.Unlock() }) }, nil
}
func (g *mjobsAdmission) Authorize(ctx context.Context, projectID string) error {
	if projectID != string(mjobsProjectID) {
		return errors.New("campaign admission project mismatch")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	unrestricted, err := g.limitsMode()
	if err != nil {
		return err
	}
	if err = g.budgetWithMode(ctx, unrestricted); err != nil {
		return err
	}
	rows, err := g.store.ListSessions(ctx, mjobsProjectID)
	if err != nil {
		return errors.New("project capacity unavailable")
	}
	goals, err := g.activeGoals(ctx)
	if err != nil {
		return errors.New("native goal capacity unavailable")
	}
	count := 0
	for _, row := range rows {
		if row.Kind == domain.KindWorker && !row.IsTerminated && (row.Activity.State == domain.ActivityActive || goals[row.Metadata.ProviderConversationID] || g.reserved[row.ID] || (g.pending != nil && g.pending(row.ID))) {
			count++
		}
	}
	if !unrestricted && count > 8 {
		return fmt.Errorf("MJobs active or reserved native worker capacity exceeds 8 (%d)", count)
	}
	return nil
}
func (g *mjobsAdmission) ValidateBinding(ctx context.Context, id domain.SessionID) error {
	record, found, err := g.store.GetSession(ctx, id)
	if err != nil || !found || record.ProjectID != mjobsProjectID || record.IsTerminated || record.Harness != domain.HarnessCodex || domain.NormalizeSessionMode(record.Mode) != domain.SessionModeChat {
		return errors.New("MJobs session admission identity unavailable")
	}
	a, ok, err := g.store.GetSessionAgentAccount(ctx, id, domain.AgentAccountProviderCodex)
	if err != nil || !ok || a != mjobsAccountID {
		return errors.New("MJobs session account binding changed")
	}
	return nil
}

// A provider change is not an implicit authorization to interrupt the managed
// fleet. Same-provider Luna settings may be adjusted without a forced restart.
func (g *mjobsAdmission) ValidateProviderSwitch(ctx context.Context, id domain.SessionID, req domain.ProviderSwitchRequest) error {
	rec, found, err := g.store.GetSession(ctx, id)
	if err != nil || !found {
		return errors.New("provider switch identity unavailable")
	}
	if rec.ProjectID != mjobsProjectID {
		return nil
	}
	if rec.IsTerminated {
		return errors.New("session terminated")
	}
	// Explicit operator-requested fallback: only the current sole Hydrogen
	// terminal orchestrator may hand over to Luna Medium on the verified
	// isolated API account. The native TUI switch owns stop/rollback.
	if rec.Kind == domain.KindOrchestrator && rec.Harness == domain.HarnessAgy &&
		rec.Metadata.Model == "gemini-4-hydrogen-medium" &&
		domain.NormalizeSessionMode(rec.Mode) == domain.SessionModeTUI &&
		rec.MovedTo == nil && rec.HibernatedAt == nil &&
		req.TargetHarness == domain.HarnessCodex && req.Model == "gpt-6-luna" &&
		req.Effort == "medium" && !req.FastMode && !req.Ultracode &&
		req.PermissionMode == "" && req.AutoCompactWindow == "" {
		rows, err := g.store.ListSessions(ctx, mjobsProjectID)
		if err != nil {
			return errors.New("leadership inventory unavailable")
		}
		count := 0
		for _, row := range rows {
			if row.ProjectID == mjobsProjectID && row.Kind == domain.KindOrchestrator && !row.IsTerminated && row.MovedTo == nil {
				count++
			}
		}
		if count != 1 {
			return errors.New("fallback requires exactly one non-terminated orchestrator")
		}
		account, ok, err := g.store.GetSessionAgentAccount(ctx, id, domain.AgentAccountProviderCodex)
		if err != nil || !ok || account != mjobsAccountID {
			return errors.New("fallback target API account binding unavailable")
		}
		return g.Authorize(ctx, string(mjobsProjectID))
	}
	if req.TargetHarness != domain.HarnessCodex || rec.Harness != domain.HarnessCodex || req.Force || req.FastMode || (req.Model != "" && req.Model != "gpt-6-luna") || (req.Effort != "" && req.Effort != "medium" && req.Effort != "high") {
		return &domain.ProviderSwitchError{Kind: domain.ProviderSwitchRefusalUnsupported, Detail: "isolated MJobs requires non-forced Codex Luna Medium/High; cross-provider or forced handoff requires qualified maintenance"}
	}
	return nil
}

// ValidateFleetLeaderBinding permits the explicitly selected Codex fallback
// only on the same isolated metered API account. It does not relax worker
// admission, create a leader, or authorize a provider switch.
func (g *mjobsAdmission) ValidateFleetLeaderBinding(ctx context.Context, id domain.SessionID) error {
	rec, found, err := g.store.GetSession(ctx, id)
	if err != nil || !found || rec.ProjectID != mjobsProjectID || rec.IsTerminated || rec.MovedTo != nil || rec.Kind != domain.KindOrchestrator || rec.Harness != domain.HarnessCodex || rec.Metadata.Model != "gpt-6-luna" || rec.Metadata.Effort != "medium" {
		return errors.New("fallback leader identity not verified")
	}
	a, ok, err := g.store.GetSessionAgentAccount(ctx, id, domain.AgentAccountProviderCodex)
	if err != nil || !ok || a != mjobsAccountID {
		return errors.New("fallback leader API account binding changed")
	}
	return nil
}
