//go:build !linux && !darwin && !windows

package agent

import (
	"context"
	"fmt"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

type identityEntry struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	SID  string `json:"sid,omitempty"`
}

func listTargetIdentities(_ context.Context, _ protocol.ExecTargetType, _ string) ([]identityEntry, []identityEntry, error) {
	return nil, nil, nil
}

func inspectTargetPerms(_ context.Context, _ protocol.ExecTargetType, _ string, _ *fsRoot, _, _ string) (map[string]any, error) {
	return nil, fmt.Errorf("当前平台暂不支持权限详情读取")
}

func applyTargetPermsAndOwner(_ context.Context, _ protocol.ExecTargetType, _ string, _ *fsRoot, _, _ string, _ map[string]any) (int, error) {
	return 0, fmt.Errorf("当前平台暂不支持权限与属主修改")
}
