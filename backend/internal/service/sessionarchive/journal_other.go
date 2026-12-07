//go:build !windows

package sessionarchive

import "os"

func syncJournalDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
