package main

import (
	"flag"
	"fmt"
	"net/url"
)

func (c *cli) cmdAlerts(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: alerts 需要子命令 (list/rules/ack/silence)\n")
		return 2
	}
	switch sub {
	case "list":
		return c.cmdAlertsList(pos)
	case "rules":
		return c.cmdAlertsRules(pos)
	case "ack":
		return c.cmdAlertsAck(pos)
	case "silence":
		return c.cmdAlertSilence(pos)
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 alerts 子命令 %q\n", sub)
		return 2
	}
}

func (c *cli) cmdAlertsList(pos []string) int {
	fs := flag.NewFlagSet("alerts list", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	status := fs.String("status", "", "过滤: firing/resolved/acked")
	_ = fs.Parse(pos)
	path := "/api/v1/alerts/history"
	if *status != "" {
		path += "?status=" + url.QueryEscape(*status)
	}
	var out struct {
		Events      []map[string]any `json:"events"`
		FiringCount int              `json:"firing_count"`
	}
	if c.getJSON(path, &out) != 0 {
		return 1
	}
	if out.Events == nil {
		out.Events = []map[string]any{}
	}
	return c.emit(out)
}

func (c *cli) cmdAlertsRules(pos []string) int {
	var out struct {
		Rules []map[string]any `json:"rules"`
	}
	if c.getJSON("/api/v1/alerts/rules", &out) != 0 {
		return 1
	}
	if out.Rules == nil {
		out.Rules = []map[string]any{}
	}
	return c.emit(out)
}

func (c *cli) cmdAlertsAck(pos []string) int {
	if len(pos) == 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: alerts ack 需要事件 ID\n")
		return 2
	}
	var out struct {
		OK    bool           `json:"ok"`
		Event map[string]any `json:"event"`
	}
	if c.postJSON("/api/v1/alerts/history/"+url.PathEscape(pos[0])+"/ack", nil, &out) != 0 {
		return 1
	}
	return c.emit(out)
}
