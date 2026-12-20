package main

// bmc.go — bpctl bmc：BMC 设备清单、电源控制与操作验证巡检。
//
//	power      POST /api/v1/bmc/power            （admin；受限令牌 403）
//	operation  GET  /api/v1/bmc/operations/{id}  （admin；受限令牌 403）
//
// 验证状态机（pkg/protocol/bmc_verification.go 契约）：
//
//	verification     agent_recovery  CLI 动作
//	requested        任意            继续轮询
//	dispatched       任意            继续轮询
//	verifying        任意            继续轮询
//	verified(on/off) N/A             成功 exit 0
//	verified(cycle)  waiting         继续轮询
//	verified(cycle)  recovered       成功 exit 0
//	verified(cycle)  unavailable     终态部分验证 exit 3
//	verified(cycle)  （缺失）         旧服务器仅物理验证：exit 0 + 明示未确认恢复
//	verified(cycle)  未知非空值       协议错误 exit 1（不得当作旧服务器缺失）
//	waiting_agent    任意            终态未验证 exit 3
//	timed_out        任意            终态失败 exit 3
//	indeterminate    任意            终态未知 exit 3
//	dispatch failed  任意            exit 1
//	未知状态          任意            协议错误 exit 1

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func (c *cli) cmdBMC(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: bmc 需要子命令 (list/power/operation)\n")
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
	case "power":
		return c.cmdBmcPower(pos)
	case "operation":
		return c.cmdBmcOperation(pos)
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 bmc 子命令 %q\n", sub)
		return 2
	}
}

// bmcDispatchResponse 是 POST /api/v1/bmc/power 的成功响应信封。
type bmcDispatchResponse struct {
	OK                 bool           `json:"ok"`
	ViaNode            string         `json:"via_node"`
	Output             string         `json:"output"`
	Data               map[string]any `json:"data"`
	OperationID        string         `json:"operation_id"`
	DispatchStatus     string         `json:"dispatch_status"`
	VerificationStatus string         `json:"verification_status"`
}

func (c *cli) cmdBmcPower(pos []string) int {
	fs := flag.NewFlagSet("bmc power", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	targetIP := fs.String("target-ip", "", "BMC 目标 IP（必填，合法 IPv4/IPv6）")
	operation := fs.String("operation", "", "电源操作: on|off|cycle（必填）")
	confirm := fs.Bool("confirm", false, "off/cycle 必须显式携带")
	wait := fs.Bool("wait", false, "轮询 GET /api/v1/bmc/operations/{id} 直至终态")
	timeout := fs.Duration("timeout", 180*time.Second, "--wait 总预算（Ctrl+C/截止取消同样退出 4）")
	interval := fs.Duration("interval", 5*time.Second, "--wait 轮询间隔")
	username := fs.String("username", "", "显式 BMC 用户名（缺省用 Master 已存凭据）")
	passwordStdin := fs.Bool("password-stdin", false, "从 stdin 读取 BMC 密码（避免密码进命令行；需配合 --username）")
	if err := fs.Parse(pos); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: bmc power 不接受位置参数 %v\n", fs.Args())
		return 2
	}
	if _, err := netip.ParseAddr(strings.TrimSpace(*targetIP)); err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: --target-ip 必须为合法 IP 地址（当前 %q）\n", *targetIP)
		return 2
	}
	op := strings.ToLower(strings.TrimSpace(*operation))
	switch op {
	case "on", "off", "cycle":
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: --operation 必须为 on|off|cycle（当前 %q）\n", *operation)
		return 2
	}
	if (op == "off" || op == "cycle") && !*confirm {
		_, _ = fmt.Fprintf(c.stderr, "error: %s 为危险操作，必须携带 --confirm\n", op)
		return 2
	}
	if *timeout <= 0 || *interval <= 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: --timeout 与 --interval 必须为正\n")
		return 2
	}
	if *passwordStdin && strings.TrimSpace(*username) == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: --password-stdin 需要配合 --username\n")
		return 2
	}

	body := map[string]any{
		"target_ip": strings.TrimSpace(*targetIP),
		"operation": op,
		"confirm":   *confirm,
	}
	if u := strings.TrimSpace(*username); u != "" {
		pass, rerr := readStdinLine(bpctlStdin)
		if rerr != nil {
			_, _ = fmt.Fprintf(c.stderr, "error: 读取 stdin 密码失败: %v\n", rerr)
			return 1
		}
		body["username"] = u
		body["password"] = pass
	}

	// POST 恰好一次；失败绝不重发。使用禁止跟随重定向的客户端：
	// 307/308 下共享客户端会重放 POST body 产生第二次电源 POST（R12-P1-02）。
	data, status, err := c.doRequestNoRedirect(http.MethodPost, "/api/v1/bmc/power", body)
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}
	if status == http.StatusConflict {
		_, _ = fmt.Fprintf(c.stderr, "error: 该 BMC 已有电源操作正在验证中（HTTP 409）: %s\n", strings.TrimSpace(string(data)))
		return 1
	}
	if status >= 300 && status < 400 {
		_, _ = fmt.Fprintf(c.stderr, "error: 派发遇到重定向 HTTP %d（不跟随，POST 已恰好发送一次）: %s\n", status, strings.TrimSpace(string(data)))
		return 1
	}
	if status < 200 || status >= 300 {
		// 失败派发响应可能携带 operation_id：保留供 bpctl bmc operation 复查。
		var failEnv struct {
			Error       string `json:"error"`
			OperationID string `json:"operation_id"`
		}
		_ = json.Unmarshal(data, &failEnv)
		msg := strings.TrimSpace(failEnv.Error)
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", status)
		}
		if failEnv.OperationID != "" {
			_, _ = fmt.Fprintf(c.stderr, "error: %s (HTTP %d, operation_id=%s，可用 bpctl bmc operation %s 查询)\n", msg, status, failEnv.OperationID, failEnv.OperationID)
		} else {
			_, _ = fmt.Fprintf(c.stderr, "error: %s (HTTP %d)\n", msg, status)
		}
		return 1
	}
	var dispatch bmcDispatchResponse
	if err := json.Unmarshal(data, &dispatch); err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: 解析派响应失败: %v\n", err)
		return 1
	}
	if strings.TrimSpace(dispatch.OperationID) == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: 派发响应缺少 operation_id（协议错误）\n")
		return 1
	}
	if !*wait {
		return c.emit(dispatchEnvelopeMap(dispatch))
	}
	return c.bmcWaitPoll(dispatch.OperationID, op, *timeout, *interval)
}

// dispatchEnvelopeMap 把派发响应转成 map 输出（保留服务端原始字段）。
func dispatchEnvelopeMap(d bmcDispatchResponse) map[string]any {
	return map[string]any{
		"ok":                  d.OK,
		"via_node":            d.ViaNode,
		"output":              d.Output,
		"data":                d.Data,
		"operation_id":        d.OperationID,
		"dispatch_status":     d.DispatchStatus,
		"verification_status": d.VerificationStatus,
	}
}

// bmcPollRequestTimeout 是单次轮询 GET 的请求超时上限；实际每次请求还会被
// --wait 剩余总预算进一步截断（见 bmcWaitPoll），保证总等待不超过广告超时。
const bmcPollRequestTimeout = 30 * time.Second

// bmcWaitPoll 轮询操作验证进度直至终态/预算耗尽。返回退出码：
// 0 成功；1 协议/服务端错误；3 终态未验证；4 客户端超时/取消。
// --json 模式下 stdout 只输出最终一个 JSON 文档（轮询进度走 stderr）。
func (c *cli) bmcWaitPoll(opID, operation string, timeout, interval time.Duration) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	deadline := time.Now().Add(timeout)
	path := "/api/v1/bmc/operations/" + url.PathEscape(opID)

	var last map[string]any
	for {
		if !time.Now().Before(deadline) {
			return c.bmcWaitTimeoutExit(opID, last)
		}
		// 每次请求的超时被剩余总预算截断：临近 deadline 发起的请求
		// 不可能把整体等待拖过 --timeout。
		reqTimeout := bmcPollRequestTimeout
		if remaining := time.Until(deadline); remaining < reqTimeout {
			reqTimeout = remaining
		}
		reqCtx, cancel := context.WithTimeout(ctx, reqTimeout)
		data, status, err := c.doRequestContext(reqCtx, http.MethodGet, path, nil)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return c.bmcWaitTimeoutExit(opID, last)
			}
			// 瞬时 GET 失败（网络/请求截止）：仅在总预算内重试。
			_, _ = fmt.Fprintf(c.stderr, "warning: 轮询失败（预算内重试）: %v\n", err)
			if !sleepWithin(ctx, interval, deadline) {
				return c.bmcWaitTimeoutExit(opID, last)
			}
			continue
		}
		switch status {
		case http.StatusOK:
			var insp map[string]any
			if err := json.Unmarshal(data, &insp); err != nil {
				_, _ = fmt.Fprintf(c.stderr, "error: 解析操作进度失败: %v\n", err)
				return 1
			}
			if got, _ := insp["operation_id"].(string); got != opID {
				_, _ = fmt.Fprintf(c.stderr, "error: 操作身份不匹配（期望 %q，得到 %q）\n", opID, got)
				return 1
			}
			last = insp
			verdict, code, note := bmcWaitVerdict(insp, operation)
			_, _ = fmt.Fprintf(c.stderr, "bmc 轮询 %s: verification=%v dispatch=%v agent_recovery=%v\n",
				opID, insp["verification_status"], insp["dispatch_status"], insp["agent_recovery"])
			if code >= 0 {
				if ec := c.emit(insp); ec != 0 {
					return ec
				}
				if !c.jsonOut && note != "" {
					_, _ = fmt.Fprintln(c.stdout, note)
				}
				if !c.jsonOut && verdict != "" {
					_, _ = fmt.Fprintf(c.stderr, "终态: %s\n", verdict)
				}
				return code
			}
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			return c.failExit(status, data)
		case http.StatusRequestTimeout, http.StatusTooManyRequests:
			// 408/429：文档化瞬时失败，预算内重试。
			_, _ = fmt.Fprintf(c.stderr, "warning: 轮询 HTTP %d（预算内重试）\n", status)
		default:
			if status >= 500 {
				// 5xx：瞬时失败，预算内重试。
				_, _ = fmt.Fprintf(c.stderr, "warning: 轮询 HTTP %d（预算内重试）\n", status)
			} else {
				// 其余 4xx 不在瞬时失败清单内：协议/服务端错误，立即停止。
				return c.failExit(status, data)
			}
		}
		if !sleepWithin(ctx, interval, deadline) {
			return c.bmcWaitTimeoutExit(opID, last)
		}
	}
}

// bmcWaitVerdict 按验证状态机返回 (人类可读终态描述, 退出码, 输出附注)；
// code == -1 表示继续轮询。
func bmcWaitVerdict(insp map[string]any, operation string) (string, int, string) {
	ver, _ := insp["verification_status"].(string)
	dispatch, _ := insp["dispatch_status"].(string)
	if dispatch == "failed" {
		return "派发失败", 1, ""
	}
	switch ver {
	case "requested", "dispatched", "verifying":
		return "", -1, ""
	case "verified":
		if operation == "cycle" {
			// agent_recovery 契约（pkg/protocol/bmc_verification.go）：
			// waiting/recovered/unavailable；缺失（omitempty）= 旧服务器仅物理验证；
			// 未知非空值 = 协议错误，不得落入旧服务器分支。
			recRaw, present := insp["agent_recovery"]
			rec, isStr := recRaw.(string)
			if !isStr && present {
				return fmt.Sprintf("协议错误: agent_recovery 非字符串（%T）", recRaw), 1, ""
			}
			switch rec {
			case "waiting":
				return "", -1, ""
			case "recovered":
				return "cycle 物理验证通过且 Agent 已恢复", 0, ""
			case "unavailable":
				return "cycle 物理验证通过，但受控主机不可用（agent_recovery=unavailable）", 3, ""
			case "":
				// 旧服务器无 agent_recovery 元数据：只报告物理验证。
				return "cycle 物理验证通过（旧服务器无 Agent 恢复元数据，未确认 Agent 恢复）", 0,
					"仅物理验证可用：未携带 agent_recovery 元数据，未确认受控主机恢复。"
			default:
				return "协议错误: 未知 agent_recovery " + fmt.Sprintf("%q", rec), 1, ""
			}
		}
		return "物理验证通过（" + operation + "）", 0, ""
	case "waiting_agent", "timed_out", "indeterminate":
		return "终态未验证: " + ver, 3, ""
	default:
		return "协议错误: 未知 verification_status " + fmt.Sprintf("%q", ver), 1, ""
	}
}

// bmcWaitTimeoutExit 超时/取消：输出最后已知状态（JSON 模式保持单个可解析文档），退出 4。
func (c *cli) bmcWaitTimeoutExit(opID string, last map[string]any) int {
	doc := last
	if doc == nil {
		doc = map[string]any{"operation_id": opID, "wait": "timeout", "error": "轮询预算耗尽，未获得任何操作状态"}
	}
	if code := c.emit(doc); code != 0 {
		return code
	}
	_, _ = fmt.Fprintln(c.stderr, "wait: 超时/取消，已输出最后已知状态（退出码 4）")
	return 4
}

// sleepWithin 等待 interval 或 deadline 先到；ctx 取消或 deadline 耗尽返回 false。
func sleepWithin(ctx context.Context, interval time.Duration, deadline time.Time) bool {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	tick := time.NewTimer(interval)
	defer tick.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-tick.C:
		return true
	case <-timer.C:
		return false
	}
}

func readStdinLine(r io.Reader) (string, error) {
	if r == nil {
		return "", fmt.Errorf("无 stdin")
	}
	var buf []byte
	one := make([]byte, 1)
	for len(buf) < 4096 {
		n, err := r.Read(one)
		if n > 0 {
			if one[0] == '\n' {
				break
			}
			buf = append(buf, one[0])
		}
		if err != nil {
			if err == io.EOF && len(buf) > 0 {
				break
			}
			if err == io.EOF {
				return "", nil
			}
			return "", err
		}
	}
	return strings.TrimRight(string(buf), "\r"), nil
}

func (c *cli) cmdBmcOperation(pos []string) int {
	fs := flag.NewFlagSet("bmc operation", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	if err := fs.Parse(pos); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintf(c.stderr, "error: bmc operation 需要 operation ID（用法: bmc operation <operation-id>）\n")
		return 2
	}
	id := fs.Args()[0]
	var out map[string]any
	if c.getJSON("/api/v1/bmc/operations/"+url.PathEscape(id), &out) != 0 {
		return 1
	}
	return c.emit(out)
}
