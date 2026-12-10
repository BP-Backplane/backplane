//go:build linux

package agent

import (
	"context"
	"testing"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

func TestServiceControlSystemdUnsupportedOpDirect(t *testing.T) {
	for _, op := range []string{"apt_update", "apt_sources_list", "apt_mirror_apply", "bogus_op"} {
		resp := serviceControlSystemd(context.Background(), protocol.CommandRequest{
			Action: "service_control",
			Params: map[string]any{"unit": "sshd.service", "operation": op},
		})
		want := "不支持的服务操作: " + op
		if resp.OK || resp.Error != want {
			t.Errorf("operation %q: got %+v, want error %q", op, resp, want)
		}
	}
}
