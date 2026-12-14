//go:build darwin || linux

package agent

import (
	"context"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"syscall"
	"time"
)

func brewPrefixOwnerUsername(brewPrefix string) string {
	st, err := os.Stat(brewPrefix)
	if err != nil {
		return ""
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || sys.Uid == 0 {
		return ""
	}
	u, err := user.LookupId(strconv.Itoa(int(sys.Uid)))
	if err != nil {
		return ""
	}
	return u.Username
}

func runBrewUpdatePlatform(ctx context.Context, env brewEnv) (string, int64, error) {
	if env.brewBin == "" {
		return "", 0, os.ErrNotExist
	}
	// Homebrew refuses running as root (UID 0). When bp-agent runs as LaunchDaemon root,
	// drop privileges to the Homebrew prefix owner via sudo -u -H so `brew update` succeeds cleanly.
	if os.Geteuid() == 0 {
		if owner := brewPrefixOwnerUsername(env.brewPrefix); owner != "" {
			start := time.Now()
			cctx, cancel := context.WithTimeout(ctx, 110*time.Second)
			defer cancel()
			cmd := exec.CommandContext(cctx, "sudo", "-u", owner, "-H", env.brewBin, "update")
			out, err := cmd.CombinedOutput()
			return string(out), time.Since(start).Milliseconds(), err
		}
	}
	return runPkgCmd(ctx, env.brewBin, "update")
}
