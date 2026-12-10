package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func init() {
	registerCommand(protocol.ActionConfigUpdate, handleConfigUpdate)
	registerCommand(protocol.ActionAgentSelfUpdate, handleAgentSelfUpdate)
	registerTimeout(protocol.ActionAgentSelfUpdate, 120*time.Second)
}

// stageAgentUpdateFn is the seam tests use to intercept staging of a downloaded update.
var stageAgentUpdateFn = stageAndScheduleAgentUpdate

func intParam(params map[string]any, key string) int {
	if params == nil {
		return 0
	}
	switch v := params[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		return 0
	}
}

func handleConfigUpdate(_ context.Context, req protocol.CommandRequest, cctx *CommandContext) protocol.CommandResponse {
	if cctx == nil || cctx.Client == nil {
		return protocol.CommandResponse{OK: false, Error: "内部客户端上下文不可用"}
	}
	hbSec := intParam(req.Params, "heartbeat_interval_sec")
	topoSec := intParam(req.Params, "topology_interval_sec")
	if hbSec == 0 && topoSec == 0 {
		return protocol.CommandResponse{OK: false, Error: "未提供有效的心跳或拓扑间隔参数"}
	}
	cctx.Client.UpdateIntervals(hbSec, topoSec)
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已更新运行周期: 心跳 %ds / 拓扑 %ds", cctx.Client.hbIntervalSec.Load(), cctx.Client.topoIntervalSec.Load()),
	}
}

func handleAgentSelfUpdate(ctx context.Context, req protocol.CommandRequest, cctx *CommandContext) protocol.CommandResponse {
	if cctx == nil || cctx.Client == nil {
		return protocol.CommandResponse{OK: false, Error: "内部客户端上下文不可用"}
	}
	raw, err := json.Marshal(req.Params)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	var upd protocol.AgentSelfUpdateRequest
	if err := json.Unmarshal(raw, &upd); err != nil {
		return protocol.CommandResponse{OK: false, Error: "无效的自更新参数: " + err.Error()}
	}
	dlURL := strings.TrimSpace(upd.DownloadURL)
	if dlURL == "" {
		return protocol.CommandResponse{OK: false, Error: "缺少下载地址 download_url"}
	}
	baseMaster := strings.TrimRight(cctx.Client.cfg.MasterURL, "/")
	if strings.HasPrefix(dlURL, "/") {
		dlURL = baseMaster + dlURL
	}
	shaURL := strings.TrimSpace(upd.SHA256URL)
	if strings.HasPrefix(shaURL, "/") {
		shaURL = baseMaster + shaURL
	}

	dlClient := &http.Client{Timeout: 90 * time.Second}
	expectedSHA := strings.ToLower(strings.TrimSpace(upd.ExpectedSHA256))
	if expectedSHA == "" && shaURL != "" {
		sReq, err := http.NewRequestWithContext(ctx, http.MethodGet, shaURL, nil)
		if err != nil {
			return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("构造校验请求失败: %v", err)}
		}
		sResp, err := dlClient.Do(sReq)
		if err != nil {
			return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("下载 SHA-256 校验文件失败: %v", err)}
		}
		sBody, _ := io.ReadAll(io.LimitReader(sResp.Body, 4096))
		_ = sResp.Body.Close()
		if sResp.StatusCode >= 300 {
			return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("下载 SHA-256 校验失败: HTTP %d", sResp.StatusCode)}
		}
		fields := strings.Fields(string(sBody))
		if len(fields) > 0 {
			expectedSHA = strings.ToLower(strings.TrimSpace(fields[0]))
		}
	}

	if len(expectedSHA) != sha256.Size*2 {
		if expectedSHA == "" {
			return protocol.CommandResponse{OK: false, Error: "Agent 自更新必须提供有效 SHA-256 校验值"}
		}
		return protocol.CommandResponse{OK: false, Error: "Agent 自更新 SHA-256 格式无效"}
	}
	if _, err := hex.DecodeString(expectedSHA); err != nil {
		return protocol.CommandResponse{OK: false, Error: "Agent 自更新 SHA-256 格式无效"}
	}

	tmpPath, actualSHA, err := downloadAgentBinaryToTemp(ctx, dlClient, dlURL)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	if expectedSHA != "" && !strings.EqualFold(actualSHA, expectedSHA) {
		_ = os.Remove(tmpPath)
		return protocol.CommandResponse{
			OK:    false,
			Error: fmt.Sprintf("SHA-256 校验失败: got=%s want=%s", actualSHA, expectedSHA),
		}
	}

	if err := stageAgentUpdateFn(tmpPath, cctx.Client); err != nil {
		_ = os.Remove(tmpPath)
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}

	verLabel := upd.TargetVersion
	if verLabel == "" {
		verLabel = "最新版本"
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已校验并下发 %s（sha256=%s），Agent 正在重启应用更新", verLabel, actualSHA[:12]),
		Data: map[string]any{
			"sha256":         actualSHA,
			"target_version": upd.TargetVersion,
		},
	}
}

func downloadAgentBinaryToTemp(ctx context.Context, client *http.Client, downloadURL string) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", "", fmt.Errorf("构造下载请求失败: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("下载更新包失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("下载更新包失败: HTTP %d", resp.StatusCode)
	}

	tmpFile, err := os.CreateTemp("", "bp-agent-update-*")
	if err != nil {
		return "", "", fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpPath := tmpFile.Name()

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmpFile, h), resp.Body); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return "", "", fmt.Errorf("写入临时更新文件失败: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", "", fmt.Errorf("关闭临时文件失败: %w", err)
	}
	return tmpPath, hex.EncodeToString(h.Sum(nil)), nil
}
