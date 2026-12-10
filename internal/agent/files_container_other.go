//go:build !linux

package agent

import (
	"context"
	"fmt"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

func resolveContainerFSPath(_ context.Context, targetType protocol.ExecTargetType, _ string, _ string) (string, string, error) {
	return "", "", fmt.Errorf("%s 容器文件浏览器目前仅在 Linux 宿主机原生支持（基于容器 rootfs /proc/<pid>/root）", targetType)
}
