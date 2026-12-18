package master

// 审计查询接口（GET /api/v1/audit）与全系统写操作埋点的内部（同包）测试：
//   - 六维过滤 / 分页 / 非法参数 400 / 降级 503；
//   - extractClientIP 的 XFF 多段回退、X-Real-IP、RemoteAddr 带/不带端口、IPv6 形态；
//   - 端到端集成：真实 NewServer + httptest 执行各分类典型写操作后拉取全部审计 JSON，
//     严格断言测试中使用的明文密钥/密码/token/单元全文均未出现（安全红线回归）；
//   - net_firewall_status 只读诊断执行后断言无审计记录（契约冻结）。
//
// 同包测试直接触达私有符号：alertStore（TriggerEvent 造事件）、webhookDisp.allowPrivateForTest
// （放行 httptest 回环做 webhook 真实往返）、auditStore（降级注入）。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// ---------------- 测试夹具 ----------------

// auditLogBuf 线程安全日志缓冲（server_test.go 的 syncLogBuffer 在 master_test 包，同包测试需自备）。
type auditLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *auditLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// auditFakeExec 按 action 返回可编程的假执行器（net_probe 默认 OK，可注入传输错误）。
type auditFakeExec struct {
	mu           sync.Mutex
	netProbeErr  error
	netProbeResp *protocol.CommandResponse
	// anyErr 非空时任意 action 的 ExecuteCommand 均返回该传输错误（补测 a 用）。
	anyErr error
	// agentFail 非空时非 net_probe action 返回 OK=false 携带该错误文案（补测 b：agent 侧失败）。
	agentFail string
	// online 为 true 时视为持活跃会话（bmc_power 需要在线代理节点）。
	online     bool
	execCalls  int
	lastAction string
}

func (f *auditFakeExec) setOnline(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.online = v
}

func (f *auditFakeExec) setNetProbeResp(r *protocol.CommandResponse) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.netProbeResp = r
}

func (f *auditFakeExec) setAnyErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.anyErr = err
}

func (f *auditFakeExec) setAgentFail(msg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.agentFail = msg
}

func (f *auditFakeExec) ExecuteCommand(ctx context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	f.mu.Lock()
	f.execCalls++
	f.lastAction = req.Action
	anyErr := f.anyErr
	netProbeErr := f.netProbeErr
	netProbeResp := f.netProbeResp
	agentFail := f.agentFail
	f.mu.Unlock()
	if anyErr != nil {
		return nil, anyErr
	}
	if req.Action == protocol.ActionNetProbe && netProbeErr != nil {
		return nil, netProbeErr
	}
	if agentFail != "" && req.Action != protocol.ActionNetProbe {
		return &protocol.CommandResponse{OK: false, Error: agentFail}, nil
	}
	if req.Action == protocol.ActionNetProbe && netProbeResp != nil {
		return netProbeResp, nil
	}
	return &protocol.CommandResponse{OK: true, Output: "ok " + req.Action}, nil
}
func (f *auditFakeExec) HasSession(nodeID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.online
}
func (f *auditFakeExec) ActiveCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.online {
		return 1
	}
	return 0
}

// auditSetup 构造带独立 FileStore/Hub/日志缓冲/假 executor 的测试 Server（不启动评估循环）。
func auditSetup(t *testing.T) (*Server, *httptest.Server, string, *auditFakeExec) {
	t.Helper()
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	var logBuf auditLogBuf
	testLog := log.New(&logBuf, "", log.LstdFlags)
	hub := NewHub(store, testLog)
	t.Cleanup(hub.CloseAll)
	// 预置一次性引导 token（enroll 需有效 token，与 server_test.go 的做法一致）。
	if _, err := store.EnsureInitialToken("bp_audit_seed", false); err != nil {
		t.Fatalf("EnsureInitialToken: %v", err)
	}
	fake := &auditFakeExec{}
	// 预置一个离线代理候选节点（bmc_power 前由测试临时切 online=true，避免影响删除类用例）。
	if err := store.SaveNode(&NodeRecord{
		ID: "audit-proxy-node",
		Host: protocol.HostSummary{
			Hostname:   "audit-proxy-host",
			PrimaryIPs: []string{"10.10.0.9"},
		},
	}); err != nil {
		t.Fatalf("SaveNode proxy candidate: %v", err)
	}
	// DataDir 置空避免 FileStore 与 Server 争用同一 state 文件锁；审计为纯内存模式。
	srv := NewServerWithExecutor(Config{}, store, hub, fake, testLog)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = srv.Close() })
	return srv, ts, dir, fake
}

// auditSeedNode 通过 enroll 流程创建节点并返回 ID（token 为 auditSetup 预置的 bp_audit_seed，
// 一次性 token 首个节点消费；后续节点由调用方先 POST /api/v1/tokens 换新 token）。
func auditSeedNode(t *testing.T, ts *httptest.Server, token, hostname string) string {
	t.Helper()
	_, raw := auditDo(t, ts, "POST", "/api/v1/enroll", map[string]any{
		"token":         token,
		"agent_version": "0.0.0-test",
		"host": map[string]any{
			"hostname":   hostname,
			"os":         "linux",
			"kernel":     "6.x",
			"arch":       "amd64",
			"cpu_cores":  4,
			"mem_total":  8 << 30,
			"disk_total": 100 << 30,
		},
	}, nil)
	var out struct {
		NodeID string `json:"node_id"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.NodeID == "" {
		t.Fatalf("enroll seed node failed: %v raw=%s", err, string(raw))
	}
	return out.NodeID
}

// auditDo 发起 JSON 请求（可附带头），返回响应与原始 body。
func auditDo(t *testing.T, ts *httptest.Server, method, path string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	raw, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res, raw
}

// hookHost 提取 httptest 服务 URL 的 host:port（供内嵌 userinfo 的 webhook URL 拼用，
// 保留回环地址语义以命中 allowPrivateForTest 放行）。
func hookHost(tsURL string) string {
	u, err := neturl.Parse(tsURL)
	if err != nil {
		panic("invalid httptest URL: " + err.Error())
	}
	return u.Host
}

// auditListEvents 拉取全部审计事件（limit=500 上限，测试数据量远小于此）。
func auditListEvents(t *testing.T, ts *httptest.Server, query string) AuditListResponse {
	t.Helper()
	resp, raw := auditDo(t, ts, "GET", "/api/v1/audit?"+query, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/audit?%s: status=%d body=%s", query, resp.StatusCode, string(raw))
	}
	var out AuditListResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode audit list: %v raw=%s", err, string(raw))
	}
	return out
}

// ---------------- 查询接口 ----------------

// auditSeedEvents 直接经 AuditStore.Record 播种可过滤的测试事件。
func auditSeedEvents(t *testing.T, srv *Server) {
	t.Helper()
	st := srv.readAuditStore()
	if st == nil {
		t.Fatal("auditStore 未初始化")
	}
	base := []AuditEvent{
		{Category: AuditCategoryService, Action: "service_control", NodeID: "n1", Target: "nginx.service",
			Status: AuditStatusSuccess, Summary: "nginx restart", Detail: map[string]string{"unit": "nginx.service"}},
		{Category: AuditCategoryService, Action: "service_unit_save", NodeID: "n2", Target: "api.service",
			Status: AuditStatusFailed, Summary: "保存失败", Detail: map[string]string{"unit_name": "api.service"}},
		{Category: AuditCategoryTokens, Action: "token_create", Status: AuditStatusSuccess,
			Summary: "创建注册口令", Detail: map[string]string{"reusable": "true"}},
		{Category: AuditCategoryNetProbe, Action: "net_probe", NodeID: "n1", Target: "db.internal",
			Status: AuditStatusSuccess, Summary: "db.internal dns 探测", Detail: map[string]string{"host": "db.internal"}},
	}
	for _, ev := range base {
		// 递增时间戳保证倒序稳定可预测（追加序 → Query 按 TimestampUnix 倒序）。
		ev.TimestampUnix = time.Now().Add(time.Duration(len(ev.ID)+1) * -time.Second).Unix()
		if err := st.Record(ev); err != nil {
			t.Fatalf("seed audit event: %v", err)
		}
	}
}

func TestAuditQuerySixDimensionsAndPagination(t *testing.T) {
	srv, ts, _, _ := auditSetup(t)
	auditSeedEvents(t, srv)

	// 无过滤：4 条。
	all := auditListEvents(t, ts, "")
	if all.Total != 4 {
		t.Fatalf("expect total=4 got %d", all.Total)
	}

	cases := []struct {
		query string
		total int
		hasID bool // 校验首条事件分类
		cats  AuditCategory
	}{
		{"category=service", 2, false, AuditCategoryService},
		{"category=tokens", 1, false, AuditCategoryTokens},
		{"node_id=n1", 2, false, ""},
		{"status=failed", 1, false, ""},
		{"q=nginx", 1, false, ""},
		{"q=REUSABLE", 1, false, ""}, // 大小写不敏感
		{"category=net_probe&node_id=n1&status=success", 1, false, AuditCategoryNetProbe},
	}
	for _, c := range cases {
		got := auditListEvents(t, ts, c.query)
		if got.Total != c.total {
			t.Fatalf("query %s: expect total=%d got %d", c.query, c.total, got.Total)
		}
		if c.cats != "" && len(got.Events) > 0 && got.Events[0].Category != c.cats {
			t.Fatalf("query %s: expect category=%s got %s", c.query, c.cats, got.Events[0].Category)
		}
	}

	// 组合过滤：service + failed → 1 条且首条为 service_unit_save。
	got := auditListEvents(t, ts, "category=service&status=failed")
	if got.Total != 1 || len(got.Events) != 1 || got.Events[0].Action != "service_unit_save" {
		t.Fatalf("combined filter mismatch: %+v", got)
	}

	// 分页：limit=2 offset=0 → 2 条 total=4；offset=3 → 1 条；offset=4（超出总数）→ 空 events 非 null 且 total 正确。
	pg := auditListEvents(t, ts, "limit=2&offset=0")
	if pg.Total != 4 || len(pg.Events) != 2 {
		t.Fatalf("pagination page1 mismatch: %+v", pg)
	}
	pg = auditListEvents(t, ts, "limit=2&offset=2")
	if pg.Total != 4 || len(pg.Events) != 2 {
		t.Fatalf("pagination page2 mismatch: %+v", pg)
	}
	pg = auditListEvents(t, ts, "limit=2&offset=4")
	if pg.Total != 4 || len(pg.Events) != 0 {
		t.Fatalf("pagination beyond total mismatch: %+v", pg)
	}

	// 空 events 必须序列化为 [] 而非 null。
	resp, raw := auditDo(t, ts, "GET", "/api/v1/audit?q=__no_such_match__", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("empty query status=%d body=%s", resp.StatusCode, string(raw))
	}
	if !strings.Contains(string(raw), `"events":[]`) {
		t.Fatalf("empty events must serialize as [] not null: %s", string(raw))
	}
	var empty AuditListResponse
	if err := json.Unmarshal(raw, &empty); err != nil || empty.Events == nil || empty.Total != 0 {
		t.Fatalf("decode empty audit list: %v events=%v err=%v", string(raw), empty.Events, err)
	}
}

func TestAuditQueryInvalidParamsReturn400(t *testing.T) {
	_, ts, _, _ := auditSetup(t)
	bad := []string{
		"limit=abc", "limit=0", "limit=-3",
		"offset=abc", "offset=-1",
		"category=bogus",
		"status=bogus",
		"since_ts=abc", "since_ts=-5",
		"until_ts=abc", "until_ts=-1",
	}
	for _, q := range bad {
		resp, raw := auditDo(t, ts, "GET", "/api/v1/audit?"+q, nil, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("query %s: expect 400 got %d body=%s", q, resp.StatusCode, string(raw))
		}
		var out map[string]string
		_ = json.Unmarshal(raw, &out)
		if out["error"] == "" {
			t.Fatalf("query %s: expect chinese error message, got %s", q, string(raw))
		}
	}
}

// TestAuditAttributionPATAndTimeRange 验证 F-02 归因维度：
//   - PAT（Bearer）写操作审计 auth_method=pat + credential_id=令牌 id + actor=创建者；
//   - Cookie 会话写操作审计 auth_method=cookie 且 credential_id 为空；
//   - GET /api/v1/audit 支持 actor / credential_id / since_ts / until_ts 过滤。
func TestAuditAttributionPATAndTimeRange(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	auth, _, err := NewConsoleAuth(dir, "initial-admin-password")
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(Config{DataDir: dir, ConsoleAuth: auth}, store, NewHub(store, nil), nil)
	t.Cleanup(func() { _ = server.Close() })

	do := func(method, path, body string, bearer string, cookie *http.Cookie) (*http.Response, []byte) {
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, "http://localhost"+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", "http://localhost")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		return w.Result(), w.Body.Bytes()
	}

	// admin Cookie 登录。
	res, raw := do("POST", "/api/v1/auth/login", `{"username":"admin","password":"initial-admin-password"}`, "", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("login: %d %s", res.StatusCode, raw)
	}
	admin := res.Cookies()[0]

	// 创建 PAT（admin 角色，无策略）。
	res, raw = do("POST", "/api/v1/auth/tokens", `{"name":"attributed","role":"admin","ttl_days":7}`, "", admin)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("create token: %d %s", res.StatusCode, raw)
	}
	var tokOut struct {
		Token struct {
			ID string `json:"id"`
		} `json:"token"`
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(raw, &tokOut); err != nil || tokOut.Secret == "" {
		t.Fatalf("decode token create: %v raw=%s", err, raw)
	}
	patID := tokOut.Token.ID

	// PAT Bearer 写操作（注册口令创建，返回 201）→ 审计 auth_method=pat。
	res, raw = do("POST", "/api/v1/tokens", `{"reusable":false}`, tokOut.Secret, nil)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("pat token create: %d %s", res.StatusCode, raw)
	}
	// Cookie 会话写操作 → 审计 auth_method=cookie。
	res, raw = do("POST", "/api/v1/tokens", `{"reusable":true}`, "", admin)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("cookie token create: %d %s", res.StatusCode, raw)
	}

	list := func(query string) AuditListResponse {
		res, raw := do("GET", "/api/v1/audit?"+query, "", "", admin)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("audit list %s: %d %s", query, res.StatusCode, raw)
		}
		var out AuditListResponse
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode audit list: %v raw=%s", err, raw)
		}
		return out
	}

	// 归因字段断言：credential_id 过滤命中 PAT 写操作那一条。
	byCred := list("credential_id=" + patID)
	if byCred.Total != 1 || len(byCred.Events) != 1 {
		t.Fatalf("credential_id filter: total=%d events=%+v", byCred.Total, byCred.Events)
	}
	ev := byCred.Events[0]
	if ev.AuthMethod != "pat" || ev.CredentialID != patID || ev.Actor != "admin" || ev.Action != "token_create" {
		t.Fatalf("pat attribution mismatch: %+v", ev)
	}

	// actor 过滤：四条写操作（console_login + api_token_create + 2 次 token_create）都是 admin。
	byActor := list("actor=admin")
	if byActor.Total != 4 {
		t.Fatalf("actor filter total=%d want 4", byActor.Total)
	}
	// actor 不匹配 → 空。
	if got := list("actor=nosuchuser"); got.Total != 0 {
		t.Fatalf("actor nosuch total=%d", got.Total)
	}
	// credential_id 过滤：cookie 事件留空，PAT id 不命中。
	if got := list("credential_id=zzz"); got.Total != 0 {
		t.Fatalf("credential nosuch total=%d", got.Total)
	}

	// 时间范围：since_ts 取最早事件（console_login）时间戳（含），until_ts 取当前（含）。
	now := time.Now().Unix()
	var minTS int64 = now + 100000
	for _, e := range byActor.Events {
		if e.TimestampUnix < minTS {
			minTS = e.TimestampUnix
		}
	}
	win := list(fmt.Sprintf("since_ts=%d&until_ts=%d", minTS, now))
	if win.Total != 4 {
		t.Fatalf("time window total=%d want 4 (events=%+v)", win.Total, win.Events)
	}
	// since_ts 推到未来 → 空窗口。
	if got := list(fmt.Sprintf("since_ts=%d", now+3600)); got.Total != 0 {
		t.Fatalf("future since_ts total=%d", got.Total)
	}
}

func TestAuditQueryDegradesTo503WhenStoreNil(t *testing.T) {
	srv, ts, _, _ := auditSetup(t)
	// 模拟初始化降级（Close 已置 nil 的对称语义）。
	srv.alertCloseMu.Lock()
	srv.auditStore = nil
	srv.alertCloseMu.Unlock()
	resp, raw := auditDo(t, ts, "GET", "/api/v1/audit", nil, nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expect 503 got %d body=%s", resp.StatusCode, string(raw))
	}
}

// ---------------- extractClientIP ----------------

func TestExtractClientIP(t *testing.T) {
	newReq := func(remote string, headers map[string]string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = remote
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		return r
	}
	cases := []struct {
		name string
		req  *http.Request
		want string
	}{
		{"XFF 多段取首个", newReq("10.0.0.1:1234", map[string]string{"X-Forwarded-For": "203.0.113.9, 70.41.3.18"}), "203.0.113.9"},
		{"XFF 首段非法回退 RemoteAddr", newReq("10.0.0.1:1234", map[string]string{"X-Forwarded-For": "not-an-ip, 203.0.113.9"}), "10.0.0.1"},
		{"XFF 空段跳过", newReq("10.0.0.1:1234", map[string]string{"X-Forwarded-For": ", 203.0.113.9"}), "10.0.0.1"},
		{"X-Real-IP", newReq("10.0.0.1:1234", map[string]string{"X-Real-IP": "198.51.100.7"}), "198.51.100.7"},
		{"X-Real-IP 非法回退 RemoteAddr", newReq("10.0.0.1:1234", map[string]string{"X-Real-IP": "bad"}), "10.0.0.1"},
		{"RemoteAddr 带端口", newReq("192.0.2.55:4321", nil), "192.0.2.55"},
		{"RemoteAddr 不带端口（裸 IPv4）", newReq("192.0.2.55", nil), "192.0.2.55"},
		{"IPv6 [::1]:port 剥端口", newReq("[::1]:8080", nil), "::1"},
		{"裸 IPv6 无端口原样", newReq("2001:db8::1", nil), "2001:db8::1"},
		{"XFF 合法 IPv6", newReq("10.0.0.1:1234", map[string]string{"X-Forwarded-For": "2001:db8::42, 203.0.113.9"}), "2001:db8::42"},
		{"全缺失返回空串", newReq("", nil), ""},
		{"全非法返回空串", newReq("garbage!!", map[string]string{"X-Forwarded-For": "%%%", "X-Real-IP": "###"}), ""},
		// SplitHostPort 成功但 host 非法（主机名+端口不是 IP）：绝不写入 ClientIP。
		{"RemoteAddr 主机名+端口非法返回空串", newReq("example.com:1234", nil), ""},
		{"RemoteAddr 垃圾含端口非法返回空串", newReq("not an ip addr:77", nil), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := extractClientIP(c.req); got != c.want {
				t.Fatalf("extractClientIP = %q, want %q", got, c.want)
			}
		})
	}
}

// ---------------- 端到端集成 + 脱敏红线 ----------------

// TestAuditIntegrationAllCategoriesAndRedaction 端到端集成：真实 NewServer + httptest
// 执行全部 9 个审计分类的典型写操作（含失败分支），随后拉取全量审计 JSON 做
// 分类覆盖、只读零审计与敏感明文零泄露（安全红线）断言。
func TestAuditIntegrationAllCategoriesAndRedaction(t *testing.T) {
	srv, ts, _, fake := auditSetup(t)

	// 两个节点（其一稍后删除）：bp_audit_seed 为一次性 token，第二节点前先换新 token。
	nodeA := auditSeedNode(t, ts, "bp_audit_seed", "audit-node-a")
	_, raw := auditDo(t, ts, "POST", "/api/v1/tokens", map[string]any{"reusable": false}, nil)
	var seedTok struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &seedTok); err != nil || seedTok.Token == "" {
		t.Fatalf("seed token for nodeB: %s", string(raw))
	}
	nodeB := auditSeedNode(t, ts, seedTok.Token, "audit-node-b")

	// ---- secrets（全部为测试专用明文，最后统一断言未泄露到审计 JSON） ----
	const (
		bmcPassword  = "BMC-S3cr3t-Pl4in!-bmc"
		whSecret     = "wh-S3cr3t-Pl4in!-hook"
		whSignSecret = "wh-Sign-S3cr3t-Pl4in!-hook"
		wsPassword   = "ws-S3cr3t-Pl4in!-svc"
		wsAPIKey     = "ws-api-S3cr3t-Pl4in!-svc"
		aiAPIKey     = "ai-S3cr3t-Pl4in!-key"
		unitContent  = "[Unit]\nDescription=audit-secret-unit\nExecStart=/bin/echo audit-UNIT-CONTENT-SECRET\n"
		aptContent   = "deb http://mirror.internal/apt SECRET-APT-SOURCE full main\n"
		netProbeHost = "probe-target.internal"
	)
	// wsURLUserinfo 模拟 StatusURL 内嵌 user:pass@ 凭据：红线—— userinfo 段绝不随 URL 进审计。
	const wsURLUserinfo = "http://metrics:Sup3r-S3cr3t-URL@status.internal/metrics"
	const wsURLSecret = "Sup3r-S3cr3t-URL"
	secrets := []string{bmcPassword, whSecret, whSignSecret, wsPassword, wsAPIKey, aiAPIKey, unitContent, aptContent, wsURLSecret}

	// 1. tokens：创建可复用口令（响应含明文 token，绝不能进审计）。
	tokResp, tokRaw := auditDo(t, ts, "POST", "/api/v1/tokens", map[string]any{"reusable": true, "ttl_seconds": 3600}, nil)
	if tokResp.StatusCode != http.StatusCreated {
		t.Fatalf("create token: %d %s", tokResp.StatusCode, string(tokRaw))
	}
	var tokOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(tokRaw, &tokOut); err != nil || tokOut.Token == "" {
		t.Fatalf("decode token response: %v", string(tokRaw))
	}
	secrets = append(secrets, tokOut.Token)
	// 另建一个无 TTL 口令：审计须记生效 TTL=-1（永不过期）而非请求原值 0。
	_, noTTLRaw := auditDo(t, ts, "POST", "/api/v1/tokens", map[string]any{"reusable": false}, nil)
	var noTTLOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(noTTLRaw, &noTTLOut); err != nil || noTTLOut.Token == "" {
		t.Fatalf("decode no-ttl token response: %v", string(noTTLRaw))
	}
	secrets = append(secrets, noTTLOut.Token)

	// 2. alerts：规则 upsert / webhook upsert（含 secret+signing_secret）/ event ack。
	rule := AlertRule{ID: "rule_cpu", Name: "CPU 高", Enabled: true, Type: AlertTypeCPUHigh, Severity: SeverityWarning}
	if _, err := srv.alertStore.UpsertRule(rule); err != nil {
		t.Fatalf("UpsertRule: %v", err)
	}
	_, raw = auditDo(t, ts, "PUT", "/api/v1/alerts/rules/rule_cpu", map[string]any{"enabled": false}, nil)
	var ruleOut struct{ OK bool }
	if err := json.Unmarshal(raw, &ruleOut); err != nil || !ruleOut.OK {
		t.Fatalf("alert rule upsert: %s", string(raw))
	}
	// webhook：httptest 回环地址 + 同包放行私网（真实 URL 校验链路）；
	// URL 刻意内嵌 user:pass@ userinfo 凭据段：红线—— userinfo 凭据绝不随 URL 进审计。
	const hookURLSecret = "Sup3r-Hook-Secret"
	srv.webhookDisp.allowPrivateForTest = true
	_, raw = auditDo(t, ts, "POST", "/api/v1/alerts/webhooks", map[string]any{
		"id": "wh1", "name": "主 Webhook", "kind": "generic",
		"url":     "http://audit-hook:" + hookURLSecret + "@" + hookHost(ts.URL) + "/notify",
		"enabled": true,
		"secret":  whSecret, "signing_secret": whSignSecret,
	}, nil)
	var whOut struct {
		OK bool
	}
	if err := json.Unmarshal(raw, &whOut); err != nil || !whOut.OK {
		t.Fatalf("alert webhook upsert: %s", string(raw))
	}
	secrets = append(secrets, hookURLSecret)
	// webhook 删除（验证 alert_webhook_delete 埋点；删除前快照入审计，
	// 快照 URL 同样含 userinfo，删除场景一并覆盖凭据剥离）。
	_, raw = auditDo(t, ts, "DELETE", "/api/v1/alerts/webhooks/wh1", nil, nil)
	var whDel struct{ OK bool }
	if err := json.Unmarshal(raw, &whDel); err != nil || !whDel.OK {
		t.Fatalf("alert webhook delete: %s", string(raw))
	}

	// 造一条 firing 事件再 ack。
	if _, _, err := srv.alertStore.TriggerEvent(rule, nodeA, "audit-node-a", "CPU 使用率过高", "detail", time.Now().Unix()); err != nil {
		t.Fatalf("TriggerEvent: %v", err)
	}
	events, _ := srv.alertStore.ListEvents(AlertStatusFiring)
	if len(events) == 0 {
		t.Fatal("no firing event to ack")
	}
	_, raw = auditDo(t, ts, "POST", "/api/v1/alerts/history/"+events[0].ID+"/ack", nil, nil)
	var ackOut struct{ OK bool }
	if err := json.Unmarshal(raw, &ackOut); err != nil || !ackOut.OK {
		t.Fatalf("alert ack: %s", string(raw))
	}

	// 3. bmc_power：电源操作成功 + 凭证更新（含明文密码）。
	// 临时开启会话标记并把代理候选节点置 online（selectProxyForTarget 要求
	// Status==online 且 HasSession 双条件，否则 503 无代理）。
	fake.setOnline(true)
	if rec, ok := srv.store.GetNode("audit-proxy-node"); !ok {
		t.Fatal("proxy candidate node missing")
	} else {
		rec.Status = graph.StatusOnline
		if err := srv.store.SaveNode(rec); err != nil {
			t.Fatalf("mark proxy node online: %v", err)
		}
	}
	_, raw = auditDo(t, ts, "POST", "/api/v1/bmc/power", map[string]any{
		"target_ip": "192.0.2.10", "operation": "on",
	}, nil)
	var pwOut struct{ OK bool }
	if err := json.Unmarshal(raw, &pwOut); err != nil || !pwOut.OK {
		t.Fatalf("bmc power: %s", string(raw))
	}
	fake.setOnline(false)
	if rec, ok := srv.store.GetNode("audit-proxy-node"); ok {
		rec.Status = graph.StatusOffline
		if err := srv.store.SaveNode(rec); err != nil {
			t.Fatalf("mark proxy node offline: %v", err)
		}
	}
	_, raw = auditDo(t, ts, "PUT", "/api/v1/bmc/credentials", map[string]any{
		"scope": "host", "target_ip": "192.0.2.10", "username": "redfish-admin", "password": bmcPassword,
	}, nil)
	var credOut struct{ OK bool }
	if err := json.Unmarshal(raw, &credOut); err != nil || !credOut.OK {
		t.Fatalf("bmc credentials: %s", string(raw))
	}

	// 4. webservices：upsert（含 password/api_key 明文）+ delete。
	_, raw = auditDo(t, ts, "PUT", "/api/v1/nodes/"+nodeA+"/webservices-targets", map[string]any{
		"kind": "mysql", "name": "主库监控", "host": "127.0.0.1", "port": 3306,
		"status_url": wsURLUserinfo,
		"username":   "monitor", "password": wsPassword, "api_key": wsAPIKey, "enabled": true,
	}, nil)
	var wsOut struct {
		OK     bool
		Target struct {
			ID string `json:"id"`
		}
	}
	if err := json.Unmarshal(raw, &wsOut); err != nil || !wsOut.OK || wsOut.Target.ID == "" {
		t.Fatalf("webservices upsert: %s", string(raw))
	}
	_, raw = auditDo(t, ts, "DELETE", "/api/v1/nodes/"+nodeA+"/webservices-targets/"+wsOut.Target.ID, nil, nil)
	var wsDel struct{ OK bool }
	if err := json.Unmarshal(raw, &wsDel); err != nil || !wsDel.OK {
		t.Fatalf("webservices delete: %s", string(raw))
	}

	// 5. ai_endpoints：upsert（含 api_key 明文，路由已改指审计包装 handler）+ delete。
	_, raw = auditDo(t, ts, "POST", "/api/v1/ai/endpoints", map[string]any{
		"id": "ep1", "node_id": nodeA, "name": "内部 vLLM", "engine": "vllm",
		"url": "http://127.0.0.1:8000", "api_key": aiAPIKey,
	}, nil)
	var epOut struct {
		Endpoint struct {
			ID     string `json:"id"`
			HasKey bool   `json:"has_key"`
		}
	}
	if err := json.Unmarshal(raw, &epOut); err != nil || !epOut.Endpoint.HasKey || epOut.Endpoint.ID == "" {
		t.Fatalf("ai endpoint upsert: %s", string(raw))
	}
	_, raw = auditDo(t, ts, "DELETE", "/api/v1/ai/endpoints/"+epOut.Endpoint.ID, nil, nil)
	var epDel struct{ Deleted string }
	if err := json.Unmarshal(raw, &epDel); err != nil || epDel.Deleted != epOut.Endpoint.ID {
		t.Fatalf("ai endpoint delete: %s", string(raw))
	}

	// 6. net_probe：成功 + 传输失败（失败也须记审计）。
	fake.setNetProbeResp(&protocol.CommandResponse{
		OK: false,
		Data: map[string]any{
			"host": netProbeHost, "mode": "tcp",
			"error": "connection refused", "error_kind": string(protocol.NetErrorKindRefused),
		},
	})
	_, raw = auditDo(t, ts, "POST", "/api/v1/nodes/"+nodeA+"/command", map[string]any{
		"action": protocol.ActionNetProbe,
		"params": map[string]any{"host": netProbeHost, "port": 443, "mode": "tcp"},
	}, nil)
	if !strings.Contains(string(raw), `"ok":false`) {
		t.Fatalf("net_probe probe-fail response: %s", string(raw))
	}
	fake.setNetProbeResp(nil)
	_, raw = auditDo(t, ts, "POST", "/api/v1/nodes/"+nodeA+"/command", map[string]any{
		"action": protocol.ActionNetProbe,
		"params": map[string]any{"host": netProbeHost, "port": 53, "mode": "tcp"},
	}, nil)
	if !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("net_probe probe-ok response: %s", string(raw))
	}
	// 注：执行层传输失败（ExecuteCommand 返回 error）的 exec_error 埋点已由本测试
	// 前段的「补测 a（先行）」端到端覆盖（502 提前 return 前已记 failed 审计，
	// 且断言 error_kind=exec_error 与原始错误文案零泄露）；auditStatusFromResp
	// 的四分支另由 TestAuditStatusFromResp 单测覆盖。

	// 6b. ai_endpoints（handleNodeCommand 分支）：ai_service_control + ai_ollama_action。
	_, raw = auditDo(t, ts, "POST", "/api/v1/nodes/"+nodeA+"/command", map[string]any{
		"action": "ai_service_control",
		"params": map[string]any{"target": "内部推理服务", "operation": "start"},
	}, nil)
	if !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("ai_service_control response: %s", string(raw))
	}
	_, raw = auditDo(t, ts, "POST", "/api/v1/nodes/"+nodeA+"/command", map[string]any{
		"action": "ai_ollama_action",
		"params": map[string]any{"sub_action": "pull", "model": "qwen2:7b"},
	}, nil)
	if !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("ai_ollama_action response: %s", string(raw))
	}

	// 7. service：service_control 记审计；service_unit_save 带单元全文——全文绝不进审计。
	_, raw = auditDo(t, ts, "POST", "/api/v1/nodes/"+nodeA+"/command", map[string]any{
		"action": "service_control",
		"params": map[string]any{"unit": "nginx.service", "operation": "restart"},
	}, nil)
	if !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("service_control response: %s", string(raw))
	}
	_, raw = auditDo(t, ts, "POST", "/api/v1/nodes/"+nodeA+"/command", map[string]any{
		"action": "service_unit_save",
		"params": map[string]any{"unit": "audit-demo.service", "content": unitContent, "restart": true},
	}, nil)
	if !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("service_unit_save response: %s", string(raw))
	}

	// 8. sources：apt_sources_save 带源文件全文（全文绝不进审计）+ apt_update。
	_, raw = auditDo(t, ts, "POST", "/api/v1/nodes/"+nodeA+"/command", map[string]any{
		"action": "apt_sources_save",
		"params": map[string]any{"path": "/etc/apt/sources.list.d/internal.list", "content": aptContent, "run_update": false},
	}, nil)
	if !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("apt_sources_save response: %s", string(raw))
	}
	_, raw = auditDo(t, ts, "POST", "/api/v1/nodes/"+nodeA+"/command", map[string]any{
		"action": "apt_update",
	}, nil)
	if !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("apt_update response: %s", string(raw))
	}

	// 9. 只读诊断：net_firewall_status / service_status / dmesg_logs 均不得记审计。
	_, raw = auditDo(t, ts, "POST", "/api/v1/nodes/"+nodeA+"/command", map[string]any{
		"action": protocol.ActionNetFirewallStatus,
	}, nil)
	if !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("net_firewall_status response: %s", string(raw))
	}
	_, _ = auditDo(t, ts, "POST", "/api/v1/nodes/"+nodeA+"/command", map[string]any{
		"action": "service_status", "params": map[string]any{},
	}, nil)
	_, _ = auditDo(t, ts, "POST", "/api/v1/nodes/"+nodeA+"/command", map[string]any{
		"action": "dmesg_logs",
	}, nil)

	// 10. node_meta：meta 更新（nodeA）+ 节点删除（nodeB，删前 hostname 快照入审计）。
	_, raw = auditDo(t, ts, "PUT", "/api/v1/nodes/"+nodeA+"/meta", map[string]any{
		"alias": "审计机甲", "group": "lab", "tags": []string{"audit", "audit"}, "notes": "secret-note-should-not-leak",
	}, nil)
	var metaOut struct{ OK bool }
	if err := json.Unmarshal(raw, &metaOut); err != nil || !metaOut.OK {
		t.Fatalf("node meta update: %s", string(raw))
	}
	secrets = append(secrets, "secret-note-should-not-leak")
	_, raw = auditDo(t, ts, "DELETE", "/api/v1/nodes/"+nodeB, nil, nil)
	var delOut struct{ OK bool }
	if err := json.Unmarshal(raw, &delOut); err != nil || !delOut.OK {
		t.Fatalf("node delete: %s", string(raw))
	}

	// 补测 a（先行）：传输失败（ExecuteCommand 返回 error）在 502 提前 return 前已记
	// failed 审计（error_kind=exec_error）；必须在拉取审计快照前触发。
	fake.setAnyErr(fmt.Errorf("dial tcp 10.9.9.9: CONNECT-SECRET-TOKEN boom"))
	resp502, raw502 := auditDo(t, ts, "POST", "/api/v1/nodes/"+nodeA+"/command", map[string]any{
		"action": protocol.ActionNetProbe,
		"params": map[string]any{"host": netProbeHost, "port": 443, "mode": "tcp"},
	}, nil)
	if resp502.StatusCode != http.StatusBadGateway || !strings.Contains(string(raw502), `"ok":false`) {
		t.Fatalf("net_probe transport failure response: %d %s", resp502.StatusCode, string(raw502))
	}
	fake.setAnyErr(nil)

	// ---- 拉取全部审计并做覆盖 + 红线断言 ----
	full := auditListEvents(t, ts, "limit=500")
	if full.Total == 0 {
		t.Fatal("no audit events recorded at all")
	}
	blob, err := json.Marshal(full)
	if err != nil {
		t.Fatalf("marshal audit blob: %v", err)
	}
	blobStr := string(blob)

	// 分类覆盖断言（9 分类中除只读外均应有记录）。
	seenCats := map[AuditCategory]int{}
	seenActions := map[string]int{}
	for _, ev := range full.Events {
		seenCats[ev.Category]++
		seenActions[ev.Action]++
	}
	for _, c := range []AuditCategory{
		AuditCategoryService, AuditCategorySources, AuditCategoryAIEndpoints,
		AuditCategoryWebservices, AuditCategoryAlerts, AuditCategoryBMCPower,
		AuditCategoryNodeMeta, AuditCategoryTokens, AuditCategoryNetProbe,
	} {
		if seenCats[c] == 0 {
			t.Errorf("category %s has no audit events (events=%d)", c, seenCats[c])
		}
	}
	for _, a := range []string{
		"token_create", "alert_rule_upsert", "alert_webhook_upsert", "alert_event_ack",
		"alert_webhook_delete", "bmc_power", "bmc_credentials_update",
		"webservices_target_create", "webservices_target_delete",
		"ai_endpoint_upsert", "ai_endpoint_delete",
		"ai_service_control", "ai_ollama_action",
		"net_probe", "service_control", "service_unit_save",
		"apt_sources_save", "apt_update",
		"node_meta_update", "node_delete",
	} {
		if seenActions[a] == 0 {
			t.Errorf("action %s has no audit events", a)
		}
	}

	// 只读契约断言：net_firewall_status / service_status / dmesg_logs 零记录。
	for _, a := range []string{protocol.ActionNetFirewallStatus, "service_status", "dmesg_logs"} {
		if seenActions[a] != 0 {
			t.Errorf("read-only action %s must not record audit, got %d", a, seenActions[a])
		}
	}
	if strings.Contains(blobStr, protocol.ActionNetFirewallStatus) || strings.Contains(blobStr, "dmesg_logs") {
		t.Error("read-only diagnostic action leaked into audit JSON")
	}

	// net_probe 断言：3 条（agent 探测失败 + 传输失败 exec_error + 成功），detail 只含白名单字段。
	if seenActions["net_probe"] != 3 {
		t.Errorf("expect 3 net_probe audit events, got %d", seenActions["net_probe"])
	}
	for _, ev := range full.Events {
		if ev.Action == "net_probe" && ev.Status == AuditStatusFailed && ev.Detail["error_kind"] != string(protocol.NetErrorKindRefused) && ev.Detail["error_kind"] != "exec_error" {
			t.Errorf("net_probe failed event error_kind mismatch: %+v", ev.Detail)
		}
	}
	// exec_error 分支真实可达断言：存在一条 error_kind=exec_error 的 net_probe failed 事件，
	// 且传输错误原始文案（含敏感词 CONNECT-SECRET-TOKEN）未泄露进任何审计字段。
	execErrSeen := false
	for _, ev := range full.Events {
		if ev.Action == "net_probe" && ev.Status == AuditStatusFailed && ev.Detail["error_kind"] == "exec_error" {
			execErrSeen = true
		}
		if ev.Status == AuditStatusFailed && strings.Contains(fmt.Sprint(ev.Detail, ev.Summary, ev.Target), "CONNECT-SECRET-TOKEN") {
			t.Errorf("transport error raw text leaked into audit event: %+v", ev)
		}
	}
	if !execErrSeen {
		t.Error("no net_probe exec_error audit event: transport-failure path audit unreachable")
	}

	// 评审自查断言：service 分类的 target/summary 仅含单元文件名，绝不混入单元文件内容
	// （全文仅经 content 参数传入且已有零泄露断言，此处正向断言 target 形态合法）。
	for _, ev := range full.Events {
		if ev.Category != AuditCategoryService {
			continue
		}
		if strings.Contains(ev.Target, "\n") || strings.Contains(ev.Target, "[") ||
			strings.Contains(ev.Summary, "\n") || strings.Contains(ev.Summary, "[") {
			t.Errorf("service audit target/summary must carry unit name only, got target=%q summary=%q", ev.Target, ev.Summary)
		}
	}

	// webhook 埋点 URL 断言：upsert 与 delete 两处 detail.url 均已剥离 userinfo，
	// 仅保留 scheme://host/path（完整 userinfo 段与凭据本身由 secrets 红线循环反向断言）。
	whUpsertURLSeen := false
	whDeleteURLSeen := false
	for _, ev := range full.Events {
		switch ev.Action {
		case "alert_webhook_upsert":
			got := ev.Detail["url"]
			if got == "" || strings.Contains(got, "@") {
				t.Errorf("alert_webhook_upsert audit url must strip userinfo, got %q", got)
			}
			if !strings.HasSuffix(got, "/notify") {
				t.Errorf("alert_webhook_upsert audit url path lost: %q", got)
			}
			whUpsertURLSeen = true
		case "alert_webhook_delete":
			if got := ev.Detail["url"]; got == "" || strings.Contains(got, "@") {
				t.Errorf("alert_webhook_delete audit url must strip userinfo, got %q", got)
			}
			whDeleteURLSeen = true
		}
	}
	if !whUpsertURLSeen || !whDeleteURLSeen {
		t.Errorf("webhook audit events missing: upsert=%v delete=%v", whUpsertURLSeen, whDeleteURLSeen)
	}

	// node_delete 断言：hostname 来自删前快照（删后 GetNode 必失败）。
	found := false
	for _, ev := range full.Events {
		if ev.Action == "node_delete" {
			found = true
			if ev.Detail["hostname"] != "audit-node-b" || ev.Hostname != "" {
				t.Errorf("node_delete event must carry pre-delete hostname snapshot: %+v", ev)
			}
		}
	}
	if !found {
		t.Error("node_delete event not found")
	}

	// webservices 埋点断言：StatusURL 的 userinfo 凭据段已剥离，仅保留 scheme://host/path。
	wsURLSeen := false
	for _, ev := range full.Events {
		if ev.Action == "webservices_target_create" {
			if got := ev.Detail["url"]; got != "http://status.internal/metrics" {
				t.Errorf("webservices audit url must strip userinfo, got %q", got)
			}
			wsURLSeen = true
		}
	}
	if !wsURLSeen {
		t.Error("webservices_target_create audit event not found")
	}

	// tokens 审计断言：ttl_seconds 记生效时长——3600 原样、无 TTL 记 -1（而非请求原值 0）。
	ttlOK := false
	noTTLOk := false
	for _, ev := range full.Events {
		if ev.Action != "token_create" {
			continue
		}
		switch ev.Detail["ttl_seconds"] {
		case "3600":
			ttlOK = true
		case "-1":
			noTTLOk = true
		}
	}
	if !ttlOK || !noTTLOk {
		t.Errorf("token ttl_seconds assertions: with-ttl=%v no-ttl=%v", ttlOK, noTTLOk)
	}

	// 红线断言：所有测试明文密钥/密码/token/单元全文/源文件全文绝不出现。
	for _, s := range secrets {
		if strings.Contains(blobStr, s) {
			t.Errorf("SENSITIVE plaintext %q leaked into audit JSON", s)
		}
	}
	// webhook URL 内嵌 userinfo 形态专项反向断言：完整 userinfo 段与凭据均零出现
	//（凭据本体 hookURLSecret 已由上方 secrets 循环覆盖，此处补完整段形态）。
	if strings.Contains(blobStr, "audit-hook:"+hookURLSecret+"@") || strings.Contains(blobStr, "audit-hook:") {
		t.Error("webhook URL userinfo segment leaked into audit JSON")
	}

	// 补测 d：alerts 失败分支埋点——ack 不存在事件 → 404 + failed 审计（error_kind=not_found）。
	_, raw = auditDo(t, ts, "POST", "/api/v1/alerts/history/ae_no_such/ack", nil, nil)
	var ackErrOut map[string]string
	if err := json.Unmarshal(raw, &ackErrOut); err != nil || ackErrOut["error"] == "" {
		t.Fatalf("ack not-found response: %s", string(raw))
	}
	// 补测 d：webhook 非法参数（非 http scheme 被 SSRF 预校验拦截）→ 400（无审计记录属预期，
	// 拦截发生在 store 写入前）。
	_, raw = auditDo(t, ts, "POST", "/api/v1/alerts/webhooks", map[string]any{
		"id": "wh_bad", "name": "非法", "kind": "generic", "url": "ftp://example.invalid/hook",
	}, nil)
	if err := json.Unmarshal(raw, &ackErrOut); err != nil || ackErrOut["error"] == "" {
		t.Fatalf("webhook bad-url response: %s", string(raw))
	}
	alertsFailed := auditListEvents(t, ts, "category=alerts&status=failed")
	ackFailSeen := false
	for _, ev := range alertsFailed.Events {
		if ev.Action == "alert_event_ack" && ev.Detail["error_kind"] == "not_found" && ev.Detail["event_id"] == "ae_no_such" {
			ackFailSeen = true
		}
	}
	if !ackFailSeen {
		t.Errorf("alert ack not-found failed audit missing: %+v", alertsFailed.Events)
	}
	// 单元全文的任意片段同样禁止（防止部分拼接泄露）。
	for _, frag := range []string{"audit-UNIT-CONTENT-SECRET", "SECRET-APT-SOURCE", "Description=audit-secret-unit"} {
		if strings.Contains(blobStr, frag) {
			t.Errorf("sensitive fragment %q leaked into audit JSON", frag)
		}
	}
}

// auditStatusFromResp 的三分支（传输错误/无响应/agent 失败/成功）。
func TestAuditStatusFromResp(t *testing.T) {
	if st, ek := auditStatusFromResp(nil, fmt.Errorf("boom")); st != AuditStatusFailed || ek != "exec_error" {
		t.Fatalf("exec error branch: %s %s", st, ek)
	}
	if st, ek := auditStatusFromResp(nil, nil); st != AuditStatusFailed || ek != "no_response" {
		t.Fatalf("no response branch: %s %s", st, ek)
	}
	if st, ek := auditStatusFromResp(&protocol.CommandResponse{OK: false}, nil); st != AuditStatusFailed || ek != "agent_error" {
		t.Fatalf("agent error branch: %s %s", st, ek)
	}
	if st, ek := auditStatusFromResp(&protocol.CommandResponse{OK: true}, nil); st != AuditStatusSuccess || ek != "" {
		t.Fatalf("success branch: %s %s", st, ek)
	}
}

// ai_service_control / ai_ollama_action / service_unit_create / 源 mirror 类动作：
// 走 handleNodeCommand 的埋点分派断言（补集成测试未覆盖的分支）。
func TestAuditNodeCommandBranchCoverage(t *testing.T) {
	srv, ts, _, fake := auditSetup(t)
	node := auditSeedNode(t, ts, "bp_audit_seed", "audit-branch-node")

	branches := []struct {
		action  string
		params  map[string]any
		wantAct string
		wantCat AuditCategory
	}{
		{"ai_service_control", map[string]any{"target": "内部服务", "operation": "start"}, "ai_service_control", AuditCategoryAIEndpoints},
		{"ai_ollama_action", map[string]any{"sub_action": "pull", "model": "qwen2:7b"}, "ai_ollama_action", AuditCategoryAIEndpoints},
		{"apt_mirror_apply", map[string]any{"mirror": "tuna", "run_update": true}, "apt_mirror_apply", AuditCategorySources},
		{"pkg_mirror_apply", map[string]any{"mirror_name": "aliyun"}, "pkg_mirror_apply", AuditCategorySources},
		{"pkg_update", nil, "pkg_update", AuditCategorySources},
		{"pkg_sources_save", map[string]any{"path": "/etc/yum.repos.d/internal.repo", "content": "FULL-REPO-CONTENT"}, "pkg_sources_save", AuditCategorySources},
		{"service_unit_create", map[string]any{"unit": "new-demo.service", "content": "[Unit]\nDescription=create-full\n"}, "service_unit_create", AuditCategoryService},
	}
	for _, b := range branches {
		resp, raw := auditDo(t, ts, "POST", "/api/v1/nodes/"+node+"/command", map[string]any{
			"action": b.action, "params": b.params,
		}, nil)
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"ok":true`) {
			t.Fatalf("%s response: %d %s", b.action, resp.StatusCode, string(raw))
		}
	}
	// 补测 b：agent 侧失败（resp.OK=false）→ status=failed 端到端断言（service_control + bmc_power）。
	fake.setAgentFail("policy blocked: protected unit")
	_, raw := auditDo(t, ts, "POST", "/api/v1/nodes/"+node+"/command", map[string]any{
		"action": "service_control", "params": map[string]any{"unit": "nginx.service", "operation": "stop"},
	}, nil)
	if !strings.Contains(string(raw), `"ok":false`) {
		t.Fatalf("service_control agent-fail response: %s", string(raw))
	}
	// bmc_power 代理失败（resp.OK=false）：预置在线代理节点 + fake 持会话，经 handleBMCPowerPower 链路。
	fake.setOnline(true)
	if rec, ok := srv.store.GetNode("audit-proxy-node"); ok {
		rec.Status = graph.StatusOnline
		if err := srv.store.SaveNode(rec); err != nil {
			t.Fatalf("mark proxy node online: %v", err)
		}
	} else {
		t.Fatal("proxy candidate node missing")
	}
	_, raw = auditDo(t, ts, "POST", "/api/v1/bmc/power", map[string]any{
		"target_ip": "192.0.2.66", "operation": "cycle", "confirm": true,
	}, nil)
	// handleBMCPowerPower 失败路径回 502 + {"error":...}（无 ok 字段，既有契约语义）。
	if !strings.Contains(string(raw), "policy blocked") {
		t.Fatalf("bmc_power agent-fail response: %s", string(raw))
	}
	fake.setOnline(false)
	if rec, ok := srv.store.GetNode("audit-proxy-node"); ok {
		rec.Status = graph.StatusOffline
		if err := srv.store.SaveNode(rec); err != nil {
			t.Fatalf("mark proxy node offline: %v", err)
		}
	}

	list := auditListEvents(t, ts, "limit=500&node_id="+node)
	seen := map[string]AuditCategory{}
	for _, ev := range list.Events {
		seen[ev.Action] = ev.Category
	}
	for _, b := range branches {
		if cat, ok := seen[b.wantAct]; !ok {
			t.Errorf("action %s not recorded", b.wantAct)
		} else if cat != b.wantCat {
			t.Errorf("action %s category = %s, want %s", b.wantAct, cat, b.wantCat)
		}
	}
	// 补测 b 断言：agent 失败的 service_control 为 failed 且 error_kind=agent_error。
	svcFail := auditListEvents(t, ts, "category=service&status=failed&q=nginx.service")
	agentFailSeen := false
	for _, ev := range svcFail.Events {
		if ev.Action == "service_control" && ev.Detail["error_kind"] == "agent_error" && ev.Detail["unit"] == "nginx.service" {
			agentFailSeen = true
		}
	}
	if !agentFailSeen {
		t.Errorf("agent-side service_control failure audit missing: %+v", svcFail.Events)
	}
	// bmc_power agent 失败同样记 failed（error_kind=agent_error，target_ip 命中）。
	pwFail := auditListEvents(t, ts, "category=bmc_power&status=failed")
	pwFailSeen := false
	for _, ev := range pwFail.Events {
		if ev.Action == "bmc_power" && ev.Target == "192.0.2.66" && ev.Detail["error_kind"] == "agent_error" {
			pwFailSeen = true
		}
	}
	if !pwFailSeen {
		t.Errorf("bmc_power agent-fail audit missing: %+v", pwFail.Events)
	}
	fake.setAgentFail("")
	// pkg_sources_save 的全文红线。
	blob, _ := json.Marshal(list)
	if strings.Contains(string(blob), "FULL-REPO-CONTENT") {
		t.Error("pkg_sources_save content leaked into audit JSON")
	}
	// service_unit_create 全文红线。
	if strings.Contains(string(blob), "Description=create-full") {
		t.Error("service_unit_create content leaked into audit JSON")
	}
}

// auditRecord 的健壮性：auditStore 降级时静默跳过；ClientIP 从 XFF 头进审计。
func TestAuditRecordDegradesAndClientIP(t *testing.T) {
	srv, ts, _, _ := auditSetup(t)
	node := auditSeedNode(t, ts, "bp_audit_seed", "audit-cip-node")

	// 带 XFF 头的 token 创建 → ClientIP 记录首个合法段。
	_, _ = auditDo(t, ts, "POST", "/api/v1/tokens", map[string]any{"reusable": false},
		map[string]string{"X-Forwarded-For": "198.51.100.23, 10.0.0.1"})
	_, _ = auditDo(t, ts, "POST", "/api/v1/nodes/"+node+"/command", map[string]any{
		"action": protocol.ActionNetProbe, "params": map[string]any{"host": "cip.internal", "mode": "dns"},
	}, map[string]string{"X-Real-IP": "192.0.2.77"})

	list := auditListEvents(t, ts, "limit=500")
	foundToken := false
	foundProbe := false
	for _, ev := range list.Events {
		switch {
		case ev.Action == "token_create" && !foundToken:
			foundToken = true
			if ev.ClientIP != "198.51.100.23" {
				t.Errorf("token_create client_ip = %q, want 198.51.100.23", ev.ClientIP)
			}
		case ev.Action == "net_probe" && !foundProbe:
			foundProbe = true
			if ev.ClientIP != "192.0.2.77" {
				t.Errorf("net_probe client_ip = %q, want 192.0.2.77", ev.ClientIP)
			}
		}
	}
	if !foundToken || !foundProbe {
		t.Fatalf("missing audit events: token=%v probe=%v", foundToken, foundProbe)
	}

	// 降级：auditStore 置 nil 后写操作不 panic 不阻塞（业务响应仍 201/200）。
	srv.alertCloseMu.Lock()
	srv.auditStore = nil
	srv.alertCloseMu.Unlock()
	resp, raw := auditDo(t, ts, "POST", "/api/v1/tokens", map[string]any{"reusable": false}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("token create while audit degraded: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = auditDo(t, ts, "POST", "/api/v1/nodes/"+node+"/command", map[string]any{
		"action": protocol.ActionNetProbe, "params": map[string]any{"host": "degrade.internal", "mode": "dns"},
	}, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("net_probe while audit degraded: %d %s", resp.StatusCode, string(raw))
	}
}

// Close 幂等 + auditStore 对称关闭：独立构造带 DataDir 的 Server（不共享 FileStore 文件锁），
// Close 后查询 503、重复 Close 不报错；审计事件在关闭时已落盘 audit_log.json。
func TestServerCloseClosesAuditStoreOnce(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	hub := NewHub(store, log.New(io.Discard, "", 0))
	t.Cleanup(hub.CloseAll)
	srv := NewServerWithExecutor(Config{DataDir: dir}, store, hub, nil, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// 先记一条事件确保落盘非空。
	srv.auditRecord(httptest.NewRequest(http.MethodPost, "/", nil), AuditCategoryTokens, "token_create",
		"", "", AuditStatusSuccess, "关闭前事件", map[string]string{"k": "v"})

	if err := srv.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("second Close must be idempotent: %v", err)
	}
	if srv.readAuditStore() != nil {
		t.Fatal("auditStore must be nil after Close")
	}
	// Close 后查询接口降级 503。
	resp, _ := auditDo(t, ts, "GET", "/api/v1/audit", nil, nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("audit query after Close: expect 503 got %d", resp.StatusCode)
	}
	// 审计事件已落盘且可重新加载。
	raw, err := os.ReadFile(filepath.Join(dir, "audit_log.json"))
	if err != nil {
		t.Fatalf("read audit_log.json: %v", err)
	}
	var loaded []AuditEvent
	if err := json.Unmarshal(raw, &loaded); err != nil || len(loaded) != 1 || loaded[0].Action != "token_create" {
		t.Fatalf("persisted audit events mismatch: %s err=%v", string(raw), err)
	}
}

// TestBMCPowerAuditAttributionPreservedAcrossAsyncVerification 断言异步验证完成的
// bmc_power_verify 审计事件沿用原始请求的 actor / auth_method / credential_id /
// client_ip（F-02 归因在异步链路不丢失），且 detail 不含任何凭据。
func TestBMCPowerAuditAttributionPreservedAcrossAsyncVerification(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	hub := NewHub(store, log.New(io.Discard, "", 0))
	t.Cleanup(hub.CloseAll)
	srv := NewServerWithExecutor(Config{DataDir: dir}, store, hub, nil, log.New(io.Discard, "", 0))
	t.Cleanup(func() { _ = srv.Close() })

	r := httptest.NewRequest(http.MethodPost, "/api/v1/bmc/power", nil)
	r.RemoteAddr = "198.51.100.7:5555"
	ctx := context.WithValue(r.Context(), consoleUserKey{}, consoleUser{Username: "alice"})
	ctx = context.WithValue(ctx, patCredentialKey{}, &apiToken{ID: "tok_audit1"})
	r = r.WithContext(ctx)

	att := attributionFromRequest(r)
	if att.actor != "alice" || att.authMethod != "pat" || att.credentialID != "tok_audit1" || att.clientIP != "198.51.100.7" {
		t.Fatalf("unexpected attribution: %+v", att)
	}
	op, _, conflict, acquireErr := srv.bmcVerifier.acquire("10.9.8.7", "on", "redfish-user", "redfish-pass", att)
	if acquireErr != nil {
		t.Fatalf("unexpected acquire error: %v", acquireErr)
	}
	if conflict {
		t.Fatal("unexpected acquire conflict")
	}
	srv.bmcVerifier.finalizeVerification(op, "verified", "新鲜 Redfish PowerState=On 已验证")

	st := srv.readAuditStore()
	if st == nil {
		t.Fatal("audit store not initialized")
	}
	list := st.Query(AuditQueryFilter{Category: string(AuditCategoryBMCPower), Q: "bmc_power_verify", Limit: 10})
	var found *AuditEvent
	for i := range list.Events {
		if list.Events[i].Action == "bmc_power_verify" {
			found = &list.Events[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("bmc_power_verify audit event missing: %+v", list.Events)
	}
	if found.Actor != "alice" {
		t.Errorf("actor = %q, want alice", found.Actor)
	}
	if found.AuthMethod != "pat" || found.CredentialID != "tok_audit1" {
		t.Errorf("auth attribution = %q/%q, want pat/tok_audit1", found.AuthMethod, found.CredentialID)
	}
	if found.ClientIP != "198.51.100.7" {
		t.Errorf("client_ip = %q, want 198.51.100.7", found.ClientIP)
	}
	for k, v := range found.Detail {
		if strings.Contains(v, "redfish-pass") || strings.Contains(v, "redfish-user") {
			t.Errorf("detail[%s] leaks credentials: %q", k, v)
		}
	}
}
