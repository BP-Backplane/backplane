// Package buildinfo holds compile-time version, commit, and timestamp metadata
// injected via -ldflags across both backplaned and bp-agent binaries.
package buildinfo

// Build-time variables overridden by -ldflags "-X git.itouc.cn/Backplane/backplane/pkg/buildinfo.Version=...".
var (
	Version   = "0.1.0-dev"
	Commit    = ""
	BuildTime = ""
)
