package datadirlock

import (
 "fmt"
 "os"
)

// ValidateUniqueFile refuses link aliases before maintenance acquires a lock or
// opens SQLite. A regular file with two hard links has two possible owner locks.
func ValidateUniqueFile(path string) error {
 info, err := os.Lstat(path)
 if err != nil { return err }
 if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 { return fmt.Errorf("maintenance file is not a regular unlinked file: %s", path) }
 file, err := os.Open(path)
 if err != nil { return err }
 defer file.Close()
 opened, err := file.Stat()
 if err != nil || !os.SameFile(info, opened) { return fmt.Errorf("maintenance file identity changed: %s", path) }
 count, err := fileLinkCount(file, opened)
 if err != nil || count != 1 { return fmt.Errorf("maintenance file link count is not provably one: %s", path) }
 return nil
}
