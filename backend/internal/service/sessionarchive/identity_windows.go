//go:build windows

package sessionarchive

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/aoagents/agent-orchestrator/backend/internal/datadirlock"
	"golang.org/x/sys/windows"
)

func DatabaseIdentity(dataDir string) (string, error) {
	path := filepath.Join(dataDir, "ao.db")
	if err := datadirlock.ValidateUniqueFile(path); err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return "", err
	}
	if info.NumberOfLinks != 1 {
		return "", fmt.Errorf("database has multiple file links")
	}
	return fmt.Sprintf("windows:%08x:%08x%08x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow), nil
}
