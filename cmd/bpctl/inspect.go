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

type inspectionFinding struct {
	Check    string `json:"check"`
	Severity string `json:"severity"`
	Summary  string `json:"summary"`
	Detail   string `json:"detail,omitempty"`
}

type nodeInspectionResult struct {
	NodeID   string              `json:"node_id"`
	Name     string              `json:"name"`
	Status   string              `json:"status"`
	Message  string              `json:"message,omitempty"`
	Severity string              `json:"severity,omitempty"`
	Findings []inspectionFinding `json:"findings,omitempty"`
}

type inspectionDoc struct {
	Total   int                    `json:"total"`
	Results []nodeInspectionResult `json:"results"`
}

func (c *cli) cmdInspect(pos []string) int {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	group := fs.String("group", "", "节点分组")
	checks := fs.String("check", "", "巡检项: services,disks,kernel (逗号分隔)")
	stream := fs.Bool("stream", false, "逐行流式输出（默认已流式消费，此 flag 保留兼容）")
	failOn := fs.String("fail-on", "", "当任一节点严重度达到该级别时退出码 3: warning|error|critical")
	strict := fs.Bool("strict", false, "离线/不可用节点或巡检不完整时退出码 4")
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
			case "services", "disks", "kernel":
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

	doc := inspectionDoc{Results: []nodeInspectionResult{}}
	seen := map[string]bool{}
	expectedTotal := -1
	offline := false
	_, err := c.doStream(http.MethodPost, "/api/v1/inspections", body, func(r io.Reader) error {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			if expectedTotal < 0 {
				var env struct {
					Total int `json:"total"`
				}
				if err := json.Unmarshal([]byte(line), &env); err != nil {
					return fmt.Errorf("巡检首行格式无效: %v", err)
				}
				expectedTotal = env.Total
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
			doc.Results = append(doc.Results, nr)
		}
		return sc.Err()
	})
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}

	if expectedTotal >= 0 && len(doc.Results) != expectedTotal {
		msg := fmt.Sprintf("巡检不完整：期望 %d 个节点，实际收到 %d 个", expectedTotal, len(doc.Results))
		_, _ = fmt.Fprintf(c.stderr, "error: %s\n", msg)
		if *strict {
			return 4
		}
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

	if *stream {
		if expectedTotal >= 0 {
			_, _ = fmt.Fprintf(c.stdout, "{\"total\":%d}\n", expectedTotal)
		}
		for _, r := range doc.Results {
			b, err := json.Marshal(r)
			if err != nil {
				_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
				return 1
			}
			_, _ = c.stdout.Write(append(b, '\n'))
		}
		return 0
	}

	if c.jsonOut {
		if expectedTotal >= 0 {
			doc.Total = expectedTotal
		}
		return c.emit(doc)
	}
	_, _ = fmt.Fprintf(c.stdout, "total=%d\n", len(doc.Results))
	for _, r := range doc.Results {
		_, _ = fmt.Fprintf(c.stdout, "%s\t%s\t%s\t%s\t%s\n", r.NodeID, r.Name, r.Status, r.Severity, r.Message)
		for _, f := range r.Findings {
			_, _ = fmt.Fprintf(c.stdout, "  finding: %s %s %s\n", f.Severity, f.Check, f.Summary)
		}
	}
	return 0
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
