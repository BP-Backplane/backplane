//go:build linux

package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// containerRootBase 返回目标容器 rootfs 的宿主机绝对路径（procfs 入口）。
func containerRootBase(ctx context.Context, targetType protocol.ExecTargetType, targetID string) (string, error) {
	pid, err := lookupContainerInitPID(ctx, targetType, strings.TrimSpace(targetID))
	if err != nil {
		return "", err
	}
	if pid <= 0 {
		return "", fmt.Errorf("容器 %s 当前未运行，无法直接读写 rootfs", targetID)
	}
	rootBase := fmt.Sprintf("/proc/%d/root", pid)
	if _, statErr := os.Stat(rootBase); statErr != nil {
		return "", fmt.Errorf("访问容器 rootfs 失败 (%s): %v", rootBase, statErr)
	}
	return rootBase, nil
}

func resolveContainerFSPath(ctx context.Context, targetType protocol.ExecTargetType, targetID, rawPath string) (string, string, error) {
	rootBase, err := containerRootBase(ctx, targetType, targetID)
	if err != nil {
		return "", "", err
	}
	p := strings.TrimSpace(rawPath)
	if p == "" {
		p = "/"
	}
	vPath := path.Clean("/" + strings.ReplaceAll(p, "\\", "/"))
	if vPath == "/" {
		return "/", rootBase, nil
	}
	return vPath, rootBase + vPath, nil
}

func lookupLXCPIDLinux(ctx context.Context, targetID string) int {
	if _, err := exec.LookPath("lxc-info"); err == nil {
		if out, err := execCmdTimeout(ctx, 3*time.Second, "lxc-info", "-p", "-H", "-n", targetID); err == nil {
			if pid, pErr := strconv.Atoi(strings.TrimSpace(out)); pErr == nil && pid > 0 {
				return pid
			}
		}
	}
	if _, err := exec.LookPath("pct"); err == nil {
		if out, err := execCmdTimeout(ctx, 3*time.Second, "pct", "status", targetID, "--verbose"); err == nil {
			for _, line := range strings.Split(out, "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "pid:") {
					pidStr := strings.TrimSpace(strings.TrimPrefix(line, "pid:"))
					if pid, pErr := strconv.Atoi(pidStr); pErr == nil && pid > 0 {
						return pid
					}
				}
			}
		}
	}
	return 0
}

func lookupContainerInitPID(ctx context.Context, targetType protocol.ExecTargetType, targetID string) (int, error) {
	switch targetType {
	case protocol.TargetLXC:
		if pid := lookupLXCPIDLinux(ctx, targetID); pid > 0 {
			return pid, nil
		}
		return 0, fmt.Errorf("未找到 LXC (%s) 的运行中进程 PID，请确认容器已启动", targetID)

	case protocol.TargetDocker:
		tool := findContainerCLIForTarget(targetID)
		if _, err := exec.LookPath(tool); err != nil {
			return 0, fmt.Errorf("本机未安装 %s", tool)
		}
		out, err := execCmdTimeout(ctx, 3*time.Second, tool, "inspect", "-f", "{{.State.Pid}}", targetID)
		if err != nil {
			return 0, fmt.Errorf("查询容器 %s PID 失败: %v", targetID, err)
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(out))
		return pid, nil

	default:
		return 0, fmt.Errorf("不支持的容器目标类型: %s", targetType)
	}
}
