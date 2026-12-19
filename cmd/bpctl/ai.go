package main

// ai.go — bpctl ai：AI 服务总览、端点、节点详情、回归检测与历史查询。
//
//	regressions  GET /api/v1/ai/regressions  （viewer + ai.read；受限令牌按节点作用域过滤）
//	history      GET /api/v1/ai/history      （viewer + ai.read；受限令牌按节点作用域过滤）

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"strings"
)

func (c *cli) cmdAI(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: ai 需要子命令 (overview/endpoints/node/regressions/history)\n")
		return 2
	}
	var path string
	switch sub {
	case "overview":
		path = "/api/v1/ai/overview"
	case "endpoints":
		path = "/api/v1/ai/endpoints"
	case "node":
		if len(pos) == 0 {
			_, _ = fmt.Fprintf(c.stderr, "error: ai node 需要节点 ID\n")
			return 2
		}
		path = "/api/v1/nodes/" + url.PathEscape(pos[0]) + "/ai"
	case "regressions":
		return c.cmdAIRegressions(pos)
	case "history":
		return c.cmdAIHistory(pos)
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 ai 子命令 %q\n", sub)
		return 2
	}
	var out map[string]any
	if c.getJSON(path, &out) != 0 {
		return 1
	}
	return c.emit(out)
}

var aiRegressionWindows = map[string]bool{"30m": true, "1h": true, "6h": true, "24h": true, "7d": true}
var aiHistoryRangesCLI = map[string]bool{"30m": true, "1h": true, "6h": true, "24h": true, "7d": true, "30d": true}

func (c *cli) cmdAIRegressions(pos []string) int {
	fs := flag.NewFlagSet("ai regressions", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	nodeID := fs.String("node-id", "", "按节点精确过滤")
	serviceID := fs.String("service-id", "", "按服务精确过滤（记录 ID 或 节点|服务 键）")
	window := fs.String("window", "1h", "窗口: 30m|1h|6h|24h|7d")
	baseline := fs.String("baseline", "previous", "基线: 仅支持 previous")
	failOn := fs.String("fail-on", "", "CI 友好退出: warn|critical（命中则退出 3）")
	if err := fs.Parse(pos); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: ai regressions 不接受位置参数 %v\n", fs.Args())
		return 2
	}
	if !aiRegressionWindows[*window] {
		_, _ = fmt.Fprintf(c.stderr, "error: --window 必须为 30m|1h|6h|24h|7d（当前 %q）\n", *window)
		return 2
	}
	if strings.TrimSpace(*baseline) != "previous" {
		_, _ = fmt.Fprintf(c.stderr, "error: --baseline 仅支持 previous（当前 %q）\n", *baseline)
		return 2
	}
	switch *failOn {
	case "", "warn", "critical":
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: --fail-on 必须为 warn|critical（当前 %q）\n", *failOn)
		return 2
	}
	q := url.Values{}
	if v := strings.TrimSpace(*nodeID); v != "" {
		q.Set("node_id", v)
	}
	if v := strings.TrimSpace(*serviceID); v != "" {
		q.Set("service_id", v)
	}
	q.Set("window", *window)
	q.Set("baseline", *baseline)
	path := "/api/v1/ai/regressions?" + q.Encode()

	// 信封原样保留：insufficient_data / message / severity / coverage 字段全量透传。
	data, status, err := c.doRequest("GET", path, nil)
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}
	if status < 200 || status >= 300 {
		return c.failExit(status, data)
	}
	var out struct {
		Findings []struct {
			Severity string `json:"severity"`
		} `json:"findings"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: 解析响应失败: %v\n", err)
		return 1
	}
	// 信封原样透传（解码为 map 再输出，保留全部字段）。
	var envelope map[string]any
	if err := json.Unmarshal(data, &envelope); err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: 解析响应失败: %v\n", err)
		return 1
	}
	if code := c.emit(envelope); code != 0 {
		return code
	}
	// informational insufficient_data 是成功查询（退出 0）；仅 --fail-on 命中时退出 3。
	if *failOn != "" {
		for _, f := range out.Findings {
			threshold := 1 // info < warn < critical
			severityRank := map[string]int{"info": 0, "warn": 1, "critical": 2}
			if severityRank[f.Severity] >= threshold {
				if *failOn == "critical" && severityRank[f.Severity] < 2 {
					continue
				}
				_, _ = fmt.Fprintf(c.stderr, "fail-on %s 命中（severity=%s）\n", *failOn, f.Severity)
				return 3
			}
		}
	}
	return 0
}

func (c *cli) cmdAIHistory(pos []string) int {
	fs := flag.NewFlagSet("ai history", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	nodeID := fs.String("node-id", "", "按节点精确过滤")
	serviceID := fs.String("service-id", "", "按服务精确过滤")
	span := fs.String("range", "1h", "范围: 30m|1h|6h|24h|7d|30d")
	step := fs.Int("step", 0, "步长（正整数秒；服务端按最大 2016 点可能上调）")
	if err := fs.Parse(pos); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: ai history 不接受位置参数 %v\n", fs.Args())
		return 2
	}
	if !aiHistoryRangesCLI[*span] {
		_, _ = fmt.Fprintf(c.stderr, "error: --range 必须为 30m|1h|6h|24h|7d|30d（当前 %q）\n", *span)
		return 2
	}
	if *step < 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: --step 必须为正整数秒\n")
		return 2
	}
	q := url.Values{}
	if v := strings.TrimSpace(*nodeID); v != "" {
		q.Set("node_id", v)
	}
	if v := strings.TrimSpace(*serviceID); v != "" {
		q.Set("service_id", v)
	}
	q.Set("range", *span)
	if *step > 0 {
		q.Set("step", fmt.Sprint(*step))
	}
	path := "/api/v1/ai/history?" + q.Encode()
	data, status, err := c.doRequest("GET", path, nil)
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}
	if status < 200 || status >= 300 {
		return c.failExit(status, data)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: 解析响应失败: %v\n", err)
		return 1
	}
	if code := c.emit(out); code != 0 {
		return code
	}
	if !c.jsonOut {
		// 显示服务端生效的 step_sec（Master 为限制最大 2016 点可能上调请求步长）。
		pts, _ := out["points"].([]any)
		_, _ = fmt.Fprintf(c.stdout, "range=%v step_sec=%v points=%d\n", out["range"], out["step_sec"], len(pts))
	}
	return 0
}
