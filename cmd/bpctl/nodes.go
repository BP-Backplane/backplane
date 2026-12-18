package main

import (
	"flag"
	"fmt"
	"net/url"
)

func (c *cli) cmdNodes(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: nodes 需要子命令 (list/get/topo/metrics/dmesg)\n")
		return 2
	}
	switch sub {
	case "list":
		return c.cmdNodesList()
	case "get":
		return c.cmdNodeGet(pos)
	case "topo":
		return c.cmdNodeTopo(pos)
	case "metrics":
		return c.cmdNodeMetrics(pos)
	case "dmesg":
		return c.cmdNodeDmesg(pos)
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 nodes 子命令 %q\n", sub)
		return 2
	}
}

func (c *cli) nodeIDFrom(pos []string, what string) (string, []string, int) {
	if len(pos) == 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: %s 需要节点 ID\n", what)
		return "", nil, 2
	}
	return pos[0], pos[1:], 0
}

func (c *cli) cmdNodeGet(pos []string) int {
	id, _, code := c.nodeIDFrom(pos, "nodes get")
	if code != 0 {
		return code
	}
	var out map[string]any
	if c.getJSON("/api/v1/nodes/"+url.PathEscape(id), &out) != 0 {
		return 1
	}
	return c.emit(out)
}

func (c *cli) cmdNodeTopo(pos []string) int {
	id, _, code := c.nodeIDFrom(pos, "nodes topo")
	if code != 0 {
		return code
	}
	var out map[string]any
	if c.getJSON("/api/v1/nodes/"+url.PathEscape(id)+"/topology", &out) != 0 {
		return 1
	}
	return c.emit(out)
}

func (c *cli) cmdNodeMetrics(pos []string) int {
	fs := flag.NewFlagSet("nodes metrics", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	sinceTS := fs.Int64("since-ts", 0, "仅返回 since_ts 之后的采样（Unix 秒）")
	id, rest, code := c.nodeIDFrom(pos, "nodes metrics")
	if code != 0 {
		return code
	}
	_ = fs.Parse(rest)
	q := url.Values{}
	if *sinceTS > 0 {
		q.Set("since_ts", fmt.Sprint(*sinceTS))
	}
	path := "/api/v1/nodes/" + url.PathEscape(id) + "/metrics/history"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out map[string]any
	if c.getJSON(path, &out) != 0 {
		return 1
	}
	return c.emit(out)
}

func (c *cli) cmdNodeDmesg(pos []string) int {
	id, rest, code := c.nodeIDFrom(pos, "nodes dmesg")
	if code != 0 {
		return code
	}
	fs := flag.NewFlagSet("nodes dmesg", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	sinceIdx := fs.Int("since-idx", 0, "仅返回 since_idx 之后的增量条目")
	level := fs.String("level", "", "按级别过滤 (error/warn等)")
	_ = fs.Parse(rest)
	var out struct {
		OK      bool             `json:"ok"`
		NodeID  string           `json:"node_id"`
		Entries []map[string]any `json:"entries"`
		Total   int              `json:"total"`
		Incr    bool             `json:"incremental"`
	}
	q := url.Values{}
	if *sinceIdx > 0 {
		q.Set("since_idx", fmt.Sprint(*sinceIdx))
	}
	path := "/api/v1/nodes/" + url.PathEscape(id) + "/kernel-logs"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	if c.getJSON(path, &out) != 0 {
		return 1
	}
	if *level != "" {
		filtered := out.Entries[:0]
		for _, e := range out.Entries {
			lvl, _ := e["level"].(string)
			if lvl == *level {
				filtered = append(filtered, e)
			}
		}
		out.Entries = filtered
	}
	return c.emit(out)
}

func (c *cli) cmdNodesList() int {
	var raw struct {
		Nodes []map[string]any `json:"nodes"`
		Count int              `json:"count"`
	}
	if c.getJSON("/api/v1/nodes", &raw) != 0 {
		return 1
	}
	type row struct {
		ID       string `json:"id"`
		Hostname string `json:"hostname"`
		Status   string `json:"status"`
		Group    string `json:"group"`
		Agent    string `json:"agent_version"`
	}
	out := struct {
		Nodes []row `json:"nodes"`
		Count int   `json:"count"`
	}{Count: raw.Count}
	for _, n := range raw.Nodes {
		var r row
		r.ID, _ = n["id"].(string)
		r.Status, _ = n["status"].(string)
		r.Agent, _ = n["agent_version"].(string)
		if host, ok := n["host"].(map[string]any); ok {
			r.Hostname, _ = host["hostname"].(string)
		}
		if meta, ok := n["meta"].(map[string]any); ok {
			r.Group, _ = meta["group"].(string)
		}
		out.Nodes = append(out.Nodes, r)
	}
	if out.Nodes == nil {
		out.Nodes = []row{}
	}
	if c.jsonOut {
		return c.emit(out)
	}
	_, _ = fmt.Fprintf(c.stdout, "count=%d\n", out.Count)
	for _, r := range out.Nodes {
		_, _ = fmt.Fprintf(c.stdout, "%s\t%s\t%s\t%s\t%s\n", r.ID, r.Hostname, r.Status, r.Group, r.Agent)
	}
	return 0
}
