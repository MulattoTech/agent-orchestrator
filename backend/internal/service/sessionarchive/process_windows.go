//go:build windows

package sessionarchive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// These are the only native harnesses admitted by the qualified primary
// capability. The query is read-only. Unknown relevant owners hold the write;
// unrelated installations require exact PID/start/executable exclusions.
func nativeProcesses(ctx context.Context, proof Quiescence) ([]ProcessIdentity, error) {
	names := map[string]bool{"ao.exe": true, "codex.exe": true, "claude.exe": true, "opencode.exe": true, "amp.exe": true, "node.exe": true}
	for _, owner := range proof.OwnedProcesses {
		names[strings.ToLower(filepath.Base(owner.Executable))] = true
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("cannot prove process quiescence: %w", err)
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	out := []ProcessIdentity{}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.ProcessID == uint32(os.Getpid()) {
			continue
		}
		name := strings.ToLower(windows.UTF16ToString(entry.ExeFile[:]))
		if !names[name] {
			continue
		}
		handle, openErr := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, entry.ProcessID)
		if errors.Is(openErr, windows.ERROR_INVALID_PARAMETER) {
			continue
		}
		if openErr != nil {
			return nil, fmt.Errorf("relevant process %d identity is inaccessible: %w", entry.ProcessID, openErr)
		}
		identity, alive, inspectErr := readProcessIdentity(handle, entry.ProcessID)
		_ = windows.CloseHandle(handle)
		if inspectErr != nil {
			return nil, inspectErr
		}
		if alive {
			out = append(out, identity)
		}
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, fmt.Errorf("process inventory is incomplete: %w", err)
	}
	return out, nil
}

func readProcessIdentity(handle windows.Handle, pid uint32) (ProcessIdentity, bool, error) {
	status, err := windows.WaitForSingleObject(handle, 0)
	if err != nil {
		return ProcessIdentity{}, false, err
	}
	if status == windows.WAIT_OBJECT_0 {
		return ProcessIdentity{}, false, nil
	}
	if status != uint32(windows.WAIT_TIMEOUT) {
		return ProcessIdentity{}, false, fmt.Errorf("unknown process liveness: %d", pid)
	}
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &creation, &exit, &kernel, &user); err != nil {
		return ProcessIdentity{}, false, err
	}
	var name [windows.MAX_LONG_PATH]uint16
	size := uint32(len(name))
	if err := windows.QueryFullProcessImageName(handle, 0, &name[0], &size); err != nil {
		return ProcessIdentity{}, false, err
	}
	return ProcessIdentity{PID: pid, Executable: windows.UTF16ToString(name[:size]), CreatedAt: time.Unix(0, creation.Nanoseconds()).UTC()}, true, nil
}

func supportedPlatform() bool { return true }
