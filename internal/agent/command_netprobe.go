package agent

// Master command handler for net_probe: staged DNS/TCP/HTTP(S) connectivity
// probing from the agent node. Pure Go — zero exec, zero shell. Registered via
// init() so shared files (command.go / commands.go) never need modification.

import (
	"context"
	"crypto/tls"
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
	"unicode/utf8"

	"github.com/BP-Backplane/backplane/pkg/protocol"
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
	// 剩余预算：仅在 >0 时设置 client.Timeout（0/负值会让 Timeout 失效），
	// 兜底超时统一由带 deadline 的 ctx 承载（NewRequestWithContext 绑定）。
	remaining := time.Until(deadlineFrom(ctx))
	client := &http.Client{
		Timeout: remaining,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= netProbeHTTPRedirectLimit {
				return fmt.Errorf("重定向次数超过上限 %d", netProbeHTTPRedirectLimit)
			}
			return nil
		},
	}
	httpURL := fmt.Sprintf("%s://%s%s", scheme, net.JoinHostPort(req.Host, strconv.Itoa(req.Port)), req.Path)
	// NewRequestWithContext 绑定带 deadline 的 ctx：即使 client.Timeout 未设/失效，
	// 总预算耗尽也会经 ctx 取消，错误归类为 timeout 而非 other。
	httpReq, err := http.NewRequestWithContext(ctx, "GET", httpURL, nil)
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
		// 超时判定以 ctx 截止为权威：预算耗尽（无论表现为 DeadlineExceeded 还是
		// 包装后的 "context deadline exceeded"）一律归 timeout。
		result.ErrorKind = classifyNetProbeHTTPErr(err, ctx)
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

// isTLSVerifyError 判定 x509/TLS 证书校验失败：仅做类型断言，不做子串兜底。
// http.Client 会将 x509 错误经 url.Error 包装，errors.As 可穿透。
func isTLSVerifyError(err error) bool {
	var (
		unknownAuth *x509.UnknownAuthorityError
		constraint  *x509.ConstraintViolationError
		invalid     *x509.CertificateInvalidError
		hostMatch   *x509.HostnameError
	)
	if errors.As(err, &unknownAuth) || errors.As(err, &constraint) || errors.As(err, &invalid) || errors.As(err, &hostMatch) {
		return true
	}
	// tls.CertificateVerificationError 的 Error/Unwrap 定义在指针接收者上，
	// errors.As 目标必须是 *tls.CertificateVerificationError。
	var verifyErr *tls.CertificateVerificationError
	return errors.As(err, &verifyErr)
}

// classifyNetProbeHTTPErr 归类 http.Client.Do 的失败：预算耗尽/超时 → timeout；
// 拒连 → refused；其余 other。ctxDeadline 参数为发起请求的带预算 ctx，
// 其已过期即视为预算耗尽（不依赖错误文本子串）。
func classifyNetProbeHTTPErr(err error, ctxDeadline context.Context) protocol.NetErrorKind {
	if ctxDeadline != nil && ctxDeadline.Err() == context.DeadlineExceeded {
		return protocol.NetErrorKindTimeout
	}
	if errors.Is(err, context.DeadlineExceeded) || isTimeoutError(err) {
		return protocol.NetErrorKindTimeout
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return protocol.NetErrorKindRefused
	}
	return protocol.NetErrorKindOther
}

// x509SubjectString 拼接 CommonName+Organization（rune 安全截断 <=120 字符）。
func x509SubjectString(s pkix.Name) string {
	out := x509SubjectText(s.CommonName, s.Organization, s.String, len(s.Names) > 0)
	return out
}

// x509SubjectText 纯函数化的 subject 拼接：cn + orgs 逗号连接；均为空时回退
// 到 raw 文本（仅当 hasNames）；最后按 rune 截断到 120。
func x509SubjectText(cn string, orgs []string, rawFallback func() string, hasNames bool) string {
	parts := []string{}
	if cn != "" {
		parts = append(parts, cn)
	}
	parts = append(parts, orgs...)
	out := strings.Join(parts, ", ")
	if out == "" && hasNames && rawFallback != nil {
		out = rawFallback()
	}
	if utf8.RuneCountInString(out) > 120 {
		out = string([]rune(out)[:120])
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
