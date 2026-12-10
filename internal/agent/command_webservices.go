package agent

// Master command handlers for web-service discovery and deep metrics
// collection. Registered via init() so the frozen shared files
// (command.go / commands.go) never need modification.

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

func init() {
	registerCommand(protocol.ActionWebSvcDiscover, handleWebSvcDiscover)
	registerCommand(protocol.ActionWebSvcMetrics, handleWebSvcMetrics)

	registerTimeout(protocol.ActionWebSvcDiscover, 30*time.Second)
	registerTimeout(protocol.ActionWebSvcMetrics, 30*time.Second)
}

func handleWebSvcDiscover(ctx context.Context, _ protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	discoveries := DiscoverWebServices(ctx)
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("发现 %d 个 Web/中间件服务候选", len(discoveries)),
		Data:   map[string]any{"discoveries": discoveries},
	}
}

func handleWebSvcMetrics(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	targets := webSvcDecodeTargets(req.Params["targets"])
	discoveries := DiscoverWebServices(ctx)
	metrics := CollectWebSvcMetrics(ctx, targets, discoveries)
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("采集 %d 个 Web 服务指标", len(metrics)),
		Data: map[string]any{
			"discoveries":       discoveries,
			"metrics":            metrics,
			"collected_at_unix": time.Now().UTC().Unix(),
		},
	}
}

// webSvcDecodeTargets decodes req.Params["targets"] (a []WebSvcTargetConfig or
// raw JSON list) into normalized probe targets, skipping unknown kinds.
func webSvcDecodeTargets(raw any) []webSvcTarget {
	if raw == nil {
		return nil
	}
	var configs []protocol.WebSvcTargetConfig
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	if err := json.Unmarshal(b, &configs); err != nil {
		return nil
	}
	var out []webSvcTarget
	for _, cfg := range configs {
		if !webSvcIsKnownKind(cfg.Kind) {
			continue
		}
		out = append(out, webSvcTargetFromProto(cfg))
	}
	return out
}
