package master

// summarizeInspection 表驱动单测：kernel / services / disks / 兜底四条路径。

import (
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestSummarizeInspection(t *testing.T) {
	cases := []struct {
		name  string
		check string
		resp  *protocol.CommandResponse
		want  string
	}{
		{
			name:  "kernel without errors",
			check: "kernel",
			resp:  &protocol.CommandResponse{OK: true, Output: "   "},
			want:  "近期未发现内核错误",
		},
		{
			name:  "kernel with output",
			check: "kernel",
			resp:  &protocol.CommandResponse{OK: true, Output: "BUG: soft lockup"},
			want:  "BUG: soft lockup",
		},
		{
			name:  "services with failures",
			check: "services",
			resp: &protocol.CommandResponse{OK: true, Data: map[string]any{"services": []any{
				map[string]any{"name": "nginx", "active_state": "failed"},
				map[string]any{"name": "sshd", "active_state": "active"},
				map[string]any{"name": "cron", "active_state": "failed"},
			}}},
			want: "3 个服务，2 个失败：nginx、cron",
		},
		{
			name:  "services all healthy",
			check: "services",
			resp: &protocol.CommandResponse{OK: true, Data: map[string]any{"services": []any{
				map[string]any{"name": "nginx", "active_state": "active"},
			}}},
			want: "1 个服务，未发现失败状态",
		},
		{
			name:  "services malformed data falls back to output",
			check: "services",
			resp:  &protocol.CommandResponse{OK: true, Output: "fallback", Data: map[string]any{"services": "not-a-list"}},
			want:  "fallback",
		},
		{
			name:  "services missing data falls back to output",
			check: "services",
			resp:  &protocol.CommandResponse{OK: true, Output: "fallback"},
			want:  "fallback",
		},
		{
			name:  "disks report rendered",
			check: "disks",
			resp: &protocol.CommandResponse{OK: true, Data: map[string]any{"disk_management": map[string]any{
				"physical_disks": []any{
					map[string]any{"device": "/dev/sda", "health_status": "OK", "temp_c": 40},
					map[string]any{"device": "/dev/sdb", "health_status": "WARN", "temp_c": 0},
				},
			}}},
			want: "/dev/sda OK · 40°C\n/dev/sdb WARN",
		},
		{
			name:  "disks empty report falls back to output",
			check: "disks",
			resp:  &protocol.CommandResponse{OK: true, Output: "fallback", Data: map[string]any{"disk_management": map[string]any{}}},
			want:  "fallback",
		},
		{
			name:  "unknown check returns raw output",
			check: "meminfo",
			resp:  &protocol.CommandResponse{OK: true, Output: "raw"},
			want:  "raw",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := summarizeInspection(c.check, c.resp, nil).message; got != c.want {
				t.Fatalf("summarizeInspection(%q) = %q, want %q", c.check, got, c.want)
			}
		})
	}
}

func TestNormalizeInspectionChecks(t *testing.T) {
	cases := []struct {
		name    string
		checks  []string
		legacy  string
		want    []string
		wantErr bool
	}{
		{name: "omitted defaults to all three", checks: nil, legacy: "", want: []string{"services", "disks", "kernel"}},
		{name: "disk alias for disks", checks: []string{"disk"}, legacy: "", want: []string{"disks"}},
		{name: "legacy check merged and deduped", checks: []string{"services", "kernel"}, legacy: "services", want: []string{"services", "kernel"}},
		{name: "order preserved", checks: []string{"kernel", "disks"}, legacy: "", want: []string{"kernel", "disks"}},
		{name: "empty list with no legacy rejected", checks: []string{}, legacy: "", wantErr: true},
		{name: "unknown check rejected", checks: []string{"meminfo"}, legacy: "", wantErr: true},
		{name: "whitespace only rejected", checks: []string{"  "}, legacy: "", wantErr: true},
		{name: "health categories accepted", checks: []string{"raid", "smart", "network", "firmware", "pressure"}, legacy: "", want: []string{"raid", "smart", "network", "firmware", "pressure"}},
		{name: "health mixed with legacy", checks: []string{"raid", "services"}, legacy: "kernel", want: []string{"raid", "services", "kernel"}},
		{name: "health deduped", checks: []string{"raid", "raid"}, legacy: "", want: []string{"raid"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := normalizeInspectionChecks(c.checks, c.legacy)
			if c.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != len(c.want) {
				t.Fatalf("got %v want %v", got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Fatalf("got %v want %v", got, c.want)
				}
			}
		})
	}
}
