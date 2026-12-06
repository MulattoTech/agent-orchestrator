package daemon

import (
	"context"
	"testing"
	"time"
)

func TestMjobsFleetGitHubCacheAndBackoff(t *testing.T) {
	c := fleetGitHubCache{}
	now := time.Now()
	calls := 0
	fail := false
	run := func(_ context.Context, args ...string) ([]byte, error) {
		calls++
		if fail {
			return nil, errFleetRateLimited
		}
		return []byte("[]"), nil
	}
	if _, _, _, e := c.read(context.Background(), now, run); e != nil || calls != 2 {
		t.Fatal("initial read", e, calls)
	}
	if _, _, _, e := c.read(context.Background(), now.Add(time.Minute), run); e != nil || calls != 2 {
		t.Fatal("cache missed", e, calls)
	}
	fail = true
	if _, _, _, e := c.read(context.Background(), now.Add(3*time.Minute), run); e == nil {
		t.Fatal("stale data accepted")
	}
	n := calls
	if _, _, _, e := c.read(context.Background(), now.Add(4*time.Minute), run); e == nil || calls != n {
		t.Fatal("backoff ignored")
	}
}
