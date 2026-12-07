//go:build !windows

package sessionarchive

import (
	"fmt"
	"os"
)

func validatePrivateJournalDirectory(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("journal directory must exclude group and other access")
	}
	return nil
}
