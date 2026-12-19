package master

// F-05 每服务 AI 历史查询 API（GET /api/v1/ai/history）。回归检测见 ai_regression.go。

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

type aiHistoryPointResponse struct {
	TimestampUnix int64   `json:"timestamp_unix"`
	SampleCount   int     `json:"sample_count"`
	ValidSamples  int     `json:"valid_samples"`
	CoveragePct   float64 `json:"coverage_pct"`
	Gap           bool    `json:"gap,omitempty"`
	AvgTTFTMs     float64 `json:"avg_ttft_ms,omitempty"`
	MaxTTFTMs     float64 `json:"max_ttft_ms,omitempty"`
	AvgTPOTMs     float64 `json:"avg_tpot_ms,omitempty"`
	AvgE2EMs      float64 `json:"avg_e2e_ms,omitempty"`
	AvgPrefillMs  float64 `json:"avg_prefill_ms,omitempty"`
	AvgQueueMs    float64 `json:"avg_queue_time_ms,omitempty"`
	GenToksPerSec float64 `json:"gen_toks_per_sec,omitempty"`
	PromptToksSec float64 `json:"prompt_toks_per_sec,omitempty"`
	RunAvg        float64 `json:"requests_running,omitempty"`
	WaitAvg       float64 `json:"requests_waiting,omitempty"`
	KVCachePct    float64 `json:"kv_cache_usage_pct,omitempty"`
	PrefixHitPct  float64 `json:"prefix_cache_hit_rate_pct,omitempty"`
	PreemptTotal  float64 `json:"preemption_total,omitempty"`
	// S1 网关请求/错误窗口增量与错误率（与 aiHistoryPoint 同口径）。
	GatewayValidSamples int      `json:"gateway_valid_samples,omitempty"`
	RequestsDelta       float64  `json:"requests_delta,omitempty"`
	RequestErrorsDelta  float64  `json:"request_errors_delta,omitempty"`
	ErrorRatePct        *float64 `json:"error_rate_pct,omitempty"`
}

type aiHistoryAPIResponse struct {
	NodeID    string                   `json:"node_id,omitempty"`
	ServiceID string                   `json:"service_id,omitempty"`
	Range     string                   `json:"range"`
	StepSec   int64                    `json:"step_sec"`
	Generated int64                    `json:"generated_unix"`
	Points    []aiHistoryPointResponse `json:"points"`
}

var aiHistoryRanges = map[string]int64{
	"30m": 30 * 60,
	"1h":  3600,
	"6h":  6 * 3600,
	"24h": 24 * 3600,
	"7d":  7 * 24 * 3600,
	"30d": 30 * 24 * 3600,
}

// aiHistoryMaxPoints 限制单次查询输出点数：30d 范围最细步长也被抬到 ~21 分钟，
// 避免 step=1 之类请求产生数十万点压垮序列化与前端。
const aiHistoryMaxPoints = 2016

func (s *Server) handleAIHistory(w http.ResponseWriter, r *http.Request) {
	nodeID := strings.TrimSpace(r.URL.Query().Get("node_id"))
	serviceID := strings.TrimSpace(r.URL.Query().Get("service_id"))
	rangeStr := strings.TrimSpace(r.URL.Query().Get("range"))
	if rangeStr == "" {
		rangeStr = "1h"
	}
	rangeSec, ok := aiHistoryRanges[rangeStr]
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "不支持的 range，可选 30m/1h/6h/24h/7d/30d")
		return
	}
	stepSec := int64(0)
	if v := strings.TrimSpace(r.URL.Query().Get("step")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			writeJSONError(w, http.StatusBadRequest, "step 必须为正整数秒")
			return
		}
		stepSec = n
	}
	if stepSec == 0 {
		// 默认 ~180 个点，向下取整到常用粒度。
		stepSec = rangeSec / 180
		switch {
		case stepSec < 15:
			stepSec = 15
		case stepSec < 60:
			stepSec = 60
		case stepSec < 300:
			stepSec = 300
		case stepSec < 900:
			stepSec = 900
		default:
			stepSec = 3600
		}
	}
	// 分辨率校验：步长不得细于范围/(最大点数-1)（输出规模有界），也不得粗于整个范围。
	// queryAIHistory 输出 floor(range/step)+1 个点（含两端），step ≥ ceil(range/2015)
	// 时点数 ≤ 2016；旧式 ceil(range/2016) 在 maxPoints 整除 range 时（如 7d：
	// 604800/2016=300）会产生 2017 个点。与 aiHistoryScopedParams / queryAIHistory
	// 防御上限同口径。
	if minStep := (rangeSec + aiHistoryMaxPoints - 2) / (aiHistoryMaxPoints - 1); stepSec < minStep {
		stepSec = minStep
	}
	if stepSec > rangeSec {
		stepSec = rangeSec
	}

	now := time.Now().Unix()
	from := now - rangeSec
	pts := s.aiMonitor.history.queryAIHistory(nodeID, serviceID, from, now, stepSec)
	out := make([]aiHistoryPointResponse, 0, len(pts))
	for _, p := range pts {
		out = append(out, aiHistoryPointResponse{
			TimestampUnix:       p.TimestampUnix,
			SampleCount:         p.SampleCount,
			ValidSamples:        p.ValidSamples,
			CoveragePct:         p.CoveragePct,
			Gap:                 p.Gap,
			AvgTTFTMs:           p.AvgTTFTMs,
			MaxTTFTMs:           p.MaxTTFTMs,
			AvgTPOTMs:           p.AvgTPOTMs,
			AvgE2EMs:            p.AvgE2EMs,
			AvgPrefillMs:        p.AvgPrefillMs,
			AvgQueueMs:          p.AvgQueueMs,
			GenToksPerSec:       p.GenToksPerSec,
			PromptToksSec:       p.PromptToksSec,
			RunAvg:              p.RunAvg,
			WaitAvg:             p.WaitAvg,
			KVCachePct:          p.KVCachePct,
			PrefixHitPct:        p.PrefixHitPct,
			PreemptTotal:        p.PreemptTotal,
			GatewayValidSamples: p.GatewayValidSamples,
			RequestsDelta:       p.RequestsDelta,
			RequestErrorsDelta:  p.RequestErrorsDelta,
			ErrorRatePct:        p.ErrorRatePct,
		})
	}
	writeJSON(w, http.StatusOK, aiHistoryAPIResponse{
		NodeID:    nodeID,
		ServiceID: serviceID,
		Range:     rangeStr,
		StepSec:   stepSec,
		Generated: now,
		Points:    out,
	})
}
