package master

// jobs_export.go — 任务导出（JSON / CSV，规格 3.9）。
//
// CSV 用 Go encoding/csv 转义；不可信输出字段统一做电子表格公式前缀中和
// （=、+、-、@ 开头的值前置单引号）；附件文件名安全（仅任务 ID 白名单字符）。
// 导出内容不含任何凭据字段。

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// neutralizeCSVFormula 中和电子表格公式前缀。
func neutralizeCSVFormula(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@':
		return "'" + s
	}
	return s
}

// jobExportFilename 生成安全附件名（job ID 仅含白名单字符）。
func jobExportFilename(job BatchJob, format string) string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			return r
		}
		return '_'
	}, job.ID)
	return "job_" + safe + "." + format
}

// exportJobJSON 输出完整结构化导出（含全部授权可见的节点结果）。
func exportJobJSON(job BatchJob) ([]byte, error) {
	payload := map[string]any{
		"exported_at_unix": time.Now().Unix(),
		"job":              job,
	}
	return json.MarshalIndent(payload, "", "  ")
}

// exportJobCSV 输出表格兼容导出：节点、任务类型、结果、耗时、摘要与错误信息。
func exportJobCSV(job BatchJob) ([]byte, error) {
	var buf strings.Builder
	w := csv.NewWriter(&buf)
	header := []string{"job_id", "job_type", "group", "job_status", "node_id", "hostname", "node_status", "duration_ms", "summary", "error", "error_code"}
	if err := w.Write(header); err != nil {
		return nil, err
	}
	for _, res := range job.Results {
		summary := firstLine(res.Output)
		if res.Data != nil && res.Data.Package != nil && res.Data.Package.Supported {
			// P1-15：计数完整性与列表截断分别呈现（Truncated=计数下界；
			// ListTruncated=列表裁剪、计数精确）。
			pkg := res.Data.Package
			summary = fmt.Sprintf("可升级 %d 个包", pkg.AvailableCount)
			if pkg.Truncated {
				summary = "至少可升级 " + fmt.Sprint(pkg.AvailableCount) + " 个包"
			}
			if pkg.ListTruncated {
				summary += "（列表已截断）"
			}
		}
		summaryText, _ := truncateJobText(summary, 512)
		errText, _ := truncateJobText(res.Error, 512)
		record := []string{
			neutralizeCSVFormula(job.ID),
			neutralizeCSVFormula(job.Type),
			neutralizeCSVFormula(job.Group),
			neutralizeCSVFormula(job.Status),
			neutralizeCSVFormula(res.NodeID),
			neutralizeCSVFormula(res.Hostname),
			neutralizeCSVFormula(res.Status),
			strconv.FormatInt(res.DurationMs, 10),
			neutralizeCSVFormula(summaryText),
			neutralizeCSVFormula(errText),
			neutralizeCSVFormula(res.ErrorCode),
		}
		if err := w.Write(record); err != nil {
			return nil, err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, err
	}
	return []byte(buf.String()), nil
}

// firstLine 取首行非空文本作为 CSV 摘要。
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}
