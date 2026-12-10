//go:build !linux && !darwin && !windows

package agent

import "fmt"

func stageAndScheduleAgentUninstall(_ bool, _ *Client) error {
	return fmt.Errorf("当前平台暂不支持远程自动卸载 bp-agent")
}
