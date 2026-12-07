// ao-maintenance is intentionally separate from the ordinary online AO CLI.
// It imports no daemon, transport, provider, workspace, or session-manager
// assembly. Read docs/maintenance/offline-session-archive.md before use.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/sessionarchive"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// Set from the committed source in the qualification build, never from a
// running daemon's reported version or a mutable branch name.
var implementationCommit = "uncommitted-unqualified"

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout); err != nil {
		_ = json.NewEncoder(os.Stderr).Encode(map[string]any{"ok": false, "error": err.Error()})
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, input io.Reader, output io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("use inspect --data-dir PATH, version, or hold --request FILE --journal-dir PRIVATE_DIRECTORY")
	}
	encoder := json.NewEncoder(output)
	switch args[0] {
	case "inspect-processes":
		if len(args) != 1 {
			return fmt.Errorf("inspect-processes takes no arguments")
		}
		processes, err := sessionarchive.InspectProcesses(ctx)
		if err != nil {
			return err
		}
		return encoder.Encode(map[string]any{"readOnly": true, "processes": processes, "classificationRequired": true})
	case "version":
		return encoder.Encode(map[string]any{"format": sessionarchive.Format, "baseSourceCommit": sessionarchive.SourceCommit, "implementationCommit": implementationCommit, "qualifiedSchema": sessionarchive.QualifiedSchema, "committedBuild": implementationCommit != "uncommitted-unqualified", "reviewedRequestRequired": true, "automaticLiveApply": false})
	case "inspect":
		flags := flag.NewFlagSet("inspect", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		data := flags.String("data-dir", "", "existing data directory")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *data == "" || flags.NArg() != 0 {
			return fmt.Errorf("inspect requires only --data-dir")
		}
		version, digest, err := sqlite.MaintenanceSchema(ctx, *data)
		if err != nil {
			return err
		}
		identity, err := sessionarchive.DatabaseIdentity(*data)
		if err != nil {
			return err
		}
		return encoder.Encode(map[string]any{"readOnly": true, "migrationVersion": version, "schemaSha256": digest, "databaseIdentity": identity, "matchesQualifiedPrimarySchema": digest == sessionarchive.QualifiedSchema})
	case "hold":
		flags := flag.NewFlagSet("hold", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		requestFile := flags.String("request", "", "private reviewed request JSON")
		journal := flags.String("journal-dir", "", "existing private receipt directory outside the source")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *requestFile == "" || *journal == "" || flags.NArg() != 0 {
			return fmt.Errorf("hold requires only --request and --journal-dir")
		}
		if implementationCommit == "uncommitted-unqualified" {
			return fmt.Errorf("hold requires a committed qualification build")
		}
		f, err := os.Open(*requestFile)
		if err != nil {
			return err
		}
		var request sessionarchive.Request
		err = decodeStrict(f, &request)
		_ = f.Close()
		if err != nil {
			return err
		}
		guard, err := sessionarchive.Open(ctx, request, *journal)
		if err != nil {
			return err
		}
		// Deliberately no deferred Release: transport EOF or a malformed command
		// must not silently give source ownership back to a legacy launcher.
		return serve(ctx, guard, input, output)
	default:
		return fmt.Errorf("unknown maintenance command")
	}
}

type command struct {
	Method      string                      `json:"method"`
	PlanID      string                      `json:"planId,omitempty"`
	SessionID   domain.SessionID            `json:"sessionId,omitempty"`
	SessionIDs  []domain.SessionID          `json:"sessionIds,omitempty"`
	OperationID string                      `json:"operationId,omitempty"`
	Proof       sessionarchive.EvidenceFile `json:"proof,omitempty"`
}

type maintenanceGuard interface {
	Status(context.Context) (sessionarchive.Status, error)
	Plan(context.Context, []domain.SessionID) (sessionarchive.Plan, error)
	Apply(context.Context, string, domain.SessionID, string) (sessionarchive.Result, error)
	Verify(context.Context, string) (sessionarchive.Result, error)
	Rollback(context.Context, string) (sessionarchive.Result, error)
	PlanDuplicate(context.Context, sessionarchive.EvidenceFile) (sessionarchive.QueuePlan, error)
	CancelDuplicate(context.Context, string, string) (sessionarchive.Result, error)
	Release() error
}

func serve(ctx context.Context, guard maintenanceGuard, input io.Reader, output io.Writer) error {
	encoder := json.NewEncoder(output)
	status, err := guard.Status(ctx)
	if err != nil {
		if writeErr := encoder.Encode(map[string]any{"ok": false, "event": "OWNERSHIP_HELD_STATUS_UNAVAILABLE", "status": status, "error": err.Error()}); writeErr != nil {
			return holdOnTransportLoss(ctx, guard, nil)
		}
	} else if err := encoder.Encode(map[string]any{"ok": true, "event": "OWNERSHIP_HELD", "status": status}); err != nil {
		return holdOnTransportLoss(ctx, guard, nil)
	}
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		var cmd command
		if err := decodeStrict(bytes.NewReader(scanner.Bytes()), &cmd); err != nil {
			if err := encoder.Encode(map[string]any{"ok": false, "error": "invalid command JSON"}); err != nil {
				return holdOnTransportLoss(ctx, guard, nil)
			}
			continue
		}
		var result any
		var actionErr error
		switch cmd.Method {
		case "status":
			result, actionErr = guard.Status(ctx)
		case "plan":
			result, actionErr = guard.Plan(ctx, cmd.SessionIDs)
		case "archive":
			result, actionErr = guard.Apply(ctx, cmd.PlanID, cmd.SessionID, cmd.OperationID)
		case "verify", "recover":
			result, actionErr = guard.Verify(ctx, cmd.OperationID)
		case "rollback":
			result, actionErr = guard.Rollback(ctx, cmd.OperationID)
		case "plan-exact-duplicate":
			result, actionErr = guard.PlanDuplicate(ctx, cmd.Proof)
		case "cancel-exact-duplicate":
			result, actionErr = guard.CancelDuplicate(ctx, cmd.PlanID, cmd.OperationID)
		case "release":
			actionErr = guard.Release()
			if actionErr == nil {
				return encoder.Encode(map[string]any{"ok": true, "event": "OWNERSHIP_RELEASED", "launcherFenceStillRequired": true})
			}
		default:
			actionErr = fmt.Errorf("unknown maintenance method")
		}
		if actionErr != nil {
			err = encoder.Encode(map[string]any{"ok": false, "method": cmd.Method, "error": actionErr.Error()})
		} else {
			err = encoder.Encode(map[string]any{"ok": true, "method": cmd.Method, "result": result})
		}
		if err != nil {
			return holdOnTransportLoss(ctx, guard, nil)
		}
	}
	return holdOnTransportLoss(ctx, guard, encoder)
}

func holdOnTransportLoss(ctx context.Context, guard maintenanceGuard, encoder *json.Encoder) error {
	// An idle goroutine alone does not retain os.File: its finalizer would close
	// daemon.lock if the guard became unreachable while this process stayed up.
	defer func() { runtime.KeepAlive(guard) }()
	if encoder != nil {
		_ = encoder.Encode(map[string]any{"ok": false, "event": "TRANSPORT_CLOSED_OWNERSHIP_RETAINED", "automaticRelease": false, "at": time.Now().UTC()})
	}
	// No TTL or EOF-driven release. A process crash still ends the OS lock; the
	// independent launcher fence is required throughout recovery.
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C: // keep the guard alive; no expiry or automatic work
		}
	}
}

func decodeStrict(input io.Reader, out any) error {
	data, err := io.ReadAll(io.LimitReader(input, (8<<20)+1))
	if err != nil {
		return err
	}
	if len(data) > 8<<20 {
		return fmt.Errorf("JSON input exceeds the size limit")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return fmt.Errorf("unexpected trailing JSON")
	}
	return nil
}
