//go:build !darwin && !linux

package agent

import (
	"context"
	"fmt"
	"runtime"
)

func runBrewUpdatePlatform(_ context.Context, _ brewEnv) (string, int64, error) {
	return "", 0, fmt.Errorf("platform %s does not support brew update", runtime.GOOS)
}
