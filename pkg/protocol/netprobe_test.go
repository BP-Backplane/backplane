package protocol

// ValidateNetProbeRequest 规整化测试：表驱动覆盖四种 mode 的端口规则、host 危险字符
// 注入、IPv6 剥括号、path 校验、timeout clamp、method 收敛、入参不可变性与非法 mode。

import (
	"strings"
	"testing"
)

// ---------- 1. 端口规则（含默认补齐） ----------

func TestNetProbePortRules(t *testing.T) {
	tests := []struct {
		name     string
		req      NetProbeRequest
		wantErr  bool
		wantPort int // wantErr==false 时校验的规整化端口（0 表示不校验）
	}{
		// dns 模式：允许 port==0，也允许显式端口。
		{name: "dns 允许零端口", req: NetProbeRequest{Host: "example.com", Mode: "dns"}, wantPort: 0},
		{name: "dns 允许显式端口", req: NetProbeRequest{Host: "example.com", Port: 53, Mode: "dns"}, wantPort: 53},
		{name: "dns 拒绝越界端口", req: NetProbeRequest{Host: "example.com", Port: 70000, Mode: "dns"}, wantErr: true},

		// tcp 模式：port 必填 1..65535。
		{name: "tcp 合法端口", req: NetProbeRequest{Host: "db.internal", Port: 3306, Mode: "tcp"}, wantPort: 3306},
		{name: "tcp 缺省端口拒绝", req: NetProbeRequest{Host: "db.internal", Mode: "tcp"}, wantErr: true},
		{name: "tcp 零端口拒绝", req: NetProbeRequest{Host: "db.internal", Port: 0, Mode: "tcp"}, wantErr: true},
		{name: "tcp 负端口拒绝", req: NetProbeRequest{Host: "db.internal", Port: -1, Mode: "tcp"}, wantErr: true},

		// http/https：port==0 补默认 80/443；显式值须 1..65535。
		{name: "http 补默认 80", req: NetProbeRequest{Host: "api.example.com", Mode: "http"}, wantPort: 80},
		{name: "https 补默认 443", req: NetProbeRequest{Host: "api.example.com", Mode: "https"}, wantPort: 443},
		{name: "http 显式端口保留", req: NetProbeRequest{Host: "api.example.com", Port: 8080, Mode: "http"}, wantPort: 8080},
		{name: "https 显式端口保留", req: NetProbeRequest{Host: "api.example.com", Port: 8443, Mode: "https"}, wantPort: 8443},
		{name: "https 越界端口拒绝", req: NetProbeRequest{Host: "api.example.com", Port: 99999, Mode: "https"}, wantErr: true},

		// 非法 mode 拒绝。
		{name: "非法 mode", req: NetProbeRequest{Host: "example.com", Mode: "ping"}, wantErr: true},
		{name: "空 mode", req: NetProbeRequest{Host: "example.com"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValidateNetProbeRequest(tt.req)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("期望报错但成功: %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("意外报错: %v", err)
			}
			if tt.wantPort != 0 && got.Port != tt.wantPort {
				t.Fatalf("规整化端口 = %d, 期望 %d", got.Port, tt.wantPort)
			}
			// 非法 mode 的报错语义应为中文描述（NetErrorKind=invalid 语义）。
			if tt.req.Mode == "ping" && !strings.Contains(err.Error(), "非法") {
				t.Fatalf("报错文案不符合中文风格: %v", err)
			}
		})
	}
}

// ---------- 2. host 危险字符与注入用例 ----------

func TestNetProbeHostInjection(t *testing.T) {
	bad := []string{
		"; rm -rf /",             // 分号命令拼接
		";id",                    // 分号注入
		"$(id)",                  // 命令替换
		"`id`",                   // 反引号命令替换
		"example.com\r\nX: 1",    // CRLF 注入
		"example.com\nX: 1",      // LF 注入
		"exa mple.com",           // 空格
		"a|b",                    // 管道
		"a&b",                    // 后台执行
		"a'b",                    // 单引号
		"a\"b",                   // 双引号
		"a/b",                    // 路径分隔（域名字符集外）
		"a\\b",                   // 反斜杠
		"host;cat /etc/passwd",   // 组合注入
		"",                       // 空 host
		"   ",                    // 纯空白
		strings.Repeat("a", 254), // 超长域名（>253）
		"-bad.example.com",       // 标签以 - 开头
		"bad-.example.com",       // 标签以 - 结尾
		".example.com",           // 空首标签
		"example",                // 无 TLD（单标签）
	}
	for _, h := range bad {
		t.Run("拒绝 "+strings.ReplaceAll(h, "\n", "\\n"), func(t *testing.T) {
			if _, err := ValidateNetProbeRequest(NetProbeRequest{Host: h, Mode: "dns"}); err == nil {
				t.Fatalf("host %q 应被拒绝", h)
			}
		})
	}

	// 合法 host：域名、IPv4、大写域名规整化为小写。
	good := []struct{ in, want string }{
		{"example.com", "example.com"},
		{"DB.Example.COM", "db.example.com"},
		{"a-b.c-d.example.co.uk", "a-b.c-d.example.co.uk"},
		{"10.0.0.1", "10.0.0.1"},
		{"2001:db8::1", "2001:db8::1"},
	}
	for _, tt := range good {
		t.Run("接受 "+tt.in, func(t *testing.T) {
			got, err := ValidateNetProbeRequest(NetProbeRequest{Host: tt.in, Mode: "dns"})
			if err != nil {
				t.Fatalf("host %q 应被接受: %v", tt.in, err)
			}
			if got.Host != tt.want {
				t.Fatalf("规整化 host = %q, 期望 %q", got.Host, tt.want)
			}
		})
	}
}

// ---------- 3. IPv6 剥括号 ----------

func TestNetProbeIPv6Brackets(t *testing.T) {
	// 合法：[2001:db8::1] → 剥括号后保存。
	got, err := ValidateNetProbeRequest(NetProbeRequest{Host: "[2001:db8::1]", Mode: "dns"})
	if err != nil {
		t.Fatalf("带括号 IPv6 应被接受: %v", err)
	}
	if got.Host != "2001:db8::1" {
		t.Fatalf("规整化 host = %q, 期望剥括号", got.Host)
	}

	bad := []string{
		"[2001:db8::1",     // 未闭合
		"2001:db8::1]",     // 多余右括号（裸形式）
		"[not-an-ip]",      // 括号内非 IP
		"[2001:db8::1];id", // 括号后拼分号（剥括号前危险字符检查）
	}
	for _, h := range bad {
		t.Run("拒绝 "+h, func(t *testing.T) {
			if _, err := ValidateNetProbeRequest(NetProbeRequest{Host: h, Mode: "dns"}); err == nil {
				t.Fatalf("host %q 应被拒绝", h)
			}
		})
	}
}

// ---------- 4. path 校验 ----------

func TestNetProbePathRules(t *testing.T) {
	// 默认补齐 "/"。
	got, err := ValidateNetProbeRequest(NetProbeRequest{Host: "api.example.com", Mode: "https"})
	if err != nil || got.Path != "/" {
		t.Fatalf("path 缺省应补 '/'，得到 %q err=%v", got.Path, err)
	}

	bad := []struct{ name, path string }{
		{"无前导斜杠", "health"},
		{"含空格", "/health check"},
		{"含 CRLF", "/health\r\nX: 1"},
		{"含反引号", "/`id`"},
		{"含分号", "/a;b"},
		{"含反斜杠", "/a\\b"},
		{"目录穿越", "/../../etc/passwd"},
	}
	for _, tt := range bad {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ValidateNetProbeRequest(NetProbeRequest{Host: "api.example.com", Mode: "http", Path: tt.path}); err == nil {
				t.Fatalf("path %q 应被拒绝", tt.path)
			}
		})
	}

	good := []string{"/", "/health", "/api/v1/health-check", "/a/b/c"}
	for _, p := range good {
		t.Run("接受 "+p, func(t *testing.T) {
			if _, err := ValidateNetProbeRequest(NetProbeRequest{Host: "api.example.com", Mode: "http", Path: p}); err != nil {
				t.Fatalf("path %q 应被接受: %v", p, err)
			}
		})
	}
}

// ---------- 5. timeout clamp 与 method 收敛 ----------

func TestNetProbeTimeoutAndMethod(t *testing.T) {
	tests := []struct {
		name string
		in   int
		want int
	}{
		{name: "0 视为缺省 3000", in: 0, want: 3000},
		{name: "小于下限收敛到 500", in: 1, want: 500},
		{name: "负值收敛到 500", in: -100, want: 500},
		// clamp 四点边界（Reviewer Major-2）：499/500/8000/8001。
		{name: "499 收敛到 500", in: 499, want: 500},
		{name: "500 保留", in: 500, want: 500},
		{name: "下限内保留", in: 4000, want: 4000},
		{name: "8000 保留", in: 8000, want: 8000},
		{name: "8001 收敛到 8000", in: 8001, want: 8000},
		{name: "超上限收敛到 8000", in: 999999, want: 8000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValidateNetProbeRequest(NetProbeRequest{Host: "example.com", Mode: "dns", TimeoutMs: tt.in})
			if err != nil {
				t.Fatal(err)
			}
			if got.TimeoutMs != tt.want {
				t.Fatalf("TimeoutMs = %d, 期望 %d", got.TimeoutMs, tt.want)
			}
		})
	}

	// method：仅 GET（大小写不敏感），空视为 GET，其余收敛为 GET。
	for _, m := range []string{"", "GET", "get", "gEt", "POST", "DELETE", "TRACE;id"} {
		t.Run("method 收敛 "+m, func(t *testing.T) {
			got, err := ValidateNetProbeRequest(NetProbeRequest{Host: "example.com", Mode: "https", Method: m})
			if err != nil {
				t.Fatal(err)
			}
			if got.Method != "GET" {
				t.Fatalf("Method = %q, 期望 GET", got.Method)
			}
		})
	}
}

// ---------- 6. 入参不可变性 ----------

func TestNetProbeInputImmutable(t *testing.T) {
	// 红线：ValidateNetProbeRequest 返回新副本，绝不原地修改入参。
	req := NetProbeRequest{Host: "API.Example.COM", Mode: "https", Method: "POST", TimeoutMs: 999999}
	orig := req // 值拷贝快照（结构体无切片/指针字段）
	got, err := ValidateNetProbeRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if req != orig {
		t.Fatalf("入参被修改: %+v != %+v", req, orig)
	}
	if got.Host != "api.example.com" || got.Port != 443 || got.TimeoutMs != 8000 || got.Method != "GET" || got.Path != "/" {
		t.Fatalf("副本规整化错误: %+v", got)
	}
	// 修改返回值不得影响再次校验的结果。
	got.Host = "tampered"
	got2, _ := ValidateNetProbeRequest(req)
	if got2.Host != "api.example.com" {
		t.Fatal("返回值与入参共享状态")
	}
}
