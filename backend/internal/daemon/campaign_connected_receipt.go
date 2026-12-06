package daemon

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	aoprocess "github.com/aoagents/agent-orchestrator/backend/internal/process"
)

// ConnectedReceiptAuthority returns the verified same-run report hash or
// rejects the proposed ledger. Its executable configuration is host-owned.
type ConnectedReceiptAuthority func(ctx context.Context, projectRoot, ledgerRelative, ledgerHash, sourceRevision, runID string) (string, error)

func configuredConnectedReceiptAuthority() ConnectedReceiptAuthority {
	python := os.Getenv("AO_MJ292_RECEIPT_PYTHON")
	script := os.Getenv("AO_MJ292_RECEIPT_AUTHORITY")
	pin := os.Getenv("AO_MJ292_RECEIPT_AUTHORITY_SHA256")
	if !filepath.IsAbs(python) || !filepath.IsAbs(script) || !validConnectedReceiptHash(pin) {
		return nil
	}
	return func(ctx context.Context, root, ledger, ledgerHash, source, run string) (string, error) {
		raw, err := os.ReadFile(script)
		if err != nil || len(raw) > 256*1024 || sha256Hex(raw) != pin {
			return "", errors.New("connected receipt authority digest did not match its host configuration")
		}
		verifyCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		cmd := aoprocess.CommandContext(verifyCtx, python, "-I", "-B", "-", "--project", root, "--ledger", ledger, "--source", source, "--run", run)
		cmd.Dir = root
		cmd.Stdin = bytes.NewReader(raw)
		body, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("connected receipt authority rejected the evidence: %.600s", strings.TrimSpace(string(body)))
		}
		return validateConnectedAuthorityOutput(body, ledgerHash, source, run)
	}
}

func validateConnectedAuthorityOutput(body []byte, ledgerHash, source, run string) (string, error) {
	var result struct {
		LedgerSHA256        string `json:"ledger_sha256"`
		JourneyReportSHA256 string `json:"journey_report_sha256"`
		SourceRevision      string `json:"source_revision"`
		ConnectedRunID      string `json:"connected_run_id"`
		VerifiedSteps       []int  `json:"verified_steps"`
	}
	if len(body) > 16*1024 || json.Unmarshal(body, &result) != nil ||
		result.LedgerSHA256 != ledgerHash || result.SourceRevision != source ||
		result.ConnectedRunID != run || !validConnectedReceiptHash(result.JourneyReportSHA256) || len(result.VerifiedSteps) != 60 {
		return "", errors.New("connected authority result does not match the selected source, run, and ledger")
	}
	for idx, step := range result.VerifiedSteps {
		if step != idx+1 {
			return "", errors.New("connected authority did not return all 60 distinct steps in order")
		}
	}
	return result.JourneyReportSHA256, nil
}

func validConnectedReceiptHash(value string) bool {
	_, err := hex.DecodeString(value)
	return len(value) == 64 && err == nil && value == strings.ToLower(value)
}
