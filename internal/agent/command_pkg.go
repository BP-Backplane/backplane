package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func init() {
	registerTimeout("pkg_sources_save", 120*time.Second)
	registerTimeout("pkg_mirror_apply", 120*time.Second)
	registerTimeout("pkg_update", 120*time.Second)
	registerTimeout(protocol.ActionPkgCheckUpdates, 90*time.Second)

	registerCommand(protocol.ActionPkgCheckUpdates, handlePkgCheckUpdates)
	registerCommand("pkg_sources_list", handlePkgSourcesList)
	registerCommand("pkg_sources_save", handlePkgSourcesSave)
	registerCommand("pkg_sources_delete", handlePkgSourcesDelete)
	registerCommand("pkg_mirror_preview", handlePkgMirrorPreview)
	registerCommand("pkg_mirror_apply", handlePkgMirrorApply)
	registerCommand("pkg_update", handlePkgUpdate)
}

func resolvePkgBackendForReq(ctx context.Context, req protocol.CommandRequest) (PkgManagerBackend, []string, error) {
	mgr, _ := req.Params["manager"].(string)
	b, available, err := ResolvePkgManager(ctx, mgr)
	if err != nil {
		return nil, available, err
	}
	if b == nil {
		return nil, available, fmt.Errorf("当前节点未检测到受支持的包管理器")
	}
	return b, available, nil
}

func handlePkgSourcesList(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	mgr, _ := req.Params["manager"].(string)
	snap := CollectUnifiedPkgSnapshot(ctx, mgr)
	msg := "已读取节点软件源配置"
	if snap.ManagerLabel != "" {
		msg = fmt.Sprintf("已读取 %s 软件源配置", snap.ManagerLabel)
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: msg,
		Data:   map[string]any{"snapshot": snap},
	}
}

func handlePkgSourcesSave(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	b, _, err := resolvePkgBackendForReq(ctx, req)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	path, _ := req.Params["path"].(string)
	content, _ := req.Params["content"].(string)
	runUpdate, _ := req.Params["run_update"].(bool)
	rollbackOnErr := true
	if v, ok := req.Params["rollback_on_error"].(bool); ok {
		rollbackOnErr = v
	}
	res, err := b.SaveFile(ctx, path, content, runUpdate, rollbackOnErr)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error(), Data: res}
	}
	msg := fmt.Sprintf("已保存 %s", path)
	if runUpdate {
		msg = fmt.Sprintf("已保存 %s 并完成 %s", path, b.UpdateCmd())
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: msg,
		Data:   res,
	}
}

func handlePkgSourcesDelete(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	b, _, err := resolvePkgBackendForReq(ctx, req)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	path, _ := req.Params["path"].(string)
	res, err := b.DeleteFile(ctx, path)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已删除源文件 %s", path),
		Data:   res,
	}
}

func handlePkgMirrorPreview(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	b, _, err := resolvePkgBackendForReq(ctx, req)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	var mirrorReq PkgMirrorRequest
	if rawBytes, err := json.Marshal(req.Params); err == nil {
		_ = json.Unmarshal(rawBytes, &mirrorReq)
	}
	plan, err := b.PreviewMirror(ctx, mirrorReq)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已生成换源预览（涉及 %d 个文件）", len(plan.Changes)),
		Data:   map[string]any{"plan": plan},
	}
}

func handlePkgMirrorApply(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	b, _, err := resolvePkgBackendForReq(ctx, req)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	var mirrorReq PkgMirrorRequest
	if rawBytes, err := json.Marshal(req.Params); err == nil {
		_ = json.Unmarshal(rawBytes, &mirrorReq)
	}
	res, err := b.ApplyMirror(ctx, mirrorReq)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error(), Data: res}
	}
	msg := fmt.Sprintf("已应用 %s 镜像源配置", b.Label())
	if mirrorReq.RunUpdate {
		msg = fmt.Sprintf("已应用 %s 镜像源配置并完成 %s", b.Label(), b.UpdateCmd())
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: msg,
		Data:   res,
	}
}

func handlePkgUpdate(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	b, _, err := resolvePkgBackendForReq(ctx, req)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	out, durationMs, err := b.RunUpdate(ctx)
	if err != nil {
		return protocol.CommandResponse{
			OK:    false,
			Error: err.Error(),
			Data:  map[string]any{"command_output": out, "duration_ms": durationMs},
		}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("%s 执行成功 (耗时 %.1fs)", b.UpdateCmd(), float64(durationMs)/1000.0),
		Data:   map[string]any{"command_output": out, "duration_ms": durationMs},
	}
}
