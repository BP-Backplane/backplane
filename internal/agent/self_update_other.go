//go:build !linux && !darwin && !windows

package agent

import (
	"fmt"
	"log"
)

func stageAndScheduleAgentUpdate(_ string, _ *Client) error {
	return fmt.Errorf("当前平台暂不支持自动自更新")
}

func reexecSelf(_ *log.Logger) {}
