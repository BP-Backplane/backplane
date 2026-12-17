package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestResolveFSRootHost(t *testing.T) {
	type tc struct {
		rawPath string
		want    string
	}
	cases := []tc{
		{rawPath: "/etc/passwd", want: "/etc/passwd"},
		{rawPath: "/var/log/nginx/access.log", want: "/var/log/nginx/access.log"},
		{rawPath: "/opt/backups/2026-12-16/db.sql", want: "/opt/backups/2026-12-16/db.sql"},
		{rawPath: "  /home/wentao/projects/backplane/go.mod  ", want: "/home/wentao/projects/backplane/go.mod"},
		{rawPath: "/var//log/./nginx/../nginx/access.log", want: "/var/log/nginx/access.log"},
	}
	ctx := context.Background()
	for _, c := range cases {
		root, vPath, rel, err := resolveFSRoot(ctx, protocol.TargetHost, "node-1", c.rawPath)
		if err != nil {
			t.Fatalf("resolveFSRoot(%q): %v", c.rawPath, err)
		}
		if vPath != c.want || rel != c.want {
			t.Errorf("resolveFSRoot(%q) = (%q, %q), want %q", c.rawPath, vPath, rel, c.want)
		}
		if got := root.abs(rel); got != c.want {
			t.Errorf("fsRoot(%q).abs = %q, want %q", c.rawPath, got, c.want)
		}
	}
}

func TestCreateTempReplacementHost(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.json")
	if err := os.WriteFile(target, []byte("{}"), 0o644); err != nil {
		t.Fatalf("write target: %v", err)
	}
	root := newHostFSRoot()
	f, relTmp, realPath, err := createTempReplacement(root, target)
	if err != nil {
		t.Fatalf("createTempReplacement: %v", err)
	}
	defer func() { _ = f.Close() }()
	if filepath.Dir(relTmp) != dir {
		t.Errorf("temp path dir %q want %q", filepath.Dir(relTmp), dir)
	}
	if !strings.HasPrefix(filepath.Base(realPath), ".config.json-") {
		t.Errorf("real path base %q not prefixed with .config.json-", filepath.Base(realPath))
	}
	if filepath.Dir(realPath) != dir {
		t.Errorf("real path dir %q want %q", filepath.Dir(realPath), dir)
	}
}
