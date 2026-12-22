package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func init() {
	registerTimeout("apt_update", 120*time.Second)
	registerTimeout("apt_mirror_apply", 120*time.Second)
	registerTimeout("apt_sources_save", 120*time.Second)
	registerCommand("apt_sources_list", handleAptSourcesList)
	registerCommand("apt_sources_save", handleAptSourcesSave)
	registerCommand("apt_sources_delete", handleAptSourcesDelete)
	registerCommand("apt_mirror_preview", handleAptMirrorPreview)
	registerCommand("apt_mirror_apply", handleAptMirrorApply)
	registerCommand("apt_update", handleAptUpdate)
}

func handleAptSourcesList(ctx context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	snap := CollectAptSourcesSnapshot(ctx)
	return protocol.CommandResponse{
		OK:     true,
		Output: "已读取节点 APT 软件源配置",
		Data:   map[string]any{"snapshot": snap},
	}
}

func handleAptSourcesSave(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	path, _ := req.Params["path"].(string)
	content, _ := req.Params["content"].(string)
	runUpdate, _ := req.Params["run_update"].(bool)
	rollbackOnErr := true
	if v, ok := req.Params["rollback_on_error"].(bool); ok {
		rollbackOnErr = v
	}
	res, err := SaveAptSourceFile(ctx, defaultAptEnv(), path, content, runUpdate, rollbackOnErr)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error(), Data: res}
	}
	msg := fmt.Sprintf("已保存 %s", path)
	if runUpdate {
		msg = fmt.Sprintf("已保存 %s 并完成 apt-get update", path)
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: msg,
		Data:   res,
	}
}

func handleAptSourcesDelete(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	path, _ := req.Params["path"].(string)
	res, err := DeleteAptSourceFile(ctx, defaultAptEnv(), path)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已删除源文件 %s", path),
		Data:   res,
	}
}

func handleAptMirrorPreview(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	var mirrorReq AptMirrorRequest
	if rawBytes, err := json.Marshal(req.Params); err == nil {
		_ = json.Unmarshal(rawBytes, &mirrorReq)
	}
	env := defaultAptEnv()
	snap := collectAptSourcesSnapshotWithEnv(ctx, env)
	plan, err := BuildMirrorPlan(snap, mirrorReq, env.aptDir)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已生成换源预览（涉及 %d 个文件）", len(plan.Changes)),
		Data:   map[string]any{"plan": plan},
	}
}

func handleAptMirrorApply(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	var mirrorReq AptMirrorRequest
	if rawBytes, err := json.Marshal(req.Params); err == nil {
		_ = json.Unmarshal(rawBytes, &mirrorReq)
	}
	res, err := ApplyMirrorPlan(ctx, defaultAptEnv(), mirrorReq)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error(), Data: res}
	}
	msg := "已应用 APT 镜像源配置"
	if mirrorReq.RunUpdate {
		msg = "已应用 APT 镜像源配置并完成 apt-get update"
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: msg,
		Data:   res,
	}
}

func handleAptUpdate(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	out, durationMs, err := RunAptUpdate(ctx)
	if err != nil {
		return protocol.CommandResponse{
			OK:    false,
			Error: err.Error(),
			Data:  map[string]any{"command_output": out, "duration_ms": durationMs},
		}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("apt-get update 执行成功 (耗时 %.1fs)", float64(durationMs)/1000.0),
		Data:   map[string]any{"command_output": out, "duration_ms": durationMs},
	}
}
