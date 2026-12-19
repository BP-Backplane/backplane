package main

// silences.go — bpctl alerts silence：告警维护窗口（静默）管理。
//
//	list    GET    /api/v1/alerts/silences          （viewer + alerts.read）
//	preview POST   /api/v1/alerts/silences/preview  （operator；受限令牌 403）
//	create  POST   /api/v1/alerts/silences          （operator；受限令牌 403）
//	delete  DELETE /api/v1/alerts/silences/{id}     （operator；受限令牌 403）
//
// 服务端校验（alert_silence.go，客户端先行镜像，非法请求不发往服务器）：
// name/reason 必填；node_ids/groups/rule_types 至少一个非空；starts>0 且 ends>starts；
// weekly 重复须 weekday(mon..sun)、hour 0-23（显式 0 保留）、minute 0-59、合法 IANA 时区。

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func (c *cli) cmdAlertSilence(pos []string) int {
	if len(pos) == 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: alerts silence 需要子命令 (list/preview/create/delete)\n")
		return 2
	}
	switch pos[0] {
	case "list":
		return c.silenceList(pos[1:])
	case "preview":
		return c.silenceWrite("preview", pos[1:])
	case "create":
		return c.silenceWrite("create", pos[1:])
	case "delete":
		return c.silenceDelete(pos[1:])
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 alerts silence 子命令 %q\n", pos[0])
		return 2
	}
}

func (c *cli) silenceList(pos []string) int {
	fs := flag.NewFlagSet("alerts silence list", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	if err := fs.Parse(pos); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: alerts silence list 不接受位置参数 %v\n", fs.Args())
		return 2
	}
	var out struct {
		Silences []map[string]any `json:"silences"`
	}
	if c.getJSON("/api/v1/alerts/silences", &out) != 0 {
		return 1
	}
	if out.Silences == nil {
		out.Silences = []map[string]any{}
	}
	return c.emit(out)
}

// parseSilenceTime 接受 Unix 秒或 RFC3339 时间戳，统一转为服务端 Unix 秒表示。
func parseSilenceTime(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("时间不能为空")
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Unix(), nil
	}
	return 0, fmt.Errorf("%q 不是 Unix 秒或 RFC3339 时间", s)
}

var silenceWeekdays = map[string]bool{"mon": true, "tue": true, "wed": true, "thu": true, "fri": true, "sat": true, "sun": true}

// silenceBody 解析 preview/create 共享 flags 并构建请求体；返回 nil 表示已报错。
func (c *cli) silenceBody(sub string, pos []string) (map[string]any, int) {
	fs := flag.NewFlagSet("alerts silence "+sub, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	name := fs.String("name", "", "窗口名称（必填）")
	reason := fs.String("reason", "", "原因（必填）")
	nodeIDs := fs.String("node-ids", "", "逗号分隔节点 ID")
	groups := fs.String("groups", "", "逗号分隔分组")
	ruleTypes := fs.String("rule-types", "", "逗号分隔规则类型")
	startsAt := fs.String("starts-at", "", "开始时间（Unix 秒或 RFC3339，必填）")
	endsAt := fs.String("ends-at", "", "结束时间（Unix 秒或 RFC3339，必填且晚于开始）")
	recur := fs.String("recur", "", "重复类型: 留空（一次性）| weekly")
	recurWeekday := fs.String("recur-weekday", "", "weekly 必填: mon..sun")
	recurHour := fs.String("recur-hour", "", "weekly 本地小时 0-23（显式 0 保留）")
	recurMinute := fs.String("recur-minute", "", "weekly 本地分钟 0-59（显式 0 保留）")
	recurTimezone := fs.String("recur-timezone", "Local", "weekly IANA 时区（默认 Local）")
	if err := fs.Parse(pos); err != nil {
		return nil, 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: alerts silence %s 不接受位置参数 %v\n", sub, fs.Args())
		return nil, 2
	}

	nameVal, reasonVal := strings.TrimSpace(*name), strings.TrimSpace(*reason)
	if nameVal == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: --name 必填\n")
		return nil, 2
	}
	if reasonVal == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: --reason 必填\n")
		return nil, 2
	}
	nl, gl, rl := splitCSVList(*nodeIDs), splitCSVList(*groups), splitCSVList(*ruleTypes)
	if len(nl) == 0 && len(gl) == 0 && len(rl) == 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: 必须至少指定一个范围维度（--node-ids / --groups / --rule-types）\n")
		return nil, 2
	}
	start, err := parseSilenceTime(*startsAt)
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: --starts-at %v\n", err)
		return nil, 2
	}
	end, err := parseSilenceTime(*endsAt)
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: --ends-at %v\n", err)
		return nil, 2
	}
	if start <= 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: --starts-at 必须为正 Unix 时间戳\n")
		return nil, 2
	}
	if end <= start {
		_, _ = fmt.Fprintf(c.stderr, "error: --ends-at 必须晚于 --starts-at\n")
		return nil, 2
	}

	body := map[string]any{
		"name":           nameVal,
		"reason":         reasonVal,
		"starts_at_unix": start,
		"ends_at_unix":   end,
	}
	if len(nl) > 0 {
		body["node_ids"] = nl
	}
	if len(gl) > 0 {
		body["groups"] = gl
	}
	if len(rl) > 0 {
		body["rule_types"] = rl
	}
	switch strings.ToLower(strings.TrimSpace(*recur)) {
	case "":
	case "weekly":
		body["recur"] = "weekly"
		wd := strings.ToLower(strings.TrimSpace(*recurWeekday))
		if !silenceWeekdays[wd] {
			_, _ = fmt.Fprintf(c.stderr, "error: --recur-weekday 必须为 mon..sun（当前 %q）\n", *recurWeekday)
			return nil, 2
		}
		body["recur_weekday"] = wd
		// recur_hour 必填（服务端对 nil 拒绝）；显式 0 必须保留为 0。
		hour, err := parseSilenceHour(*recurHour, 0, 23, "hour")
		if err != nil {
			_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
			return nil, 2
		}
		body["recur_hour"] = hour
		// recur_minute 可选；显式提供时校验并保留 0。
		if strings.TrimSpace(*recurMinute) != "" {
			minute, err := parseSilenceHour(*recurMinute, 0, 59, "minute")
			if err != nil {
				_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
				return nil, 2
			}
			body["recur_minute"] = minute
		}
		tz := strings.TrimSpace(*recurTimezone)
		if tz == "" {
			_, _ = fmt.Fprintf(c.stderr, "error: --recur-timezone 不能为空（IANA 时区，如 Asia/Shanghai）\n")
			return nil, 2
		}
		if _, err := time.LoadLocation(tz); err != nil {
			_, _ = fmt.Fprintf(c.stderr, "error: --recur-timezone %q 无效: %v\n", tz, err)
			return nil, 2
		}
		body["recur_timezone"] = tz
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: --recur 仅支持留空或 weekly（当前 %q）\n", *recur)
		return nil, 2
	}
	return body, 0
}

// parseSilenceHour 解析 0-23/0-59 的整数值；空串报错（调用方自行决定是否可省略）。
func parseSilenceHour(s string, lo, hi int, label string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return lo, fmt.Errorf("weekly 重复必须指定 --recur-%s（0-%d，显式 0 保留）", label, hi)
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("--recur-%s 须为 %d-%d 的整数（当前 %q）", label, lo, hi, s)
	}
	return n, nil
}

func (c *cli) silenceWrite(sub string, pos []string) int {
	body, code := c.silenceBody(sub, pos)
	if code != 0 {
		return code
	}
	path := "/api/v1/alerts/silences"
	if sub == "preview" {
		path += "/preview"
	}
	var out map[string]any
	if c.postJSON(path, body, &out) != 0 {
		return 1
	}
	return c.emit(out)
}

func (c *cli) silenceDelete(pos []string) int {
	fs := flag.NewFlagSet("alerts silence delete", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	if err := fs.Parse(pos); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintf(c.stderr, "error: alerts silence delete 需要窗口 ID（用法: alerts silence delete <id>）\n")
		return 2
	}
	id := fs.Args()[0]
	data, status, err := c.doRequest(http.MethodDelete, "/api/v1/alerts/silences/"+url.PathEscape(id), nil)
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}
	if status < 200 || status >= 300 {
		return c.failExit(status, data)
	}
	var out map[string]any
	if len(data) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			_, _ = fmt.Fprintf(c.stderr, "error: 解析响应失败: %v\n", err)
			return 1
		}
		return c.emit(out)
	}
	return c.emit(map[string]any{"ok": true})
}
