package main

import (
	"flag"
	"fmt"
	"net/url"

	"git.itouc.cn/Backplane/backplane/pkg/buildinfo"
)

func (c *cli) cmdHealth() int {
	var out map[string]any
	if c.getJSON("/api/v1/health", &out) != 0 {
		return 1
	}
	if c.jsonOut {
		return c.emit(out)
	}
	_, _ = fmt.Fprintf(c.stdout, "status=%v online=%v/%v active_sessions=%v\n",
		out["status"], out["online_nodes"], out["total_nodes"], out["active_sessions"])
	return 0
}

func (c *cli) cmdSummary() int {
	var out map[string]any
	if c.getJSON("/api/v1/cluster/summary", &out) != 0 {
		return 1
	}
	if c.jsonOut {
		return c.emit(out)
	}
	_, _ = fmt.Fprintf(c.stdout, "nodes_online=%v nodes_total=%v cpu_cores_total=%v cpu_usage_pct=%v\n",
		out["nodes_online"], out["nodes_total"], out["cpu_cores_total"], out["cpu_usage_pct"])
	_, _ = fmt.Fprintf(c.stdout, "mem_total_bytes=%v mem_used_bytes=%v storage_total_bytes=%v storage_used_bytes=%v net_rx_bps=%v\n",
		out["mem_total_bytes"], out["mem_used_bytes"], out["storage_total_bytes"], out["storage_used_bytes"], out["net_rx_bps"])
	return 0
}

func (c *cli) cmdVersion() int {
	out := map[string]any{
		"name":       "bpctl",
		"version":    buildinfo.Version,
		"commit":     buildinfo.Commit,
		"build_time": buildinfo.BuildTime,
	}
	if c.jsonOut {
		return c.emit(out)
	}
	_, _ = fmt.Fprintf(c.stdout, "bpctl %s (%s %s)\n", buildinfo.Version, buildinfo.Commit, buildinfo.BuildTime)
	return 0
}

func (c *cli) cmdAI(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: ai 需要子命令 (overview/endpoints/node)\n")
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

func (c *cli) cmdBMC(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: bmc 需要子命令 (list)\n")
		return 2
	}
	switch sub {
	case "list":
		var out struct {
			BMCs []map[string]any `json:"bmcs"`
		}
		if c.getJSON("/api/v1/bmc", &out) != 0 {
			return 1
		}
		if out.BMCs == nil {
			out.BMCs = []map[string]any{}
		}
		return c.emit(out)
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 bmc 子命令 %q\n", sub)
		return 2
	}
}

func (c *cli) cmdAudit(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: audit 需要子命令 (list)\n")
		return 2
	}
	switch sub {
	case "list":
		fs := flag.NewFlagSet("audit list", flag.ContinueOnError)
		fs.SetOutput(c.stderr)
		nodeID := fs.String("node-id", "", "按节点 ID 过滤")
		category := fs.String("category", "", "按分类过滤")
		status := fs.String("status", "", "按状态过滤: success/failed")
		limit := fs.Int("limit", 50, "返回条数上限")
		offset := fs.Int("offset", 0, "偏移")
		q := fs.String("q", "", "关键词")
		_ = fs.Parse(pos)
		query := url.Values{}
		if *nodeID != "" {
			query.Set("node_id", *nodeID)
		}
		if *category != "" {
			query.Set("category", *category)
		}
		if *status != "" {
			query.Set("status", *status)
		}
		if *limit > 0 {
			query.Set("limit", fmt.Sprint(*limit))
		}
		if *offset > 0 {
			query.Set("offset", fmt.Sprint(*offset))
		}
		if *q != "" {
			query.Set("q", *q)
		}
		path := "/api/v1/audit"
		if len(query) > 0 {
			path += "?" + query.Encode()
		}
		var out struct {
			Events []map[string]any `json:"events"`
			Total  int              `json:"total"`
		}
		if c.getJSON(path, &out) != 0 {
			return 1
		}
		if out.Events == nil {
			out.Events = []map[string]any{}
		}
		return c.emit(out)
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 audit 子命令 %q\n", sub)
		return 2
	}
}
