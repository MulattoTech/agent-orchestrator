//go:build !windows

package sessionarchive

import (
	"context"
	"fmt"
)

func nativeProcesses(context.Context, Quiescence) ([]ProcessIdentity, error) {
	return nil, fmt.Errorf("native-process proof is not qualified on this platform")
}

func supportedPlatform() bool { return false }
