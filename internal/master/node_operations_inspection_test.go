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
