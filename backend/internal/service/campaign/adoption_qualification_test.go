package campaign

import (
	"context"
	"os"
	"testing"
)

func TestRealAdoptionPlanQualification(t *testing.T) {
	d := os.Getenv("AO_ADOPTION_QUALIFICATION_DIR")
	if d == "" {
		t.Skip("no isolated real-plan fixture")
	}
	s, err := New(d, nil)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.View(context.Background(), "mjobs")
	if err != nil {
		t.Fatal(err)
	}
	if !v.AdoptExisting || v.Mode != Paused || v.EverStarted || v.MaxConcurrentWorkers != 8 || len(v.Workers) == 0 || len(v.Workers) > 40 {
		t.Fatal("unexpected initial adoption policy")
	}
	t.Logf("validated immutable plan, PAUSED, %d workers, %d issues, digest %s", len(v.Workers), len(v.Issues), v.PlanSHA256)
}
