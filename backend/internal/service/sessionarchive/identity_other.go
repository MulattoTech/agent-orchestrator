//go:build !windows && !linux && !darwin

package sessionarchive

import "fmt"

func DatabaseIdentity(string) (string, error) {
	return "", fmt.Errorf("database identity is unsupported")
}
