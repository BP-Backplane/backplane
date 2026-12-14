package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseAndValidateBrewEnvContent(t *testing.T) {
	raw := `# Custom env
export HOMEBREW_NO_AUTO_UPDATE=1
HOMEBREW_API_DOMAIN=https://mirrors.tuna.tsinghua.edu.cn/homebrew-bottles/api
HOMEBREW_BOTTLE_DOMAIN="https://mirrors.tuna.tsinghua.edu.cn/homebrew-bottles"
`
	entries := ParseBrewEnvContent(raw)
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries, got %d (%+v)", len(entries), entries)
	}
	if entries[0].Name != "HOMEBREW_NO_AUTO_UPDATE" || len(entries[0].URIs) != 0 {
		t.Fatalf("unexpected non-URL entry: %+v", entries[0])
	}
	if entries[1].Name != "HOMEBREW_API_DOMAIN" || len(entries[1].URIs) != 1 || !strings.Contains(entries[1].URIs[0], "tuna") {
		t.Fatalf("unexpected API URL entry: %+v", entries[1])
	}

	if diags := ValidateBrewEnvContent(raw); len(diags) != 0 {
		t.Fatalf("expected valid brew.env, got diagnostics: %+v", diags)
	}

	badDiags := ValidateBrewEnvContent("HOMEBREW_API_DOMAIN=not-a-url\nbad line\n")
	if len(badDiags) != 2 || badDiags[0].Severity != "error" || badDiags[1].Severity != "error" {
		t.Fatalf("expected 2 errors for malformed brew.env, got %+v", badDiags)
	}

	if empty := ParseBrewEnvContent(""); empty == nil || len(empty) != 0 {
		t.Fatalf("expected non-nil empty slice for empty brew.env, got %#v", empty)
	}
}

func TestBrewPreviewAndApplyMirrorPreservesCustomVars(t *testing.T) {
	tmp := t.TempDir()
	envFile := filepath.Join(tmp, "etc", "homebrew", "brew.env")
	if err := os.MkdirAll(filepath.Dir(envFile), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	initial := "# Keep comment\nHOMEBREW_NO_ANALYTICS=1\nHOMEBREW_API_DOMAIN=https://mirrors.aliyun.com/homebrew/homebrew-bottles/api\n"
	if err := os.WriteFile(envFile, []byte(initial), 0o644); err != nil {
		t.Fatalf("write initial brew.env: %v", err)
	}

	env := brewEnv{
		brewBin:     filepath.Join(tmp, "bin", "brew"),
		brewPrefix:  tmp,
		brewEnvFile: envFile,
		goos:        "darwin",
		goarch:      "arm64",
		macProduct:  "macOS",
		macVersion:  "26.6.2",
		runUpdateFn: func(_ context.Context, _ brewEnv) (string, int64, error) {
			return "Already up-to-date.", 15, nil
		},
	}

	b := &brewPkgBackend{}
	snap := b.collectSnapshotWithEnv(context.Background(), env)
	if !snap.Supported || snap.OS.ID != "macos" || len(snap.ActiveMirrors) != 1 || snap.ActiveMirrors[0] != "mirrors.aliyun.com" {
		t.Fatalf("unexpected brew snapshot: %+v", snap)
	}

	res, err := b.applyMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
		PresetID:  "tuna",
		Protocol:  "https",
		RunUpdate: true,
	})
	if err != nil {
		t.Fatalf("apply tuna mirror: %v", err)
	}

	afterBytes, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("read updated brew.env: %v", err)
	}
	after := string(afterBytes)
	if !strings.Contains(after, "HOMEBREW_NO_ANALYTICS=1") {
		t.Fatalf("expected custom env var preserved, got:\n%s", after)
	}
	if !strings.Contains(after, "https://mirrors.tuna.tsinghua.edu.cn/homebrew-bottles/api") {
		t.Fatalf("expected TUNA API mirror written, got:\n%s", after)
	}
	updatedSnap, ok := res["snapshot"].(PkgSourcesSnapshot)
	if !ok || len(updatedSnap.ActiveMirrors) == 0 || updatedSnap.ActiveMirrors[0] != "mirrors.tuna.tsinghua.edu.cn" {
		t.Fatalf("unexpected post-apply snapshot: %+v", res["snapshot"])
	}

	// Switching to official removes mirror keys cleanly while keeping custom vars.
	if _, err := b.applyMirrorWithEnv(context.Background(), env, PkgMirrorRequest{PresetID: "official"}); err != nil {
		t.Fatalf("apply official: %v", err)
	}
	officialBytes, _ := os.ReadFile(envFile)
	officialText := string(officialBytes)
	if strings.Contains(officialText, "HOMEBREW_API_DOMAIN") || !strings.Contains(officialText, "HOMEBREW_NO_ANALYTICS=1") {
		t.Fatalf("official preset must strip mirror keys and retain custom vars:\n%s", officialText)
	}
}
