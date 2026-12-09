package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// netProbeHandlerForTest 经 lookupCommand 调用注册的 net_probe handler（params 走
// "request" 嵌套约定，json.Marshal→Unmarshal 模拟 wire 路径）。
func netProbeHandlerForTest(t *testing.T, req protocol.NetProbeRequest) protocol.CommandResponse {
	t.Helper()
	h, ok := lookupCommand(protocol.ActionNetProbe)
	if !ok {
		t.Fatalf("action %q 未注册", protocol.ActionNetProbe)
	}
	return h(context.Background(), protocol.CommandRequest{
		Action: protocol.ActionNetProbe,
		Params: map[string]any{"request": req},
	}, &CommandContext{})
}

// httptestPortForTest 从 httptest URL 提取端口。
func httptestPortForTest(t *testing.T, rawURL string) int {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse %q: %v", rawURL, err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse port of %q: %v", rawURL, err)
	}
	return port
}

// netProbeResultForTest 从响应 Data 中取出 net_probe 结果。
func netProbeResultForTest(t *testing.T, resp protocol.CommandResponse) protocol.NetProbeResult {
	t.Helper()
	m, ok := resp.Data["net_probe"]
	if !ok {
		t.Fatalf("响应 Data 缺少 net_probe: %#v", resp.Data)
	}
	r, ok := m.(protocol.NetProbeResult)
	if !ok {
		t.Fatalf("net_probe 类型断言失败: %T", m)
	}
	return r
}

func TestNetProbeRegistration(t *testing.T) {
	if _, ok := lookupCommand(protocol.ActionNetProbe); !ok {
		t.Fatal("net_probe handler 未注册")
	}
	if d := commandTimeoutFor(protocol.ActionNetProbe); d != 15*time.Second {
		t.Fatalf("net_probe 超时期望 15s，实际 %v", d)
	}
}

func TestNetProbeInvalidParams(t *testing.T) {
	cases := []struct {
		name string
		req  protocol.NetProbeRequest
	}{
		{"非法 mode", protocol.NetProbeRequest{Host: "example.com", Mode: "ping"}},
		{"空 host", protocol.NetProbeRequest{Host: "", Mode: string(protocol.NetProbeModeDNS)}},
		{"危险字符 host", protocol.NetProbeRequest{Host: "example.com;rm -rf", Mode: string(protocol.NetProbeModeDNS)}},
		{"CRLF 注入", protocol.NetProbeRequest{Host: "example.com\r\nX: 1", Mode: string(protocol.NetProbeModeDNS)}},
		{"tcp 缺端口", protocol.NetProbeRequest{Host: "example.com", Mode: string(protocol.NetProbeModeTCP)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := netProbeHandlerForTest(t, tc.req)
			if resp.OK {
				t.Fatalf("期望 OK:false，实际 true（%#v）", resp)
			}
			if resp.Error == "" {
				t.Fatal("期望非空 Error 文案")
			}
			r := netProbeResultForTest(t, resp)
			if r.ErrorKind != protocol.NetErrorKindInvalid {
				t.Fatalf("期望 ErrorKind=invalid，实际 %q", r.ErrorKind)
			}
			// 原始请求 host/mode 回填。
			if r.Host != tc.req.Host || r.Mode != tc.req.Mode {
				t.Fatalf("期望回填原始 host/mode，得到 %q/%q", r.Host, r.Mode)
			}
		})
	}
}

func TestNetProbeDNSIPLiteral(t *testing.T) {
	// IP 字面量走跳过 LookupHost 路径。
	resp := netProbeHandlerForTest(t, protocol.NetProbeRequest{Host: "127.0.0.1", Mode: string(protocol.NetProbeModeDNS), TimeoutMs: 1000})
	if !resp.OK {
		t.Fatalf("期望 OK:true: %s", resp.Error)
	}
	r := netProbeResultForTest(t, resp)
	if r.ErrorKind != "" {
		t.Fatalf("期望无错误，得到 [%s] %s", r.ErrorKind, r.Error)
	}
	if len(r.ResolvedIPs) != 1 || r.ResolvedIPs[0] != "127.0.0.1" {
		t.Fatalf("resolved_ips 期望 [127.0.0.1]，得到 %v", r.ResolvedIPs)
	}
}

func TestNetProbeDNSFailure(t *testing.T) {
	resp := netProbeHandlerForTest(t, protocol.NetProbeRequest{Host: "definitely-not-exist-no-such-domain.invalid", Mode: string(protocol.NetProbeModeDNS), TimeoutMs: 1000})
	// 沙箱环境 DNS 行为不定（NXDOMAIN 应 OK:true + dns 分类；解析失败若发生在
	// 规整化之外的运行期错误同样归 dns/timeout）。断言两态其一：
	//   1) OK:true 且 ErrorKind ∈ {dns, timeout}；
	//   2) OK:false（仅当 handler 前置校验拒绝——本例 host 合法，不应发生）。
	r := netProbeResultForTest(t, resp)
	if !resp.OK {
		t.Fatalf("解析失败也应 OK:true（分段回填语义），实际 %s", resp.Error)
	}
	if r.ErrorKind != protocol.NetErrorKindDNS && r.ErrorKind != protocol.NetErrorKindTimeout {
		t.Fatalf("期望 ErrorKind=dns/timeout，得到 %q (%s)", r.ErrorKind, r.Error)
	}
	if r.DnsMs < 0 {
		t.Fatalf("dns_ms 应为非负，得到 %d", r.DnsMs)
	}
}

func TestNetProbeTCPConnectOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer srv.Close()
	port := httptestPortForTest(t, srv.URL)

	resp := netProbeHandlerForTest(t, protocol.NetProbeRequest{Host: "127.0.0.1", Port: port, Mode: string(protocol.NetProbeModeTCP), TimeoutMs: 2000})
	if !resp.OK {
		t.Fatalf("期望 OK:true: %s", resp.Error)
	}
	r := netProbeResultForTest(t, resp)
	if r.ErrorKind != "" || !r.TCPConnected || r.TcpMs < 0 {
		t.Fatalf("期望 tcp 连接成功: %+v", r)
	}
}

func TestNetProbeTCPRefused(t *testing.T) {
	// 监听后立即关闭 → 连接被拒。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	resp := netProbeHandlerForTest(t, protocol.NetProbeRequest{Host: "127.0.0.1", Port: port, Mode: string(protocol.NetProbeModeTCP), TimeoutMs: 1000})
	if !resp.OK {
		t.Fatal("连接被拒也应 OK:true")
	}
	r := netProbeResultForTest(t, resp)
	if r.ErrorKind != protocol.NetErrorKindRefused {
		t.Fatalf("期望 ErrorKind=refused，得到 %q (%s)", r.ErrorKind, r.Error)
	}
	if r.TCPConnected {
		t.Fatal("tcp_connected 应为 false")
	}
}

func TestNetProbeTimeoutDeterministic(t *testing.T) {
	var (
		mu       sync.Mutex
		hijacked []net.Conn
		srv      *httptest.Server
	)
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range hijacked {
			_ = c.Close()
		}
		if srv != nil {
			srv.Close()
		}
	}()
	// Hijack + 永不响应的 handler 保证确定性超时且服务器可立即关闭（绝不依赖外网）：
	// 请求挂起直到客户端超时离开，hijack 掉的连接由测试侧统一 Close。
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			mu.Lock()
			hijacked = append(hijacked, conn)
			mu.Unlock()
		}
		// 不写任何响应字节，客户端等到整体预算耗尽。
	}))
	port := httptestPortForTest(t, srv.URL)

	resp := netProbeHandlerForTest(t, protocol.NetProbeRequest{Host: "127.0.0.1", Port: port, Mode: string(protocol.NetProbeModeHTTP), TimeoutMs: 500})
	if !resp.OK {
		t.Fatal("超时也应 OK:true")
	}
	r := netProbeResultForTest(t, resp)
	if r.ErrorKind != protocol.NetErrorKindTimeout {
		t.Fatalf("期望 ErrorKind=timeout，得到 %q (%s)", r.ErrorKind, r.Error)
	}
	if !r.TCPConnected {
		t.Fatal("TCP 阶段应已成功（分段回填）")
	}
}

func TestNetProbeHTTPOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "hello")
	}))
	defer srv.Close()
	port := httptestPortForTest(t, srv.URL)

	resp := netProbeHandlerForTest(t, protocol.NetProbeRequest{Host: "127.0.0.1", Port: port, Mode: string(protocol.NetProbeModeHTTP), TimeoutMs: 2000})
	r := netProbeResultForTest(t, resp)
	if r.ErrorKind != "" || r.HTTPStatus != 200 || !r.TCPConnected {
		t.Fatalf("期望 http 200 无错误: %+v", r)
	}
}

func TestNetProbeHTTP404(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	port := httptestPortForTest(t, srv.URL)

	resp := netProbeHandlerForTest(t, protocol.NetProbeRequest{Host: "127.0.0.1", Port: port, Mode: string(protocol.NetProbeModeHTTP), TimeoutMs: 2000})
	if !resp.OK {
		t.Fatal("HTTP 4xx 也应 OK:true（分段回填语义）")
	}
	r := netProbeResultForTest(t, resp)
	if r.ErrorKind != protocol.NetErrorKindHTTP || r.HTTPStatus != 404 {
		t.Fatalf("期望 ErrorKind=http + status 404: %+v", r)
	}
}

func TestNetProbeHTTPSTSelfSignedTLSFailure(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "secure")
	}))
	defer srv.Close()
	port := httptestPortForTest(t, srv.URL)

	// 默认 transport 不信任自签证书 → ErrorKind=tls。
	resp := netProbeHandlerForTest(t, protocol.NetProbeRequest{Host: "127.0.0.1", Port: port, Mode: string(protocol.NetProbeModeHTTPS), TimeoutMs: 2000})
	r := netProbeResultForTest(t, resp)
	if r.ErrorKind != protocol.NetErrorKindTLS {
		t.Fatalf("期望 ErrorKind=tls，得到 %q (%s)", r.ErrorKind, r.Error)
	}
	if !r.TCPConnected {
		t.Fatal("TCP 阶段应已成功")
	}
}

func TestNetProbeHTTPSTTrustedCertificateSuccess(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "secure")
	}))
	defer srv.Close()
	port := httptestPortForTest(t, srv.URL)

	// 注入信任 httptest 证书的 transport（经 context，不改全局默认）。
	h, ok := lookupCommand(protocol.ActionNetProbe)
	if !ok {
		t.Fatal("net_probe handler 未注册")
	}
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	rt := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}

	b, err := json.Marshal(protocol.NetProbeRequest{Host: "127.0.0.1", Port: port, Mode: string(protocol.NetProbeModeHTTPS), TimeoutMs: 2000})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded protocol.NetProbeRequest
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	resp := h(withNetProbeTransport(context.Background(), rt), protocol.CommandRequest{
		Action: protocol.ActionNetProbe,
		Params: map[string]any{"request": decoded},
	}, &CommandContext{})
	r := netProbeResultForTest(t, resp)
	if r.ErrorKind != "" {
		t.Fatalf("期望成功回填 TLS 信息，得到 [%s] %s", r.ErrorKind, r.Error)
	}
	if r.HTTPStatus != 200 || r.TLSSubject == "" || r.TLSExpiryUnix == nil {
		t.Fatalf("期望 http 200 + TLSSubject/TLSExpiryUnix 回填: %+v", r)
	}
	if len(r.TLSSubject) > 120 {
		t.Fatalf("TLSSubject 应 <=120 字符，得到 %d", len(r.TLSSubject))
	}
}
