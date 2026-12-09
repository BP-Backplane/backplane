package protocol

// 网络诊断（Net Probe）控制通道契约与请求规整化。
//
// 安全模型：Agent 运行在客户节点主机内（root 权限），本能力供运维人员诊断节点到
// DB/API/DNS 的连通性，天然可以触达内网地址——本包不做 SSRF 沙箱式限制。
// ValidateNetProbeRequest 只承担两件事：
//  1. 防参数注入：host/path 拒绝 shell 元字符、CR/LF、空白等危险输入；
//  2. 收敛参数：端口/超时/方法越界时 clamp 或补默认值，避免 Agent 侧收到病态参数。
//
// 响应体积限制由 Agent 执行侧负责（截断 rules_text/state_text 等长文本）。

import (
	"fmt"
	"net"
	"strings"
)

// 网络诊断 action 名称（控制通道）。
const (
	// ActionNetProbe 请求一次 DNS/TCP/HTTP(S) 连通性探测。
	ActionNetProbe = "net_probe"
	// ActionNetFirewallStatus 请求采集本机防火墙引擎状态与监听端口（只读，不记审计）。
	ActionNetFirewallStatus = "net_firewall_status"
)

// NetProbeMode 探测模式：dns 仅解析；tcp 解析+连接；http/https 再叠加一次 HTTP 请求。
// 字符串字面量即合法值；结构体字段保持 string 以兼容既有 wire 习惯（契约冻结）。
type NetProbeMode string

const (
	NetProbeModeDNS   NetProbeMode = "dns"
	NetProbeModeTCP   NetProbeMode = "tcp"
	NetProbeModeHTTP  NetProbeMode = "http"
	NetProbeModeHTTPS NetProbeMode = "https"
)

// NetErrorKind 探测失败的分类，供前端图标与错误文案收敛。
type NetErrorKind string

const (
	NetErrorKindDNS     NetErrorKind = "dns"     // 域名解析失败
	NetErrorKindTimeout NetErrorKind = "timeout" // 连接/请求超时
	NetErrorKindRefused NetErrorKind = "refused" // TCP 连接被拒
	NetErrorKindTLS     NetErrorKind = "tls"     // 证书校验失败/取证书失败
	NetErrorKindHTTP    NetErrorKind = "http"    // 非 2xx/3xx 响应或响应读取失败
	NetErrorKindInvalid NetErrorKind = "invalid" // 请求参数非法（规整化阶段拒绝）
	NetErrorKindOther   NetErrorKind = "other"   // 其他未分类错误
)

// NetProbeRequest 一次网络探测请求（Master 下发 → Agent 执行）。
type NetProbeRequest struct {
	Host      string `json:"host"`
	Port      int    `json:"port,omitempty"`
	Mode      string `json:"mode"`
	TimeoutMs int    `json:"timeout_ms,omitempty"`
	Path      string `json:"path,omitempty"`
	Method    string `json:"method,omitempty"`
}

// NetProbeResult 一次网络探测的结构化结果：失败时 Error 携带文案、ErrorKind 分类，
// 已完成的阶段（DNS/TCP/TLS）字段照常回填，便于分段定位。
type NetProbeResult struct {
	Host          string       `json:"host"`
	Mode          string       `json:"mode"`
	ResolvedIPs   []string     `json:"resolved_ips,omitempty"`
	DnsMs         int64        `json:"dns_ms,omitempty"`
	TCPConnected  bool         `json:"tcp_connected,omitempty"`
	TcpMs         int64        `json:"tcp_ms,omitempty"`
	HTTPStatus    int          `json:"http_status,omitempty"`
	TLSExpiryUnix *int64       `json:"tls_expiry_unix,omitempty"`
	TLSSubject    string       `json:"tls_subject,omitempty"`
	Error         string       `json:"error,omitempty"`
	ErrorKind     NetErrorKind `json:"error_kind,omitempty"`
}

// FirewallEngine 单个防火墙引擎（ufw/firewalld/iptables 等）的采集结果。
// Enabled 为指针：引擎不可用或未安装时无法判断启用状态，必须与「已禁用」区分。
type FirewallEngine struct {
	Name      string `json:"name"`
	Available bool   `json:"available"`
	Enabled   *bool  `json:"enabled,omitempty"`
	StateText string `json:"state_text,omitempty"`
	RulesText string `json:"rules_text,omitempty"`
	Note      string `json:"note,omitempty"`
}

// NetFirewallStatus 防火墙与监听端口采集快照（net_firewall_status 响应体）。
// 该 action 只读：Master 侧不记审计日志。
type NetFirewallStatus struct {
	OS              string           `json:"os"`
	Engines         []FirewallEngine `json:"engines"`
	ListenPorts     []PortBinding    `json:"listen_ports"`
	DefaultRoute    string           `json:"default_route,omitempty"`
	CollectedAtUnix int64            `json:"collected_at_unix"`
}

// 规整化常量：host 长度上限取 RFC 1035 域名最大长度；超时默认/clamp 边界。
const (
	netProbeHostMaxLen     = 253
	netProbeTimeoutDefault = 3000
	netProbeTimeoutMin     = 500
	netProbeTimeoutMax     = 8000
)

// netProbeDangerChars host 域名校验（netProbeCheckDangerous）与 path 校验共用的
// 危险字符全集（shell 注入与 CRLF 注入面）：; | & $ ` ' " / \ < > ( ) { } [ ] * ? ! ~ # % 及 CR LF TAB。
// 注意实际拒绝范围因校验路径而异：host 域名分支命中全集；path（netProbeValidatePath）
// 只单独拒绝 ` $ ; | & 与反斜杠（见其注释），全集中的其余字符（如 / ? # 空格）在 path 中另有裁决。
const netProbeDangerChars = ";|&$`'\"/\\<>(){}[]*?!~#%\r\n\t"

// ValidateNetProbeRequest 校验并规整化探测请求，返回规整化后的新副本（绝不原地修改入参）。
// 裁决细则：
//   - mode 必须为 dns/tcp/http/https 之一，否则拒绝（错误语义对应 NetErrorKind=invalid）；
//   - dns 模式允许 port==0（无需连接）；tcp 模式 port 必填 1..65535；
//   - http/https 模式 port==0 时按 scheme 补默认 80/443，显式传值必须 1..65535；
//   - host 为 RFC 1123 域名字符集或 IP；IPv6 允许 "[2001:db8::1]" 形式（剥括号后 ParseIP）；
//     拒绝空白、CR/LF 与 netProbeDangerChars 全集危险字符，长度上限 253；
//   - path 仅 http/https 有意义：默认 "/"，必须 "/" 开头；危险字符拒绝集比 host 窄
//     （仅 ` $ ; | & 加反斜杠与 ".." 穿越段，详见 netProbeValidatePath），因此 /
//     可作路径分隔、? 与 # 等 host 侧拒绝的查询片段字符在 path 中实际允许；
//   - timeout_ms：0 视为缺省 3000，越界 clamp 到 500..8000 —— 收敛而非报错，
//     病态超时只是体验问题而非注入风险，不值得让调用方处理失败分支；
//   - method：仅允许 GET（大小写不敏感，空视为 GET）；其余一律收敛为 GET ——
//     本探测语义是连通性检查，写方法有副作用风险，收敛比报错更符合诊断用途。
func ValidateNetProbeRequest(req NetProbeRequest) (*NetProbeRequest, error) {
	out := req // 值拷贝，切片/指针字段本结构体没有，拷贝即深副本

	switch NetProbeMode(out.Mode) {
	case NetProbeModeDNS, NetProbeModeTCP, NetProbeModeHTTP, NetProbeModeHTTPS:
	default:
		return nil, fmt.Errorf("非法的探测模式 %q（合法值: dns/tcp/http/https）", req.Mode)
	}

	if err := netProbeValidateHost(&out); err != nil {
		return nil, err
	}

	// 端口规则：按模式分别裁决。
	switch NetProbeMode(out.Mode) {
	case NetProbeModeDNS:
		// dns 模式允许 port==0；显式传了端口也不影响解析语义，不报错。
		if out.Port != 0 && (out.Port < 1 || out.Port > 65535) {
			return nil, fmt.Errorf("非法的端口 %d（合法范围 1..65535）", req.Port)
		}
	case NetProbeModeTCP:
		if out.Port < 1 || out.Port > 65535 {
			return nil, fmt.Errorf("tcp 模式必须显式指定端口（合法范围 1..65535，收到 %d）", req.Port)
		}
	default: // http / https
		switch {
		case out.Port == 0:
			if out.Mode == "https" {
				out.Port = 443
			} else {
				out.Port = 80
			}
		case out.Port < 1 || out.Port > 65535:
			return nil, fmt.Errorf("非法的端口 %d（合法范围 1..65535）", req.Port)
		}
		if err := netProbeValidatePath(&out); err != nil {
			return nil, err
		}
	}

	// 超时：0 → 默认 3000；越界收敛到 500..8000（注释见函数头）。
	if out.TimeoutMs == 0 {
		out.TimeoutMs = netProbeTimeoutDefault
	}
	if out.TimeoutMs < netProbeTimeoutMin {
		out.TimeoutMs = netProbeTimeoutMin
	} else if out.TimeoutMs > netProbeTimeoutMax {
		out.TimeoutMs = netProbeTimeoutMax
	}

	// 方法：仅 GET（大小写不敏感）；空视为 GET；其余收敛为 GET（注释见函数头）。
	out.Method = "GET"

	return &out, nil
}

// netProbeValidateHost 就地校验并规整化 out.Host：剥 IPv6 括号、危险字符/空白/CRLF 拒绝、长度上限。
func netProbeValidateHost(out *NetProbeRequest) error {
	h := out.Host
	if h == "" {
		return fmt.Errorf("探测目标 host 不能为空")
	}
	// IPv6 字面量允许 "[2001:db8::1]" 形式：剥括号后按 IP 校验。
	// 注意剥括号前仍需检查危险字符（括号本身合法，方括号只允许成对出现一次）。
	if len(h) > 0 && h[0] == '[' {
		if !strings.HasSuffix(h, "]") || strings.Contains(strings.Trim(h, "[]"), "[") || strings.Contains(strings.Trim(h, "[]"), "]") {
			return fmt.Errorf("非法的 host %q：IPv6 字面量必须为 [地址] 形式", out.Host)
		}
		inner := strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
		if net.ParseIP(inner) == nil {
			return fmt.Errorf("非法的 host %q：括号内不是合法 IPv6 地址", out.Host)
		}
		out.Host = inner // 规整化：内部保存剥括号后的 IP
		return nil
	}
	if net.ParseIP(h) != nil {
		return nil // 裸 IPv4/IPv6 直接放行
	}
	if len(h) > netProbeHostMaxLen {
		return fmt.Errorf("host 长度 %d 超过上限 %d", len(h), netProbeHostMaxLen)
	}
	if err := netProbeCheckDangerous(h); err != nil {
		return err
	}
	if !netProbeIsRFC1123Domain(h) {
		return fmt.Errorf("非法的 host %q：必须是合法域名或 IP 地址", out.Host)
	}
	out.Host = strings.ToLower(h) // 规整化：域名统一小写
	return nil
}

// netProbeIsRFC1123Domain 校验 RFC 1123 域名字符集：标签仅 [a-zA-Z0-9-]、
// 不以 - 开头/结尾、标签长度 1..63、总长度 ≤253、至少一个点且 TLD 为字母数字。
func netProbeIsRFC1123Domain(h string) bool {
	if h == "" || len(h) > netProbeHostMaxLen {
		return false
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 { // 单标签（localhost 除外，由 ParseIP 分支外单独允许与否的裁决：不允许）
		return false
	}
	for _, lb := range labels {
		if len(lb) == 0 || len(lb) > 63 {
			return false
		}
		if lb[0] == '-' || lb[len(lb)-1] == '-' {
			return false
		}
		for i := 0; i < len(lb); i++ {
			c := lb[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	// TLD 必须含字母（排除纯数字 TLD）。
	tld := labels[len(labels)-1]
	hasLetter := false
	for i := 0; i < len(tld); i++ {
		c := tld[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			hasLetter = true
			break
		}
	}
	return hasLetter
}

// netProbeCheckDangerous 逐 rune 拒绝空白与控制字符（c <= 0x20 或 0x7f，含空格/CR/LF/TAB）
// 及 netProbeDangerChars 全集中的任一字符。实际仅被 host 域名分支调用（IPv6
// 括号形式与裸 IP 在 netProbeValidateHost 内提前返回，不过本检查）；
// path 不走本函数（netProbeValidatePath 有独立的更窄拒绝集）。
func netProbeCheckDangerous(s string) error {
	for _, c := range s {
		if c <= 0x20 || c == 0x7f { // 空白与控制字符（含空格/CR/LF/TAB）
			return fmt.Errorf("host/path 含非法空白或控制字符: %q", s)
		}
		if strings.ContainsRune(netProbeDangerChars, c) {
			return fmt.Errorf("host/path 含危险字符 %q: %q", string(c), s)
		}
	}
	return nil
}

// netProbeValidatePath 就地校验并规整化 out.Path：默认 "/"、必须 "/" 开头。
// 拒绝集与 host 不同（host 走 netProbeCheckDangerous 的 netProbeDangerChars 全集）：
//   - "" → 规整为 "/"；"/" 本身直接放行；
//   - 其余部分逐 rune 拒绝：空白与控制字符（c <= 0x20 或 0x7f）、反引号与反斜杠（
//     反斜杠单独前置检查）、shell 元字符 ` $ ; | &；
//   - 按 "/" 切段后拒绝 ".." 目录穿越段；
//   - 因此全集中的 / ? # 空格 * ( ) 等字符在 path 中实际允许（?/# 片段、
//     多级目录斜杠是合法的 URL 路径字符）——与 host 侧拒绝全集存在有意差异，
func netProbeValidatePath(out *NetProbeRequest) error {
	if out.Path == "" {
		out.Path = "/"
		return nil
	}
	if out.Path[0] != '/' {
		return fmt.Errorf("path 必须以 '/' 开头: %q", out.Path)
	}
	if out.Path == "/" {
		return nil
	}
	// 其余部分：拒绝空白/控制字符与反斜杠，拒绝 ".." 目录穿越段。
	rest := out.Path[1:]
	if strings.Contains(rest, "\\") {
		return fmt.Errorf("path 含反斜杠: %q", out.Path)
	}
	for _, c := range rest {
		if c <= 0x20 || c == 0x7f {
			return fmt.Errorf("path 含非法空白或控制字符: %q", out.Path)
		}
		if c == '`' || c == '$' || c == ';' || c == '|' || c == '&' {
			return fmt.Errorf("path 含危险字符: %q", out.Path)
		}
	}
	for _, seg := range strings.Split(rest, "/") {
		if seg == ".." {
			return fmt.Errorf("path 含非法目录穿越段 '..': %q", out.Path)
		}
	}
	return nil
}
