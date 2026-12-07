//go:build linux || darwin

package sessionarchive

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/aoagents/agent-orchestrator/backend/internal/datadirlock"
)

func DatabaseIdentity(dataDir string) (string, error) {
	path := filepath.Join(dataDir, "ao.db")
	if err := datadirlock.ValidateUniqueFile(path); err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("database file identity is unavailable")
	}
	return fmt.Sprintf("unix:%d:%d", stat.Dev, stat.Ino), nil
}
