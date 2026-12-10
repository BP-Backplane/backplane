package agent

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestResolveFSPathHost(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		rawPath string
		want    string
	}{
		{name: "absolute path", rawPath: "/var/log", want: "/var/log"},
		{name: "trailing slash cleaned", rawPath: "/var/log/", want: "/var/log"},
		{name: "dot segments cleaned", rawPath: "/var//log/./x", want: "/var/log/x"},
		{name: "dots dotdot cleaned", rawPath: "/var/log/../log/x", want: "/var/log/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			virtual, real, err := resolveFSPath(ctx, protocol.TargetHost, "node-1", tc.rawPath)
			if err != nil {
				t.Fatal(err)
			}
			if virtual != tc.want || real != tc.want {
				t.Errorf("resolveFSPath(%q) = (%q, %q), want %q", tc.rawPath, virtual, real, tc.want)
			}
		})
	}

	t.Run("empty path defaults to home or root", func(t *testing.T) {
		virtual, _, err := resolveFSPath(ctx, protocol.TargetHost, "node-1", "")
		if err != nil {
			t.Fatal(err)
		}
		if home, hErr := os.UserHomeDir(); hErr == nil && home != "" {
			if virtual != filepath.Clean(home) && virtual != "/"+home {
				t.Errorf("empty path resolved to %q, want home dir", virtual)
			}
		} else if virtual != "/" {
			t.Errorf("empty path resolved to %q, want /", virtual)
		}
	})

	t.Run("container targets need valid ids", func(t *testing.T) {
		if _, _, err := resolveFSPath(ctx, protocol.TargetDocker, "", "/tmp"); err == nil || !strings.Contains(err.Error(), "未指定容器目标 ID") {
			t.Errorf("err = %v, want missing container id", err)
		}
		if _, _, err := resolveFSPath(ctx, protocol.TargetLXC, "-flag", "/tmp"); err == nil || !strings.Contains(err.Error(), "非法容器目标 ID") {
			t.Errorf("err = %v, want invalid container id", err)
		}
	})
}

func TestVirtualParentPath(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{in: "/var/log", want: "/var"},
		{in: "/var", want: "/"},
		{in: "/a/b/c", want: "/a/b"},
		{in: "/", want: ""},
		{in: "//", want: ""},
	} {
		t.Run(tc.in, func(t *testing.T) {
			if got := virtualParentPath(protocol.TargetHost, tc.in); got != tc.want {
				t.Errorf("virtualParentPath(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
	if runtime.GOOS != "windows" {
		// Windows-only drive-root handling is compiled but unreachable on this OS.
		if got := virtualParentPath(protocol.TargetDocker, "/var/log"); got != "/var" {
			t.Errorf("container parent = %q, want /var", got)
		}
	}
}

func TestJoinVirtualPath(t *testing.T) {
	for _, tc := range []struct {
		dir, name, want string
	}{
		{dir: "/var", name: "log", want: "/var/log"},
		{dir: "/", name: "etc", want: "/etc"},
		{dir: "/var/log", name: "nginx/access.log", want: "/var/log/nginx/access.log"},
	} {
		if got := joinVirtualPath(protocol.TargetHost, tc.dir, tc.name); got != tc.want {
			t.Errorf("joinVirtualPath(%q, %q) = %q, want %q", tc.dir, tc.name, got, tc.want)
		}
	}
}

func TestMinInt(t *testing.T) {
	for _, tc := range []struct{ a, b, want int }{
		{1, 2, 1},
		{2, 1, 1},
		{-5, 3, -5},
		{7, 7, 7},
	} {
		if got := minInt(tc.a, tc.b); got != tc.want {
			t.Errorf("minInt(%d, %d) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}
