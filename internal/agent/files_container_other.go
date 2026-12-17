//go:build !linux

package agent

import (
	"context"
	"fmt"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func containerRootBase(_ context.Context, targetType protocol.ExecTargetType, _ string) (string, error) {
	return "", fmt.Errorf("%s 容器文件浏览器目前仅在 Linux 宿主机原生支持（基于容器 rootfs /proc/<pid>/root）", targetType)
}

func resolveContainerFSPath(ctx context.Context, targetType protocol.ExecTargetType, targetID, rawPath string) (string, string, error) {
	base, err := containerRootBase(ctx, targetType, targetID)
	if err != nil {
		return "", "", err
	}
	return "/", base, nil
}
