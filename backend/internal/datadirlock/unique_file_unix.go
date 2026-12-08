//go:build linux || darwin

package datadirlock

import (
 "fmt"
 "os"
 "syscall"
)

func fileLinkCount(_ *os.File, info os.FileInfo) (uint64, error) {
 stat, ok := info.Sys().(*syscall.Stat_t)
 if !ok { return 0, fmt.Errorf("link-count identity is unsupported") }
 return uint64(stat.Nlink), nil
}
