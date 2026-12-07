package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/datadirlock"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/sessionarchive"
)

type fakeGuard struct {
	releases, writes int
	statusError      error
}

func (f *fakeGuard) Status(context.Context) (sessionarchive.Status, error) {
	return sessionarchive.Status{LockHeld: true}, f.statusError
}
func (f *fakeGuard) Plan(context.Context, []domain.SessionID) (sessionarchive.Plan, error) {
	return sessionarchive.Plan{}, nil
}
func (f *fakeGuard) Apply(context.Context, string, domain.SessionID, string) (sessionarchive.Result, error) {
	f.writes++
	return sessionarchive.Result{}, nil
}
func (f *fakeGuard) Verify(context.Context, string) (sessionarchive.Result, error) {
	return sessionarchive.Result{}, nil
}
func (f *fakeGuard) Rollback(context.Context, string) (sessionarchive.Result, error) {
	f.writes++
	return sessionarchive.Result{}, nil
}
func (f *fakeGuard) PlanDuplicate(context.Context, sessionarchive.EvidenceFile) (sessionarchive.QueuePlan, error) {
	return sessionarchive.QueuePlan{}, nil
}
func (f *fakeGuard) CancelDuplicate(context.Context, string, string) (sessionarchive.Result, error) {
	f.writes++
	return sessionarchive.Result{}, nil
}
func (f *fakeGuard) Release() error { f.releases++; return nil }

func TestMaintenanceCommandTransportNeverReleasesOnEOF(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	f := &fakeGuard{}
	var output bytes.Buffer
	if err := serve(ctx, f, strings.NewReader(""), &output); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("EOF returned before explicit test cancellation: %v", err)
	}
	if f.releases != 0 || f.writes != 0 {
		t.Fatal("transport EOF released ownership or changed source")
	}
	if !strings.Contains(output.String(), "TRANSPORT_CLOSED_OWNERSHIP_RETAINED") {
		t.Fatal("ownership retention was not reported")
	}
}

type brokenOutput struct{}

func (brokenOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestMaintenanceCommandOutputFailureRetainsOwnership(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	f := &fakeGuard{}
	if err := serve(ctx, f, strings.NewReader(""), brokenOutput{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if f.releases != 0 || f.writes != 0 {
		t.Fatal("output failure released ownership")
	}
}

func TestMaintenanceInitialStatusFailureRetainsOwnership(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	f := &fakeGuard{statusError: errors.New("fresh process check changed")}
	var output bytes.Buffer
	if err := serve(ctx, f, strings.NewReader(""), &output); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("initial status error ended ownership: %v", err)
	}
	if f.releases != 0 {
		t.Fatal("initial status failure released source")
	}
	if !strings.Contains(output.String(), "OWNERSHIP_HELD_STATUS_UNAVAILABLE") {
		t.Fatal("initial status failure was not reported as held")
	}
}

func TestMaintenanceDecodeRejectsOversizedValidPrefix(t *testing.T) {
	payload := "{}" + strings.Repeat(" ", 8<<20) + `{"method":"release"}`
	var cmd command
	if err := decodeStrict(strings.NewReader(payload), &cmd); err == nil {
		t.Fatal("oversized prefix was treated as a complete request")
	}
}

func TestMaintenanceCommandSurfaceIsFixedAndReleaseExplicit(t *testing.T) {
	f := &fakeGuard{}
	var output bytes.Buffer
	input := strings.Join([]string{`{"method":"sql","sql":"DELETE FROM sessions"}`, `{"method":"start"}`, `{"method":"release"}`}, "\n")
	if err := serve(context.Background(), f, strings.NewReader(input), &output); err != nil {
		t.Fatal(err)
	}
	if f.releases != 1 || f.writes != 0 {
		t.Fatal("unknown command dispatched a mutation")
	}
	if !strings.Contains(output.String(), "invalid command JSON") || !strings.Contains(output.String(), "unknown maintenance method") || !strings.Contains(output.String(), "OWNERSHIP_RELEASED") {
		t.Fatal(output.String())
	}
}

func TestMaintenanceOrdinaryDaemonCommandsAreUnavailable(t *testing.T) {
	for _, args := range [][]string{{"serve"}, {"session", "kill", "all"}, {"hold", "--force"}, {"inspect", "--data-dir", "missing", "extra"}} {
		var output bytes.Buffer
		if err := run(context.Background(), args, strings.NewReader(""), &output); err == nil {
			t.Fatalf("unsafe/unknown command accepted: %v", args)
		}
	}
}

type realHeldGuard struct {
	fakeGuard
	owner *datadirlock.Lock
}

func (g *realHeldGuard) Release() error { g.fakeGuard.releases++; return g.owner.Release() }

func TestMaintenanceEOFProcessHelper(t *testing.T) {
	dir := os.Getenv("AO_MAINTENANCE_EOF_HELPER")
	if dir == "" {
		return
	}
	lock, err := datadirlock.Acquire(context.Background(), dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for i := 0; i < 5; i++ {
			time.Sleep(20 * time.Millisecond)
			runtime.GC()
		}
		fmt.Fprintln(os.Stdout, "GC_COMPLETED")
	}()
	holder := &realHeldGuard{owner: lock}
	if os.Getenv("AO_MAINTENANCE_EOF_STATUS_ERROR") == "1" {
		holder.fakeGuard.statusError = errors.New("post-open status changed")
	}
	if err := serve(context.Background(), holder, strings.NewReader(""), os.Stdout); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceEOFRealLockSurvivesForcedGC(t *testing.T) {
	for _, statusFailure := range []string{"0", "1"} {
		t.Run("statusFailure-"+statusFailure, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestMaintenanceEOFProcessHelper$")
			cmd.Env = append(os.Environ(), "AO_MAINTENANCE_EOF_HELPER="+dir, "AO_MAINTENANCE_EOF_STATUS_ERROR="+statusFailure)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd.Stderr = os.Stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
			done := make(chan error, 1)
			go func() {
				scanner := bufio.NewScanner(stdout)
				for scanner.Scan() {
					if scanner.Text() == "GC_COMPLETED" {
						done <- nil
						return
					}
				}
				done <- fmt.Errorf("child ended before forced GC: %v", scanner.Err())
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("bounded child startup timed out")
			}
			contender, err := datadirlock.Acquire(context.Background(), dir, 0)
			if err == nil {
				contender.Release()
				t.Fatal("EOF guard was collected and a competing process acquired ownership")
			}
			if !errors.Is(err, datadirlock.ErrLocked) {
				t.Fatalf("expected real held-lock contention, got %v", err)
			}
		})
	}
}
