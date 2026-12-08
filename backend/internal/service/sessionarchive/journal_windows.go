//go:build windows

package sessionarchive

// os.File.Sync uses FlushFileBuffers on Windows. Opening a directory as an
// ordinary Go file for Sync is not supported. Every record is flushed before a
// database mutation; an interrupted create remains a recovery hold.
func syncJournalDirectory(string) error { return nil }
