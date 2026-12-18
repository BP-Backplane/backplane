package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func init() {
	registerCommand("ai_services_list", handleAIServicesList)
	registerCommand("ai_service_control", handleAIServiceControl)
	registerCommand("ai_service_logs", handleAIServiceLogs)
	registerCommand("ai_service_benchmark", handleAIServiceBenchmark)
	registerCommand("ai_ollama_action", handleAIOllamaAction)

	registerTimeout("ai_services_list", 15*time.Second)
	registerTimeout("ai_service_control", 35*time.Second)
	registerTimeout("ai_service_logs", 15*time.Second)
	registerTimeout("ai_service_benchmark", 45*time.Second)
	registerTimeout("ai_ollama_action", 120*time.Second)
}

func handleAIServicesList(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	var manuals []protocol.ManualAIEndpoint
	if raw, ok := req.Params["manual_endpoints"]; ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &manuals)
		}
	}
	snap := CollectAIServicesSnapshot(ctx, manuals)
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("发现 %d 个 AI 服务/任务", len(snap.Services)),
		Data:   map[string]any{"ai_snapshot": snap},
	}
}

func handleAIServiceControl(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	source, _ := req.Params["source"].(string)
	target, _ := req.Params["target"].(string)
	op, _ := req.Params["operation"].(string)
	pid := 0
	if v, ok := req.Params["pid"].(float64); ok {
		pid = int(v)
	}
	msg, err := controlAIServicePlatform(ctx, source, target, op, pid)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	return protocol.CommandResponse{OK: true, Output: msg}
}

func handleAIServiceLogs(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	source, _ := req.Params["source"].(string)
	target, _ := req.Params["target"].(string)
	lines := 120
	if v, ok := req.Params["lines"].(float64); ok && v > 0 {
		lines = int(v)
	}
	logs, err := fetchAIServiceLogsPlatform(ctx, source, target, lines)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已获取 %s 最近 %d 行日志", target, lines),
		Data:   map[string]any{"logs": logs},
	}
}

func handleAIServiceBenchmark(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	endpoint, _ := req.Params["endpoint"].(string)
	apiType, _ := req.Params["api_type"].(string)
	model, _ := req.Params["model"].(string)
	prompt, _ := req.Params["prompt"].(string)
	apiKey, _ := req.Params["api_key"].(string)
	endpoint = strings.TrimSpace(endpoint)
	// P0-03 防御纵深：携带 API Key 时端点必须是带主机名的绝对 http(s) 地址，
	// 杜绝密钥被发往相对/畸形目标（Master 侧已将端点绑定到存储 URL，此处兜底）。
	if apiKey != "" {
		u, err := url.Parse(endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return protocol.CommandResponse{OK: false, Error: "携带 API Key 的测速端点必须为绝对 http(s) 地址"}
		}
	}
	maxTokens := 64
	if v, ok := req.Params["max_tokens"].(float64); ok && v > 0 {
		maxTokens = int(v)
	}
	res := runAIBenchmark(ctx, endpoint, apiType, model, prompt, maxTokens, apiKey)
	if !res.OK {
		return protocol.CommandResponse{
			OK:    false,
			Error: res.Error,
			Data:  map[string]any{"benchmark": res},
		}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("测速完成: TTFT %.0fms · %.1f tok/s", res.TTFTMs, res.ToksPerSec),
		Data:   map[string]any{"benchmark": res},
	}
}

func handleAIOllamaAction(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	endpoint, _ := req.Params["endpoint"].(string)
	action, _ := req.Params["action"].(string)
	model, _ := req.Params["model"].(string)
	msg, err := runOllamaModelAction(ctx, endpoint, action, model)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	return protocol.CommandResponse{OK: true, Output: msg}
}
