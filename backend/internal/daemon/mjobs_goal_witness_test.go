package daemon

import (
	"context"
	"database/sql"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/google/uuid"
	"os"
	"path/filepath"
	"testing"
)

func TestNativeGoalWitnessReadOnly(t *testing.T) {
	home := t.TempDir()
	id := uuid.NewString()
	db, err := sql.Open("sqlite", filepath.Join(home, "goals_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("CREATE TABLE thread_goals(thread_id TEXT PRIMARY KEY,goal_id TEXT,objective TEXT,status TEXT); INSERT INTO thread_goals VALUES('thread','" + id + "','objective','active')")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	w, found, err := readNativeGoalWitness(context.Background(), home, "thread")
	if err != nil || !found || w.ID != id || w.Status != "active" {
		t.Fatalf("bad witness %v %v %v", w, found, err)
	}
	_, found, err = readNativeGoalWitness(context.Background(), home, "missing")
	if err != nil || found {
		t.Fatal("missing goal not distinguished")
	}
	a, err := readNativeActiveGoals(context.Background(), home)
	if err != nil || !a["thread"] {
		t.Fatal("active inventory failed")
	}
	ro, err := openNativeGoalWitness(home)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, err = ro.Exec("DELETE FROM thread_goals"); err == nil {
		t.Fatal("read-only witness accepted mutation")
	}
}
func TestNativeGoalWitnessLiveRead(t *testing.T) {
	home := os.Getenv("AO_NATIVE_GOAL_WITNESS_TEST_HOME")
	if home == "" {
		t.Skip("no read-only live witness fixture")
	}
	a, err := readNativeActiveGoals(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("read-only native active goal inventory: %d", len(a))
	for thread := range a {
		w, found, err := readNativeGoalWitness(context.Background(), home, thread)
		if err != nil || !found || w.ID == "" {
			t.Fatal("native witness failed")
		}
		break
	}
}
func TestMjobsAdmissionCountsAutonomousGoalReservations(t *testing.T) {
	g, s, _ := admissionFixture(t)
	for i := 0; i < 8; i++ {
		s.rows[i].Metadata.ProviderConversationID = string(s.rows[i].ID)
		s.rows[i].Activity.State = domain.ActivityExited
	}
	g.activeGoals = func(context.Context) (map[string]bool, error) {
		a := map[string]bool{}
		for i := 0; i < 8; i++ {
			a[string(s.rows[i].ID)] = true
		}
		return a, nil
	}
	if _, err := g.Admit(context.Background(), "worker-8"); err == nil {
		t.Fatal("ninth potential native continuation admitted")
	}
	r, err := g.Admit(context.Background(), "worker-0")
	if err != nil {
		t.Fatal(err)
	}
	r()
}
