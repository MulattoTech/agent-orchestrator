package datadirlock

import (
 "os"
 "path/filepath"
 "runtime"
 "strings"
)

// HoldsDirectory checks the actual held file and directory identities against
// the current canonical names. The PID text is never an ownership credential.
// Callers must serialize this check and their writes against Release.
func (l *Lock) HoldsDirectory(dataDir string) bool {
 if l == nil || l.file == nil || l.directoryInfo == nil { return false }
 want, err := filepath.Abs(filepath.Clean(dataDir))
 if err != nil { return false }
 real, err := filepath.EvalSymlinks(want)
 if err != nil || !sameMaintenancePath(want, real) { return false }
 got, err := filepath.Abs(filepath.Dir(l.file.Name()))
 if err != nil || filepath.Base(l.file.Name()) != lockFileName || !sameMaintenancePath(got, want) { return false }
 directory, err := os.Stat(want)
 if err != nil || !directory.IsDir() || !os.SameFile(l.directoryInfo, directory) { return false }
 current, err := os.Lstat(filepath.Join(want, lockFileName))
 if err != nil || !current.Mode().IsRegular() || current.Mode()&os.ModeSymlink != 0 { return false }
 held, err := l.file.Stat()
 if err != nil || !os.SameFile(held, current) { return false }
 count, err := fileLinkCount(l.file, held)
 return err == nil && count == 1
}

func sameMaintenancePath(a, b string) bool {
 if runtime.GOOS == "windows" { return strings.EqualFold(a, b) }
 return a == b
}
