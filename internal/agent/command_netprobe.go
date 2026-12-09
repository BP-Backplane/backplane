package agent

// Master command handler for net_probe: staged DNS/TCP/HTTP(S) connectivity
// probing from the agent node. Pure Go — zero exec, zero shell. Registered via
// init() so shared files (command.go / commands.go) never need modification.

import (
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func init() {
	registerCommand(protocol.ActionNetProbe, handleNetProbe)
	registerTimeout(protocol.ActionNetProbe, 15*time.Second)
}

// netProbeHTTPRedirectLimit bounds redirect following so a hostile/looping
// server can't burn the whole timeout budget.
const netProbeHTTPRedirectLimit = 3

// handleNetProbe executes one staged connectivity probe and reports per-stage
// timings even on partial failure (see protocol.NetProbeResult field comments).
func handleNetProbe(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	// 反序列化 params → NetProbeRequest（json.Marshal 再 Unmarshal，仓库既有 handler 习惯）。
	var original protocol.NetProbeRequest
	if raw, ok := req.Params["request"]; ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &original)
		}
	} else if len(req.Params) > 0 {
		// 兼容扁平 params（host/mode/... 直接挂在 params 下）。
		if b, err := json.Marshal(req.Params); err == nil {
			_ = json.Unmarshal(b, &original)
		}
	}

	// 强制经协议层规整化校验，杜绝参数注入与病态参数。
	req2, err := protocol.ValidateNetProbeRequest(original)
	if err != nil {
		result := protocol.NetProbeResult{
			Host:      original.Host,
			Mode:      original.Mode,
			ErrorKind: protocol.NetErrorKindInvalid,
			Error:     err.Error(),
		}
		return protocol.CommandResponse{
			OK:    false,
			Error: err.Error(),
			Data:  map[string]any{"net_probe": result},
		}
	}

	// 透传调用方 ctx（单测经此注入自定义 transport）；runNetProbe 内部自建带预算的子 ctx。
	result := runNetProbe(ctx, *req2)
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("net_probe %s %s: %s", result.Mode, result.Host, netProbeSummary(result)),
		Data:   map[string]any{"net_probe": result},
	}
}

// netProbeSummary 生成人类可读结果摘要（Output 字段）。
func netProbeSummary(r protocol.NetProbeResult) string {
	if r.ErrorKind != "" {
		return fmt.Sprintf("[%s] %s", r.ErrorKind, r.Error)
	}
	switch protocol.NetProbeMode(r.Mode) {
	case protocol.NetProbeModeDNS:
		return fmt.Sprintf("解析成功 %s → %s (%dms)", r.Host, strings.Join(r.ResolvedIPs, ","), r.DnsMs)
	case protocol.NetProbeModeTCP:
		return fmt.Sprintf("TCP 连接成功 %s (%dms)", r.Host, r.TcpMs)
	default:
		return fmt.Sprintf("HTTP 响应 %d (%dms)", r.HTTPStatus, r.TcpMs)
	}
}

// runNetProbe 执行分阶段探测。所有失败路径都回填已完成阶段字段并归类 ErrorKind。
// 超时预算：ValidateNetProbeRequest 已将 timeout_ms clamp 到 500..8000，DNS/TCP/HTTP
// 各阶段共享一个总预算 ctx（保证整体不超预算），各阶段另记毫秒耗时。
func runNetProbe(callerCtx context.Context, req protocol.NetProbeRequest) protocol.NetProbeResult {
	result := protocol.NetProbeResult{Host: req.Host, Mode: req.Mode}
	total := time.Duration(req.TimeoutMs) * time.Millisecond
	ctx, cancel := context.WithTimeout(callerCtx, total)
	defer cancel()

	// ---- 阶段 1：DNS ----
	// host 可能是 IP 字面量（ValidateNetProbeRequest 允许裸 IP 与剥括号 IPv6），
	// 此时跳过真实 LookupHost 直接回填，避免对 IP 做无谓 DNS。
	start := time.Now()
	if ip := net.ParseIP(req.Host); ip != nil {
		result.ResolvedIPs = []string{req.Host}
		result.DnsMs = msSince(start)
	} else {
		addrs, err := net.DefaultResolver.LookupHost(ctx, req.Host)
		result.DnsMs = msSince(start)
		if err != nil {
			result.ErrorKind = protocol.NetErrorKindDNS
			result.Error = fmt.Sprintf("DNS 解析失败: %v", err)
			if ctx.Err() == context.DeadlineExceeded || isTimeoutError(err) {
				result.ErrorKind = protocol.NetErrorKindTimeout
				result.Error = fmt.Sprintf("DNS 解析超时: %v", err)
			}
			return result
		}
		result.ResolvedIPs = addrs
	}
	if protocol.NetProbeMode(req.Mode) == protocol.NetProbeModeDNS {
		return result
	}

	// ---- 阶段 2：TCP 连接 ----
	// 用解析出的第一个 IP 拨号（避免二次 DNS 消耗预算）；JoinHostPort 对 IPv6 自动加括号。
	dialTarget := net.JoinHostPort(result.ResolvedIPs[0], strconv.Itoa(req.Port))
	start = time.Now()
	conn, err := dialContextRemaining(ctx, dialTarget)
	if err != nil {
		result.TcpMs = msSince(start)
		switch {
		case ctx.Err() == context.DeadlineExceeded || isTimeoutError(err):
			result.ErrorKind = protocol.NetErrorKindTimeout
			result.Error = fmt.Sprintf("TCP 连接超时: %v", err)
		case errors.Is(err, syscall.ECONNREFUSED):
			result.ErrorKind = protocol.NetErrorKindRefused
			result.Error = fmt.Sprintf("TCP 连接被拒: %v", err)
		default:
			result.ErrorKind = protocol.NetErrorKindOther
			result.Error = fmt.Sprintf("TCP 连接失败: %v", err)
		}
		return result
	}
	result.TcpMs = msSince(start)
	result.TCPConnected = true
	conn.Close()
	if protocol.NetProbeMode(req.Mode) == protocol.NetProbeModeTCP {
		return result
	}

	// ---- 阶段 3：HTTP(S) 请求 ----
	// 自定义 transport：默认 TLS 校验（不碰全局 http.DefaultTransport，httptest 单测
	// 自行注入信任 httptest 证书的 RoundTripper），重定向最多 3 次，读 body 限 4096 字节。
	scheme := "http"
	if protocol.NetProbeMode(req.Mode) == protocol.NetProbeModeHTTPS {
		scheme = "https"
	}
	client := &http.Client{
		Timeout: total - time.Duration(result.TcpMs)*time.Millisecond, // 共享剩余预算
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= netProbeHTTPRedirectLimit {
				return fmt.Errorf("重定向次数超过上限 %d", netProbeHTTPRedirectLimit)
			}
			return nil
		},
	}
	httpURL := fmt.Sprintf("%s://%s%s", scheme, net.JoinHostPort(req.Host, strconv.Itoa(req.Port)), req.Path)
	httpReq, err := http.NewRequest("GET", httpURL, nil)
	if err != nil {
		result.ErrorKind = protocol.NetErrorKindInvalid
		result.Error = fmt.Sprintf("构造 HTTP 请求失败: %v", err)
		return result
	}
	// 单测通过 context 注入自定义 transport（不改全局默认）。
	if rt := transportFromContext(ctx); rt != nil {
		client.Transport = rt
	}
	start = time.Now()
	resp, err := client.Do(httpReq)
	if err != nil {
		result.ErrorKind = classifyNetProbeHTTPErr(err)
		result.Error = fmt.Sprintf("%s 请求失败: %v", scheme, err)
		if protocol.NetProbeMode(req.Mode) == protocol.NetProbeModeHTTPS {
			// TLS 握手/证书校验失败归 tls，便于前端分段展示。
			if isTLSVerifyError(err) {
				result.ErrorKind = protocol.NetErrorKindTLS
				result.Error = fmt.Sprintf("TLS 证书校验失败: %v", err)
			}
		}
		return result
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	result.HTTPStatus = resp.StatusCode
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		cert := resp.TLS.PeerCertificates[0]
		result.TLSSubject = x509SubjectString(cert.Subject)
		exp := cert.NotAfter.Unix()
		result.TLSExpiryUnix = &exp
	}
	if resp.StatusCode >= 400 {
		result.ErrorKind = protocol.NetErrorKindHTTP
		result.Error = fmt.Sprintf("HTTP 响应状态码 %d 表示服务端错误（>=400）", resp.StatusCode)
	}
	return result
}

// dialContextRemaining 用剩余 ctx 预算拨号；显式 Timeout 兜底剩余预算。
func dialContextRemaining(ctx context.Context, addr string) (net.Conn, error) {
	remaining := time.Until(deadlineFrom(ctx))
	if remaining <= 0 {
		remaining = 500 * time.Millisecond
	}
	dialer := net.Dialer{Timeout: remaining}
	return dialer.DialContext(ctx, "tcp", addr)
}

func deadlineFrom(ctx context.Context) time.Time {
	if dl, ok := ctx.Deadline(); ok {
		return dl
	}
	return time.Now().Add(5 * time.Second)
}

func msSince(start time.Time) int64 { return time.Since(start).Milliseconds() }

// isTimeoutError 判定 net 层超时类错误（OpError.Timeout / os.ErrDeadlineExceeded）。
func isTimeoutError(err error) bool {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Timeout() {
		return true
	}
	return errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded)
}

// isTLSVerifyError 判定 x509/TLS 证书校验失败。
func isTLSVerifyError(err error) bool {
	var unknownAuth *x509.UnknownAuthorityError
	var constraint *x509.ConstraintViolationError
	var invalid *x509.CertificateInvalidError
	if errors.As(err, &unknownAuth) || errors.As(err, &constraint) || errors.As(err, &invalid) {
		return true
	}
	var hostMatch *x509.HostnameError
	if errors.As(err, &hostMatch) {
		return true
	}
	return strings.Contains(err.Error(), "x509:") || strings.Contains(err.Error(), "certificate")
}

// classifyNetProbeHTTPErr 归类 http.Client.Do 的失败：超时 → timeout；拒连 → refused；其余 other。
func classifyNetProbeHTTPErr(err error) protocol.NetErrorKind {
	if isTimeoutError(err) {
		return protocol.NetErrorKindTimeout
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return protocol.NetErrorKindRefused
	}
	return protocol.NetErrorKindOther
}

// x509SubjectString 拼接 CommonName+Organization（截断 <=120 字符）。
func x509SubjectString(s pkix.Name) string {
	parts := append([]string{}, s.CommonName)
	parts = append(parts, s.Organization...)
	out := strings.Join(parts, ", ")
	if out == "" && len(s.Names) > 0 {
		out = s.String()
	}
	if len(out) > 120 {
		out = out[:120]
	}
	return out
}

// transportFromContext 允许单测经 context 注入自定义 http.RoundTripper
// （生产路径恒为 nil，client 走默认 transport，TLS 默认校验）。
type netProbeTransportKey struct{}

func withNetProbeTransport(ctx context.Context, rt http.RoundTripper) context.Context {
	return context.WithValue(ctx, netProbeTransportKey{}, rt)
}

func transportFromContext(ctx context.Context) http.RoundTripper {
	if rt, ok := ctx.Value(netProbeTransportKey{}).(http.RoundTripper); ok {
		return rt
	}
	return nil
}
