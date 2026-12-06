package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type admissionFakeStore struct {
	rows         []domain.SessionRecord
	account      string
	cost         int64
	missingUsage bool
}

func (f *admissionFakeStore) GetSession(_ context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	for _, r := range f.rows {
		if r.ID == id {
			return r, true, nil
		}
	}
	return domain.SessionRecord{}, false, nil
}
func (f *admissionFakeStore) ListSessions(_ context.Context, _ domain.ProjectID) ([]domain.SessionRecord, error) {
	return f.rows, nil
}
func (f *admissionFakeStore) GetSessionAgentAccount(context.Context, domain.SessionID, domain.AgentAccountProvider) (string, bool, error) {
	return f.account, true, nil
}
func (f *admissionFakeStore) AgentAccountUsageSince(context.Context, time.Time) ([]domain.AgentAccountUsage, error) {
	if f.missingUsage {
		return nil, nil
	}
	return []domain.AgentAccountUsage{{AccountID: mjobsAccountID, CostNanos: f.cost}, {AccountID: "other", CostNanos: 999999999999}}, nil
}
func admissionFixture(t *testing.T) (*mjobsAdmission, *admissionFakeStore, *mjobsBudget) {
	t.Helper()
	s := &admissionFakeStore{account: mjobsAccountID, cost: 100}
	for i := 0; i < 20; i++ {
		s.rows = append(s.rows, domain.SessionRecord{ID: domain.SessionID(fmt.Sprintf("worker-%d", i)), ProjectID: mjobsProjectID, Kind: domain.KindWorker, Harness: domain.HarnessCodex, Mode: domain.SessionModeChat, Activity: domain.Activity{State: domain.ActivityIdle}})
	}
	g := newMjobsAdmission(s, t.TempDir(), mjobsCodexDir, nil)
	now := time.Now().UTC()
	key := sha256.Sum256([]byte("fixture-only"))
	p := &mjobsBudget{ProjectID: "mjobs", AccountID: mjobsAccountID, CredentialSHA256: hex.EncodeToString(key[:]), Since: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour), MaxCostNanos: 1000, ReserveNanos: 100}
	g.now = func() time.Time { return now }
	g.activeGoals = func(context.Context) (map[string]bool, error) { return map[string]bool{}, nil }
	g.readFile = func(f string) ([]byte, error) {
		switch filepath.Base(f) {
		case "mjobs-admission-unrestricted.json":
			return os.ReadFile(f)
		case "auth.json":
			return []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"fixture-only"}`), nil
		case "mjobs-admission-budget.json":
			return json.Marshal(p)
		default:
			return nil, errors.New("unexpected path")
		}
	}
	return g, s, p
}
func TestMjobsAdmissionSerializesConcurrentReservations(t *testing.T) {
	g, _, _ := admissionFixture(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	success := make(chan func(), 20)
	for i := 0; i < 20; i++ {
		wg.Go(func() {
			release, err := g.Admit(ctx, domain.SessionID(fmt.Sprintf("worker-%d", i)))
			if err == nil {
				success <- release
			}
		})
	}
	wg.Wait()
	close(success)
	if len(success) != 8 {
		t.Fatalf("admitted %d, expected 8", len(success))
	}
	for release := range success {
		release()
	}
	release, err := g.Admit(ctx, "worker-19")
	if err != nil {
		t.Fatal(err)
	}
	release()
}
func TestMjobsAdmissionCountsPendingAndActive(t *testing.T) {
	g, s, _ := admissionFixture(t)
	for i := 0; i < 7; i++ {
		s.rows[i].Activity.State = domain.ActivityActive
	}
	g.pending = func(id domain.SessionID) bool { return id == "worker-7" }
	if _, err := g.Admit(context.Background(), "worker-8"); err == nil {
		t.Fatal("accepted ninth worker")
	}
}
func TestMjobsAdmissionBudgetAndAccountFailClosed(t *testing.T) {
	g, s, p := admissionFixture(t)
	ctx := context.Background()
	p.CredentialSHA256 = "wrong"
	if _, e := g.Admit(ctx, "worker-0"); e == nil {
		t.Fatal("wrong key accepted")
	}
	key := sha256.Sum256([]byte("fixture-only"))
	p.CredentialSHA256 = hex.EncodeToString(key[:])
	s.cost = 900
	if _, e := g.Admit(ctx, "worker-0"); e == nil {
		t.Fatal("reserve exceeded")
	}
	s.cost = 100
	s.missingUsage = true
	if _, e := g.Admit(ctx, "worker-0"); e == nil {
		t.Fatal("missing cost coverage accepted")
	}
	s.missingUsage = false
	s.account = "wrong"
	if _, e := g.Admit(ctx, "worker-0"); e == nil {
		t.Fatal("wrong account accepted")
	}
	s.account = mjobsAccountID
	p.ExpiresAt = g.now().Add(-time.Second)
	if e := g.Authorize(ctx, "mjobs"); e == nil {
		t.Fatal("expired policy accepted")
	}
}

func TestMjobsUnrestrictedModePersistentAndReversible(t *testing.T) {
	g, s, p := admissionFixture(t)
	ctx := context.Background()
	p.ExpiresAt = g.now().Add(-time.Hour)
	s.cost = 999999
	if _, err := g.Admit(ctx, "worker-0"); err == nil {
		t.Fatal("expired budget unexpectedly accepted")
	}
	if err := g.SetLimitsUnrestricted(ctx, true); err != nil {
		t.Fatal(err)
	}
	enabled, err := g.LimitsUnrestricted(ctx)
	if err != nil || !enabled {
		t.Fatal("mode not persisted", err)
	}
	var releases []func()
	for _, r := range s.rows {
		release, e := g.Admit(ctx, r.ID)
		if e != nil {
			t.Fatalf("unrestricted admission %s: %v", r.ID, e)
		}
		releases = append(releases, release)
	}
	if err := g.Authorize(ctx, "mjobs"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Admit(ctx, "worker-0"); err == nil {
		t.Fatal("duplicate reservation allowed")
	}
	for _, release := range releases {
		release()
	}
	s.account = "foreign"
	if _, err := g.Admit(ctx, "worker-0"); err == nil {
		t.Fatal("wrong account allowed")
	}
	s.account = mjobsAccountID
	p.CredentialSHA256 = "wrong"
	if _, err := g.Admit(ctx, "worker-0"); err == nil {
		t.Fatal("wrong credential allowed")
	}
	if err := g.SetLimitsUnrestricted(ctx, false); err != nil {
		t.Fatal(err)
	}
	enabled, err = g.LimitsUnrestricted(ctx)
	if err != nil || enabled {
		t.Fatal("limits not restored", err)
	}
	if _, err := g.Admit(ctx, "worker-0"); err == nil {
		t.Fatal("restored policy did not hold")
	}
}
