package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// 退出码优先级（inspect，首个命中者生效）：
//
//	2 参数错误（缺 --group、非法 flag/check/fail-on、未知 flag）
//	1 传输/契约失败（非 2xx、空流、缺 total/total 非法、畸形行、重复 node_id、
//	  截断流，以及无 --allow-partial 时的节点执行失败/离线节点）
//	4 --strict 下存在离线/不可用节点（仅当 --allow-partial 放行阶段 1 后）
//	3 --fail-on 严重度策略命中
//	0 全部干净
//
// 阶段 1 严格先于阶段 4：截断流恒为阶段 1（即使 --strict）；离线/执行失败节点
// 在无 --allow-partial 时恒为阶段 1（即使 --strict）；只有 --allow-partial 且
// --strict 同时设置时，离线节点才落入阶段 4。
//
// --json 聚合模式与人类可读表格在退出码判定前输出，保证策略命中/截断/执行失败时
// stdout 仍保留机器可读 findings；--stream 模式每条结果到达即写 stdout。

type inspectionFinding struct {
	Check    string `json:"check"`
	Severity string `json:"severity"`
	Summary  string `json:"summary"`
	Detail   string `json:"detail,omitempty"`
}

type inspectionHealthCoverage struct {
	Category string `json:"category"`
	State    string `json:"state"`
	Detail   string `json:"detail,omitempty"`
}

type nodeInspectionResult struct {
	NodeID   string                     `json:"node_id"`
	Name     string                     `json:"name"`
	Status   string                     `json:"status"`
	Message  string                     `json:"message,omitempty"`
	Severity string                     `json:"severity,omitempty"`
	Findings []inspectionFinding        `json:"findings,omitempty"`
	Health   []inspectionHealthCoverage `json:"health,omitempty"`
}

type inspectionDoc struct {
	Total   int                    `json:"total"`
	Results []nodeInspectionResult `json:"results"`
}

// parseInspectionTotal 校验 NDJSON 首行 total 信封：必须是含非负整数 total 的 JSON 对象。
func parseInspectionTotal(line string) (int, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &envelope); err != nil {
		return 0, fmt.Errorf("巡检信封首行格式无效: %v", err)
	}
	raw, ok := envelope["total"]
	if !ok || string(raw) == "null" {
		return 0, fmt.Errorf("巡检信封缺少 total 字段")
	}
	var total int
	if err := json.Unmarshal(raw, &total); err != nil {
		return 0, fmt.Errorf("巡检信封 total 非整数: %v", err)
	}
	if total < 0 {
		return 0, fmt.Errorf("巡检信封 total 为负数: %d", total)
	}
	return total, nil
}

func (c *cli) cmdInspect(pos []string) int {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	group := fs.String("group", "", "节点分组")
	checks := fs.String("check", "", "巡检项: services,disks,kernel,raid,smart,network,firmware,pressure (逗号分隔)")
	stream := fs.Bool("stream", false, "每条节点结果到达即逐行输出 NDJSON（含首行 total 信封）")
	failOn := fs.String("fail-on", "", "当任一节点严重度达到该级别时退出码 3: warning|error|critical")
	strict := fs.Bool("strict", false, "离线/不可用节点或巡检不完整时退出码 4")
	allowPartial := fs.Bool("allow-partial", false, "节点执行失败/离线时不强制退出码 1")
	if err := fs.Parse(pos); err != nil {
		return 2
	}
	if *group == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: inspect 需要 --group\n")
		return 2
	}
	threshold, hasThreshold, ok := parseFailOn(*failOn)
	if !ok {
		_, _ = fmt.Fprintf(c.stderr, "error: 无效 --fail-on %q (期望 warning|error|critical)\n", *failOn)
		return 2
	}
	var checkList []string
	checkProvided := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "check" {
			checkProvided = true
		}
	})
	if checkProvided {
		for _, item := range strings.Split(*checks, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if item == "disk" {
				item = "disks"
			}
			switch item {
			case "services", "disks", "kernel", "raid", "smart", "network", "firmware", "pressure":
			default:
				_, _ = fmt.Fprintf(c.stderr, "error: 未知巡检项 %q\n", item)
				return 2
			}
			checkList = append(checkList, item)
		}
	}
	body := map[string]any{"group": *group}
	if checkProvided {
		if checkList == nil {
			checkList = []string{}
		}
		body["checks"] = checkList
	}

	var (
		doc           inspectionDoc
		seen          = map[string]bool{}
		expectedTotal = -1
		offline       bool
		nodeFailed    bool
		streamStarted bool
	)
	_, err := c.doStream(http.MethodPost, "/api/v1/inspections", body, func(r io.Reader) error {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			streamStarted = true
			if expectedTotal < 0 {
				total, err := parseInspectionTotal(line)
				if err != nil {
					return err
				}
				expectedTotal = total
				if *stream {
					if _, err := fmt.Fprintln(c.stdout, line); err != nil {
						return err
					}
				}
				continue
			}
			var nr nodeInspectionResult
			if err := json.Unmarshal([]byte(line), &nr); err != nil {
				return fmt.Errorf("巡检结果行格式无效: %v", err)
			}
			if nr.NodeID == "" {
				return fmt.Errorf("巡检结果缺少 node_id")
			}
			if seen[nr.NodeID] {
				return fmt.Errorf("重复的节点巡检结果 %q", nr.NodeID)
			}
			seen[nr.NodeID] = true
			if nr.Status == "offline" || nr.Severity == "offline" {
				offline = true
			}
			// nodeFailed 只统计执行失败（非 success/offline 的状态）；离线节点单独走
			// offline 标记，避免与 --strict 的退出码 4 抢占退出码 1。
			if nr.Status != "success" && nr.Status != "offline" {
				nodeFailed = true
			}
			doc.Results = append(doc.Results, nr)
			if *stream {
				b, err := json.Marshal(nr)
				if err != nil {
					return fmt.Errorf("巡检结果序列化失败: %v", err)
				}
				if _, err := c.stdout.Write(append(b, '\n')); err != nil {
					return err
				}
			}
		}
		return sc.Err()
	})

	// 先输出机器可读结果（含部分结果），再判定退出码：保证 --json 模式在退出码
	// 3/4/1 时 stdout 仍保留 findings。
	if !*stream && streamStarted {
		if c.jsonOut {
			if expectedTotal >= 0 {
				doc.Total = expectedTotal
			}
			_ = c.emit(doc)
		} else {
			c.printInspectTable(doc)
		}
	}

	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}
	if expectedTotal < 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: 巡检流为空（缺少 {\"total\":N} 信封）\n")
		return 1
	}
	// 退出码判定顺序与顶部契约严格一致（2→1→4→3→0，首个命中者生效）：
	// 阶段 1 严格先于阶段 4：
	//   - 截断流（len(doc.Results) != expectedTotal）恒为阶段 1（即使 --strict）；
	//   - 无 --allow-partial 时的节点执行失败/离线节点恒为阶段 1（即使 --strict）；
	// 阶段 4：仅当 --allow-partial 放行阶段 1 后，--strict 下存在离线/不可用节点 → 4；
	// 阶段 3：--fail-on 严重度策略命中 → 3；
	// 阶段 0：全部干净 → 0。
	if !*allowPartial && (nodeFailed || offline) {
		_, _ = fmt.Fprintf(c.stderr, "error: 存在执行失败/离线节点（--allow-partial 可容忍）\n")
		return 1
	}
	if len(doc.Results) != expectedTotal {
		msg := fmt.Sprintf("巡检不完整：期望 %d 个节点，实际收到 %d 个", expectedTotal, len(doc.Results))
		_, _ = fmt.Fprintf(c.stderr, "error: %s\n", msg)
		return 1
	}
	if *strict && offline {
		_, _ = fmt.Fprintf(c.stderr, "error: --strict 下存在离线/不可用节点\n")
		return 4
	}
	if hasThreshold {
		for _, nr := range doc.Results {
			if severityRank(nr.Severity, nr.Status) >= threshold {
				_, _ = fmt.Fprintf(c.stderr, "error: 节点 %s 严重度 %s 达到 --fail-on %s 阈值\n", nr.NodeID, nr.Severity, *failOn)
				return 3
			}
		}
	}
	return 0
}

// printInspectTable 输出人类可读巡检表格（含健康 coverage）。
func (c *cli) printInspectTable(doc inspectionDoc) {
	_, _ = fmt.Fprintf(c.stdout, "total=%d\n", len(doc.Results))
	for _, r := range doc.Results {
		_, _ = fmt.Fprintf(c.stdout, "%s\t%s\t%s\t%s\t%s\n", r.NodeID, r.Name, r.Status, r.Severity, r.Message)
		for _, f := range r.Findings {
			_, _ = fmt.Fprintf(c.stdout, "  finding: %s %s %s\n", f.Severity, f.Check, f.Summary)
		}
		for _, h := range r.Health {
			_, _ = fmt.Fprintf(c.stdout, "  health: %s %s %s\n", h.Category, h.State, h.Detail)
		}
	}
}

func parseFailOn(s string) (int, bool, bool) {
	switch s {
	case "":
		return 0, false, true
	case "warning":
		return 1, true, true
	case "error":
		return 2, true, true
	case "critical":
		return 3, true, true
	default:
		return 0, false, false
	}
}

func severityRank(severity, status string) int {
	switch strings.ToLower(severity) {
	case "critical":
		return 3
	case "error":
		return 2
	case "warning":
		return 1
	case "offline":
		return 0
	default:
		if strings.EqualFold(status, "failed") {
			return 2
		}
		return 0
	}
}
