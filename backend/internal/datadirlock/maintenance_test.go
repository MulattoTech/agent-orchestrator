package datadirlock

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func maintenanceSupportedPlatform(t *testing.T) {
	t.Helper()
	switch runtime.GOOS {
	case "windows", "linux", "darwin":
	default:
		t.Skip("maintenance deliberately refuses platforms without link-count proof")
	}
}

func TestMaintenanceOwnershipTokenIdentity(t *testing.T) {
	maintenanceSupportedPlatform(t)
	dir := t.TempDir()
	held, err := Acquire(context.Background(), dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Release() })
	if !held.HoldsDirectory(dir) {
		t.Fatal("held token did not prove its own directory")
	}
	if held.HoldsDirectory(t.TempDir()) {
		t.Fatal("token proved ownership of an unrelated directory")
	}
	var missing *Lock
	if missing.HoldsDirectory(dir) {
		t.Fatal("nil token proved ownership")
	}
	named, err := AcquireNamed(context.Background(), dir, "separate-operation.lock", 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = named.Release() })
	if named.HoldsDirectory(dir) {
		t.Fatal("a different operation lock proved daemon ownership")
	}
	// The PID text is diagnostic; changing it cannot replace OS ownership.
	if err := os.WriteFile(filepath.Join(dir, lockFileName), []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !held.HoldsDirectory(dir) {
		t.Fatal("diagnostic PID text changed ownership")
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	if held.HoldsDirectory(dir) {
		t.Fatal("released token still proved ownership")
	}
}

func TestMaintenanceOwnershipRejectsReplacedDirectory(t *testing.T) {
	maintenanceSupportedPlatform(t)
	root := t.TempDir()
	dir := filepath.Join(root, "data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	held, err := Acquire(context.Background(), dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Release() })
	if err := os.Rename(dir, filepath.Join(root, "original-data")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("Windows denied replacement while the real lock handle is open: %v", err)
		}
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	replacement, err := Acquire(context.Background(), dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = replacement.Release() })
	if !replacement.HoldsDirectory(dir) {
		t.Fatal("replacement token did not own its actual directory")
	}
	if held.HoldsDirectory(dir) {
		t.Fatal("old token accepted a replaced directory while a contender owns its new lock")
	}
}

func TestMaintenanceOwnershipRejectsReplacedLockFile(t *testing.T) {
	maintenanceSupportedPlatform(t)
	dir := t.TempDir()
	held, err := Acquire(context.Background(), dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Release() })
	oldPath := filepath.Join(dir, lockFileName)
	if err := os.Rename(oldPath, oldPath+".original"); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("Windows denied replacement while the real lock handle is open: %v", err)
		}
		t.Fatal(err)
	}
	replacement, err := Acquire(context.Background(), dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = replacement.Release() })
	if !replacement.HoldsDirectory(dir) {
		t.Fatal("replacement token did not own the actual lock file")
	}
	if held.HoldsDirectory(dir) {
		t.Fatal("old token accepted a different file at daemon.lock")
	}
}

func TestMaintenanceUniqueFileRejectsHardLinkAliases(t *testing.T) {
	maintenanceSupportedPlatform(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "ao.db")
	if err := os.WriteFile(path, []byte("synthetic fixture only"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateUniqueFile(path); err != nil {
		t.Fatalf("unique regular file rejected: %v", err)
	}
	alias := filepath.Join(dir, "other-database-path")
	if err := os.Link(path, alias); err != nil {
		t.Fatalf("create native hard-link fixture: %v", err)
	}
	for _, candidate := range []string{path, alias} {
		if err := ValidateUniqueFile(candidate); err == nil {
			t.Fatalf("accepted database with another hard-link name: %s", candidate)
		}
	}
	if err := ValidateUniqueFile(dir); err == nil {
		t.Fatal("accepted a directory as a database file")
	}
	if err := ValidateUniqueFile(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("accepted a missing file")
	}
}

func TestMaintenanceOwnershipRejectsHardLinkedLockFile(t *testing.T) {
	maintenanceSupportedPlatform(t)
	dir := t.TempDir()
	path := filepath.Join(dir, lockFileName)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, filepath.Join(t.TempDir(), "another-lock")); err != nil {
		t.Fatalf("create native hard-linked lock fixture: %v", err)
	}
	held, err := Acquire(context.Background(), dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Release() })
	if held.HoldsDirectory(dir) {
		t.Fatal("a hard-linked lock file proved unique maintenance ownership")
	}
}

func TestMaintenanceUniqueFileRejectsSymbolicLink(t *testing.T) {
	maintenanceSupportedPlatform(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "ao.db")
	if err := os.WriteFile(path, []byte("synthetic fixture only"), 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "database-alias")
	if err := os.Symlink(path, alias); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("Windows symlink privilege is unavailable: %v", err)
		}
		t.Fatal(err)
	}
	if err := ValidateUniqueFile(alias); err == nil {
		t.Fatal("accepted symbolic-link database alias")
	}
}

// The helper runs only inside the deliberately spawned test process, never AO.
// It holds the real OS lock until the parent explicitly sends release.
func TestMaintenanceOwnershipChildProcess(t *testing.T) {
	if os.Getenv("AO_MAINTENANCE_LOCK_TEST_CHILD") != "1" {
		return
	}
	dir := os.Getenv("AO_MAINTENANCE_LOCK_TEST_DIR")
	held, err := Acquire(context.Background(), dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	if !held.HoldsDirectory(dir) {
		t.Fatal("child acquired a lock without a valid ownership token")
	}
	fmt.Println("maintenance-lock-ready")
	scanner := bufio.NewScanner(os.Stdin)
	if !scanner.Scan() || scanner.Text() != "release" {
		t.Fatal("child requires explicit release; unexpected control input or EOF")
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	fmt.Println("maintenance-lock-released")
}

func TestMaintenanceOwnershipRealProcessContention(t *testing.T) {
	maintenanceSupportedPlatform(t)
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMaintenanceOwnershipChildProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		"AO_MAINTENANCE_LOCK_TEST_CHILD=1",
		"AO_MAINTENANCE_LOCK_TEST_DIR="+dir,
		"AO_RUN_FILE="+filepath.Join(dir, "different-running.json"),
		"AO_PORT=59999")
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		_ = stdin.Close()
		cancel()
		if !waited {
			_ = cmd.Wait()
		}
	})
	reader := bufio.NewReader(stdout)
	readLine := func() string {
		t.Helper()
		type result struct {
			line string
			err  error
		}
		done := make(chan result, 1)
		go func() {
			line, err := reader.ReadString('\n')
			done <- result{line, err}
		}()
		select {
		case got := <-done:
			if got.err != nil {
				t.Fatalf("read child acknowledgement: %v", got.err)
			}
			return strings.TrimSpace(got.line)
		case <-ctx.Done():
			t.Fatal("timed out waiting for the isolated lock test child")
			return ""
		}
	}
	if got := readLine(); got != "maintenance-lock-ready" {
		t.Fatalf("unexpected child acknowledgement %q", got)
	}
	contender, err := Acquire(context.Background(), dir, 0)
	if contender != nil {
		_ = contender.Release()
	}
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("concurrent process lock result = %v, want ErrLocked", err)
	}
	if _, err := fmt.Fprintln(stdin, "release"); err != nil {
		t.Fatal(err)
	}
	if got := readLine(); got != "maintenance-lock-released" {
		t.Fatalf("unexpected child release acknowledgement %q", got)
	}
	waitErr := cmd.Wait()
	waited = true
	if waitErr != nil {
		t.Fatalf("isolated lock child failed: %v", waitErr)
	}
	next, err := Acquire(context.Background(), dir, 0)
	if err != nil {
		t.Fatalf("lock did not become available after explicit child release: %v", err)
	}
	t.Cleanup(func() { _ = next.Release() })
	if !next.HoldsDirectory(dir) {
		t.Fatal("new owner did not prove the released directory")
	}
}
