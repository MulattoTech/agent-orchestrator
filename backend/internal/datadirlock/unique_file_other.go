//go:build !windows && !linux && !darwin

package datadirlock

import (
 "fmt"
 "os"
)

func fileLinkCount(_ *os.File, _ os.FileInfo) (uint64, error) {
 return 0, fmt.Errorf("maintenance link-count proof is unsupported on this platform")
}
