//go:build !linux

package agent

import (
	"context"
	"fmt"
	"time"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// CollectAIServicesSnapshot probes common local AI inference ports (Ollama, LM Studio, llama.cpp, vLLM)
// plus any manually registered endpoints on Windows/macOS nodes.
func CollectAIServicesSnapshot(ctx context.Context, manuals []protocol.ManualAIEndpoint) protocol.AIServicesSnapshot {
	snap := protocol.AIServicesSnapshot{
		CollectedAtUnix: time.Now().UTC().Unix(),
		Services:        []protocol.AIServiceRecord{},
	}

	defaults := []struct {
		id      string
		name    string
		engine  string
		apiType string
		port    int
	}{
		{"local:ollama:11434", "Ollama", "ollama", "ollama", 11434},
		{"local:lmstudio:1234", "LM Studio", "llama.cpp", "openai", 1234},
		{"local:vllm:8000", "OpenAI Inference :8000", "vllm", "openai", 8000},
		{"local:llama:8080", "llama.cpp :8080", "llama.cpp", "openai", 8080},
	}

	var services []protocol.AIServiceRecord
	for _, d := range defaults {
		ep := fmt.Sprintf("http://127.0.0.1:%d", d.port)
		rec := protocol.AIServiceRecord{
			ID:       d.id,
			Name:     d.name,
			Engine:   d.engine,
			Role:     "inference",
			Source:   "process",
			Status:   "stopped",
			Port:     d.port,
			Endpoint: ep,
			APIType:  d.apiType,
			Capabilities: protocol.AIServiceCapabilities{
				CanBenchmark:    d.apiType == "openai" || d.apiType == "ollama",
				CanManageModels: d.apiType == "ollama",
			},
		}
		enrichAIServiceFromHTTP(ctx, &rec, "")
		if rec.Status == "healthy" {
			services = append(services, rec)
		}
	}

	snap.Services = probeManualEndpoints(ctx, services, manuals)
	return snap
}

func controlAIServicePlatform(_ context.Context, source, _, _ string, _ int) (string, error) {
	return "", fmt.Errorf("当前操作系统暂不支持远程启停 AI 服务 (%s)", source)
}

func fetchAIServiceLogsPlatform(_ context.Context, source, _ string, _ int) (string, error) {
	return "", fmt.Errorf("当前操作系统暂不支持拉取 AI 服务日志 (%s)", source)
}
