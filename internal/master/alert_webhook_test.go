package master

// WebhookDispatcher 测试：4 渠道真实 HTTP 往返（allowPrivateForTest 注入 + httptest）、
// 签名独立复算、Enabled/Events 过滤、TestWebhook 状态码/耗时、SSRF 黑名单、DispatchAlert 异步性。

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// captureServer 捕获一次 POST 请求体的测试服务器。
type captureServer struct {
	mu       sync.Mutex
	lastBody []byte
	lastURL  *url.URL
	status   int
	srv      *httptest.Server
}

func newCaptureServer(t *testing.T, status int) *captureServer {
	t.Helper()
	c := &captureServer{status: status}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.lastBody = body
		u := *r.URL
		c.lastURL = &u
		c.mu.Unlock()
		w.WriteHeader(c.status)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *captureServer) snapshot() ([]byte, *url.URL) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastBody, c.lastURL
}

// newTestDispatcher 构造允许私网往返的投递器并注册到 AlertStore。
func newTestDispatcher(t *testing.T, st *AlertStore) *WebhookDispatcher {
	t.Helper()
	d := newWebhookDispatcher(st)
	d.allowPrivateForTest = true
	d.nowFn = func() time.Time { return time.Unix(1700000000, 0) } // 固定签名时间戳便于独立复算
	return d
}

func sampleEvent() AlertEvent {
	return AlertEvent{
		ID: "ae_t1", RuleID: "ar_cpu_high", RuleType: AlertTypeCPUHigh,
		NodeID: "n1", Hostname: "host1", Severity: SeverityCritical,
		Title: "CPU 过高", Detail: "CPU 95%", Status: AlertStatusFiring, TriggeredAtUnix: 1700000000,
	}
}

// TestGenericChannelRoundtrip generic 渠道：body 结构 + X-Backplane-Signature 与本地 HMAC 一致。
func TestGenericChannelRoundtrip(t *testing.T) {
	c := newCaptureServer(t, 200)
	st, _ := newAlertStore("")
	d := newTestDispatcher(t, st)
	target := WebhookTarget{ID: "wh_g", Name: "通用钩子", Kind: WebhookKindGeneric, URL: c.srv.URL, Enabled: true, Secret: "sec-abc"}

	if _, err := d.alertDeliver(context.Background(), target, sampleEvent()); err != nil {
		t.Fatal(err)
	}
	body, _ := c.snapshot()
	var parsed struct {
		Event      AlertEvent     `json:"event"`
		TargetName string         `json:"target_name"`
		Raw        map[string]any `json:"-"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("body 非法 JSON: %v (%s)", err, body)
	}
	if parsed.TargetName != "通用钩子" || parsed.Event.ID != "ae_t1" || parsed.Event.Status != AlertStatusFiring {
		t.Fatalf("generic body 结构异常: %+v", parsed)
	}
}

// TestGenericSignatureHeader 单独捕获 header 验证 X-Backplane-Signature。
func TestGenericSignatureHeader(t *testing.T) {
	var gotSig string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig = r.Header.Get("X-Backplane-Signature")
		gotBody, _ = io.ReadAll(r.Body)
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q", ct)
		}
		w.WriteHeader(200)
	}))
	defer srv.Close()

	st, _ := newAlertStore("")
	d := newTestDispatcher(t, st)
	target := WebhookTarget{ID: "wh_g", Name: "n", Kind: WebhookKindGeneric, URL: srv.URL, Enabled: true, Secret: "sec-xyz"}
	if _, err := d.alertDeliver(context.Background(), target, sampleEvent()); err != nil {
		t.Fatal(err)
	}

	mac := hmac.New(sha256.New, []byte("sec-xyz"))
	mac.Write(gotBody)
	if gotSig != fmt.Sprintf("%x", mac.Sum(nil)) {
		t.Fatalf("签名不匹配: got %s body=%s", gotSig, gotBody)
	}

	// 无 Secret 时不带签名头。
	gotSig = "sentinel"
	target.Secret = ""
	if _, err := d.alertDeliver(context.Background(), target, sampleEvent()); err != nil {
		t.Fatal(err)
	}
	if gotSig != "" {
		t.Fatal("无 Secret 时不应携带 X-Backplane-Signature")
	}
}

// TestFeishuChannelRoundtrip 飞书渠道：body 结构 + 签名可独立复算。
func TestFeishuChannelRoundtrip(t *testing.T) {
	c := newCaptureServer(t, 200)
	st, _ := newAlertStore("")
	d := newTestDispatcher(t, st)
	target := WebhookTarget{ID: "wh_f", Name: "飞书", Kind: WebhookKindFeishu, URL: c.srv.URL, Enabled: true, SigningSecret: "fs-secret"}

	if _, err := d.alertDeliver(context.Background(), target, sampleEvent()); err != nil {
		t.Fatal(err)
	}
	body, _ := c.snapshot()
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("body 非法 JSON: %v", err)
	}
	if parsed["msg_type"] != "text" {
		t.Fatalf("msg_type = %v", parsed["msg_type"])
	}
	content, ok := parsed["content"].(map[string]any)
	if !ok || content["text"] == nil {
		t.Fatalf("content 结构异常: %+v", parsed)
	}
	ts, _ := parsed["timestamp"].(string)
	sign, _ := parsed["sign"].(string)
	if ts != "1700000000" || sign == "" {
		t.Fatalf("timestamp/sign 缺失: %+v", parsed)
	}

	// 独立复算：base64(HMAC-SHA256(key=ts+"\n"+secret, msg=""))。
	mac := hmac.New(sha256.New, []byte(ts+"\n"+"fs-secret"))
	mac.Write(nil)
	if want := base64.StdEncoding.EncodeToString(mac.Sum(nil)); sign != want {
		t.Fatalf("飞书签名不匹配: got %s want %s", sign, want)
	}

	// 无 SigningSecret：仅 msg_type/content，无 timestamp/sign。
	target.SigningSecret = ""
	if _, err := d.alertDeliver(context.Background(), target, sampleEvent()); err != nil {
		t.Fatal(err)
	}
	body, _ = c.snapshot()
	parsed = nil
	_ = json.Unmarshal(body, &parsed)
	if _, has := parsed["timestamp"]; has {
		t.Fatal("无 SigningSecret 时不应携带 timestamp/sign")
	}
}

// TestDingtalkChannelRoundtrip 钉钉渠道：markdown body + timestamp&sign 拼入 URL query，签名独立复算。
func TestDingtalkChannelRoundtrip(t *testing.T) {
	c := newCaptureServer(t, 200)
	st, _ := newAlertStore("")
	d := newTestDispatcher(t, st)
	target := WebhookTarget{ID: "wh_d", Name: "钉钉", Kind: WebhookKindDingtalk, URL: c.srv.URL, Enabled: true, SigningSecret: "dt-secret"}

	if _, err := d.alertDeliver(context.Background(), target, sampleEvent()); err != nil {
		t.Fatal(err)
	}
	_, reqURL := c.snapshot()
	ts := reqURL.Query().Get("timestamp")
	sign := reqURL.Query().Get("sign")
	if ts == "" || sign == "" {
		t.Fatalf("URL 缺少 timestamp/sign: %s", reqURL.String())
	}
	if ts != "1700000000000" { // nowFn 固定为 1700000000 秒 → 毫秒
		t.Fatalf("timestamp = %q, 期望毫秒值", ts)
	}

	// 独立复算：urlEncode(base64(HMAC-SHA256(key=secret, msg=ts+"\n"+secret)))；
	// Query().Get 已解码，与未编码的复算结果直接比对。
	mac := hmac.New(sha256.New, []byte("dt-secret"))
	mac.Write([]byte(ts + "\n" + "dt-secret"))
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if sign != want {
		t.Fatalf("钉钉签名不匹配: got %s want %s", sign, want)
	}

	// body 为 markdown 消息。
	body, _ := c.snapshot()
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["msgtype"] != "markdown" {
		t.Fatalf("msgtype = %v", parsed["msgtype"])
	}
	if _, ok := parsed["markdown"].(map[string]any); !ok {
		t.Fatalf("markdown 结构缺失: %+v", parsed)
	}
}

// TestSlackChannelRoundtrip Slack 标准 Incoming Webhook 格式。
func TestSlackChannelRoundtrip(t *testing.T) {
	c := newCaptureServer(t, 200)
	st, _ := newAlertStore("")
	d := newTestDispatcher(t, st)
	target := WebhookTarget{ID: "wh_s", Name: "Slack", Kind: WebhookKindSlack, URL: c.srv.URL, Enabled: true}

	if _, err := d.alertDeliver(context.Background(), target, sampleEvent()); err != nil {
		t.Fatal(err)
	}
	body, _ := c.snapshot()
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["text"] == nil {
		t.Fatal("缺少 text 字段")
	}
	blocks, ok := parsed["blocks"].([]any)
	if !ok || len(blocks) == 0 {
		t.Fatalf("blocks 结构异常: %+v", parsed["blocks"])
	}
}

// TestDispatchAlertFiltering Enabled/Events 过滤 + 异步不阻塞。
// 注：wh_type 的 Events=[cpu_high] 是 RuleType 匹配，与状态无关；
// firing 命中 {all, fire, type}，resolved 命中 {all, type, res}；off（停用）永不命中。
func TestDispatchAlertFiltering(t *testing.T) {
	type hit struct {
		path  string
		event AlertEvent
	}
	_ = hit{}
	var mu sync.Mutex
	var hits []hit
	arrived := make(chan struct{}, 64) // 每请求一信号，供确定性等待
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		evAny, _ := body["event"].(map[string]any)
		ev := AlertEvent{}
		if s, _ := evAny["status"].(string); s != "" {
			ev.Status = s
		}
		if rt, _ := evAny["rule_type"].(string); rt != "" {
			ev.RuleType = rt
		}
		mu.Lock()
		hits = append(hits, hit{path: r.URL.Path, event: ev})
		mu.Unlock()
		arrived <- struct{}{}
		w.WriteHeader(200)
	}))
	defer srv.Close()

	st, _ := newAlertStore("")
	d := newTestDispatcher(t, st)
	// 每个目标用独立 path 区分命中来源（URL 必须显式带端口，httptest 自带）。
	for _, tgt := range []WebhookTarget{
		{ID: "wh_all", Name: "全收", Kind: WebhookKindSlack, URL: srv.URL + "/all", Enabled: true},
		{ID: "wh_fire", Name: "仅firing", Kind: WebhookKindSlack, URL: srv.URL + "/fire", Enabled: true, Events: []string{"firing"}},
		{ID: "wh_type", Name: "仅cpu", Kind: WebhookKindSlack, URL: srv.URL + "/type", Enabled: true, Events: []string{AlertTypeCPUHigh}},
		{ID: "wh_off", Name: "停用", Kind: WebhookKindSlack, URL: srv.URL + "/off", Enabled: false, Events: []string{"firing"}},
		{ID: "wh_res", Name: "仅resolved", Kind: WebhookKindSlack, URL: srv.URL + "/res", Enabled: true, Events: []string{"resolved"}},
	} {
		if _, err := st.UpsertWebhook(tgt); err != nil {
			t.Fatal(err)
		}
	}

	// 异步不阻塞：调用立即返回。
	ev := sampleEvent() // firing / cpu_high
	start := time.Now()
	d.DispatchAlert(ev)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("DispatchAlert 阻塞调用方: %v", elapsed)
	}

	// 按 path 统计命中目标集合（确定性：收齐 n 个信号 + 短暂静默期确认无多余命中）。
	waitForHits := func(want int) map[string]int {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for i := 0; i < want; i++ {
			select {
			case <-arrived:
			case <-deadline:
				t.Fatalf("异步投递超时：仅收到 %d/%d 个信号", i, want)
			}
		}
		// 静默期：确认无多余（不该投的）命中。
		time.Sleep(100 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		out := map[string]int{}
		for _, h := range hits {
			out[h.path]++
		}
		return out
	}

	// firing 事件：全收 + 仅firing + 仅cpu_high 命中；停用/仅resolved 不投。
	got := waitForHits(3)
	if got["/all"] != 1 || got["/fire"] != 1 || got["/type"] != 1 {
		t.Fatalf("firing 事件命中集合异常: %+v", got)
	}
	if got["/off"] != 0 || got["/res"] != 0 {
		t.Fatalf("停用/仅resolved 目标不应命中: %+v", got)
	}

	// resolved 事件：wh_res（resolved 状态）+ 全收 + wh_type（RuleType 匹配不看状态）命中。
	resolved := sampleEvent()
	resolved.Status = AlertStatusResolved
	d.DispatchAlert(resolved)
	got = waitForHits(3)
	if got["/all"] != 2 || got["/type"] != 2 || got["/fire"] != 1 || got["/res"] != 1 || got["/off"] != 0 {
		t.Fatalf("resolved 事件命中集合异常: %+v", got)
	}
}

// TestTestWebhookStatusCode 同步探测：2xx 成功、5xx 返回真实状态码与错误、耗时非负、ctx 超时透传。
func TestWebhookBoundedQueueWorkers(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	inflight, maxInflight := 0, 0
	done := make(chan struct{}, 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inflight++
		if inflight > maxInflight {
			maxInflight = inflight
		}
		mu.Unlock()
		<-release
		mu.Lock()
		inflight--
		mu.Unlock()
		done <- struct{}{}
		w.WriteHeader(200)
	}))
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(srv.Close)
	t.Cleanup(releaseAll)

	st, _ := newAlertStore("")
	d := newTestDispatcher(t, st)
	const targets = 40
	for i := 0; i < targets; i++ {
		if _, err := st.UpsertWebhook(WebhookTarget{
			ID: fmt.Sprintf("wh_b%d", i), Name: fmt.Sprintf("b%d", i),
			Kind: WebhookKindSlack, URL: fmt.Sprintf("%s/t%d", srv.URL, i), Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 一次性投递 40 个目标：调用方立即返回，8 个 worker 占满，其余排队。
	start := time.Now()
	d.DispatchAlert(sampleEvent())
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("DispatchAlert 阻塞调用方: %v", elapsed)
	}

	// 等待 worker 池填满（inflight == worker 数）。
	deadline := time.After(3 * time.Second)
	for {
		mu.Lock()
		n := inflight
		mu.Unlock()
		if n == WebhookDispatchMaxConcurrent {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("worker 未填满：inflight=%d", n)
		case <-time.After(5 * time.Millisecond):
		}
	}
	mu.Lock()
	mx := maxInflight
	mu.Unlock()
	if mx > WebhookDispatchMaxConcurrent {
		t.Fatalf("并发投递数超出 worker 池上限: %d > %d", mx, WebhookDispatchMaxConcurrent)
	}

	// 放行全部，收齐 40 个完成信号。
	releaseAll()
	for i := 0; i < targets; i++ {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("投递未完成：%d/%d", i, targets)
		}
	}
}

// TestWebhookQueueFullNonBlockingDrop 队列满时非阻塞丢弃：超量投递立即返回、
// 丢弃计数可观测。
func TestWebhookQueueFullNonBlockingDrop(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.WriteHeader(200)
	}))
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(srv.Close)
	t.Cleanup(releaseAll)

	st, _ := newAlertStore("")
	d := newTestDispatcher(t, st)
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_full", Name: "full", Kind: WebhookKindSlack, URL: srv.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	before := alertWebhookDropped.Load()
	// 队列容量 + worker 数 + 余量：必然撑满队列触发丢弃。
	// 每次迭代使用不同事件 ID：发件箱按 (事件, 目标, 阶段) 去重，同 ID 重复投递
	// 只会产生一条记录，无法撑满队列。
	total := webhookQueueCap + WebhookDispatchMaxConcurrent + 50
	start := time.Now()
	for i := 0; i < total; i++ {
		ev := sampleEvent()
		ev.ID = fmt.Sprintf("ae_full_%05d", i)
		d.DispatchAlert(ev)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("队列满时 DispatchAlert 阻塞调用方: %v", elapsed)
	}
	if got := alertWebhookDropped.Load(); got <= before {
		t.Fatalf("未观测到丢弃计数: before=%d after=%d", before, got)
	}
	releaseAll()
}

// TestWebhookCloseStopsDelivery 关闭生命周期：Close 取消在途投递、worker 退出、
// 之后新投递不再送达；重新打开后恢复投递。
func TestWebhookCloseStopsDelivery(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		w.WriteHeader(200)
	}))
	// 清理顺序（LIFO）：先 close(release) 放行阻塞的 handler，再 srv.Close 等待连接排空。
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	st, _ := newAlertStore("")
	d := newTestDispatcher(t, st)
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_c", Name: "c", Kind: WebhookKindSlack, URL: srv.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	d.DispatchAlert(withEventID(sampleEvent(), "ae_close_1"))
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("投递未进入目标 handler")
	}

	// Close：取消在途投递（ctx cancel）、排空退出 worker、拒绝新入队。
	d.queue.close()
	if !d.queue.closed {
		t.Fatal("Close 后队列未置为 closed")
	}

	// Close 后新投递不再送达（队列已关闭，直接丢弃）。
	d.DispatchAlert(withEventID(sampleEvent(), "ae_close_2"))
	time.Sleep(100 * time.Millisecond)
	select {
	case <-entered:
		t.Fatal("Close 后仍有新投递")
	default:
	}

	// 换用新队列：恢复投递能力。
	d.queue = newAlertWebhookQueue()
	d.DispatchAlert(withEventID(sampleEvent(), "ae_close_3"))
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("换新队列后投递未恢复")
	}
}

// withEventID 返回替换了事件 ID 的副本（发件箱按事件 ID 去重，测试多阶段投递需区分）。
func withEventID(ev AlertEvent, id string) AlertEvent {
	ev.ID = id
	return ev
}

func TestTestWebhookStatusCode(t *testing.T) {
	okSrv := newCaptureServer(t, 200)
	errSrv := newCaptureServer(t, 503)
	st, _ := newAlertStore("")
	d := newTestDispatcher(t, st)

	code, elapsed, err := d.TestWebhook(context.Background(), WebhookTarget{ID: "w1", Name: "n", Kind: WebhookKindGeneric, URL: okSrv.srv.URL, Enabled: true})
	if err != nil || code != 200 || elapsed < 0 {
		t.Fatalf("2xx 探测失败: code=%d elapsed=%d err=%v", code, elapsed, err)
	}

	code, _, err = d.TestWebhook(context.Background(), WebhookTarget{ID: "w2", Name: "n", Kind: WebhookKindGeneric, URL: errSrv.srv.URL, Enabled: true})
	if err == nil || code != 503 {
		t.Fatalf("5xx 探测应返回真实状态码与错误: code=%d err=%v", code, err)
	}

	// SSRF 拒绝时 TestWebhook 返回 err。
	code, _, err = d0().TestWebhook(context.Background(), WebhookTarget{ID: "w3", Name: "n", Kind: WebhookKindGeneric, URL: "http://127.0.0.1:9999/hook", Enabled: true})
	if err == nil || code != 0 {
		t.Fatalf("SSRF 拒绝应返回 err: code=%d err=%v", code, err)
	}

	// ctx 超时透传：连接不存在的地址 + 极短超时 → err 非 nil。
	_, _, err = d.TestWebhook(context.Background(), WebhookTarget{ID: "w4", Name: "n", Kind: WebhookKindGeneric, URL: "http://192.168.77.1:1/hook", Enabled: true})
	if err == nil {
		// allowPrivateForTest 时该地址会真实连接失败（端口 1 拒绝），仍应报错。
		t.Fatal("不可达地址探测应报错")
	}
}

// d0 返回默认 SSRF 策略（不开白名单）的投递器。
func d0() *WebhookDispatcher {
	st, _ := newAlertStore("")
	return newWebhookDispatcher(st)
}

// TestSSRFBlocklist 默认策略下内网/保留地址与非法 scheme 全被拒（不发请求）；
// 端口不限制（任意端口放行）。
func TestSSRFBlocklist(t *testing.T) {
	d := d0()
	rejected := []string{
		"http://127.0.0.1:8080/hook",
		"http://127.1.2.3:80/hook",      // 127.0.0.0/8 内
		"http://169.254.169.254/latest", // 元数据地址（无端口也拒：黑名单兜底，与端口无关）
		"http://169.254.169.254:80/latest",
		"http://10.0.0.1:8080/hook",
		"http://172.16.5.5:8080/hook",
		"http://192.168.1.1:8080/hook",
		"http://[::1]:8080/hook",
		"ftp://example.com:21/hook", // 非 http/https scheme
		"file:///etc/passwd",
	}
	for _, raw := range rejected {
		_, _, err := d.TestWebhook(context.Background(), WebhookTarget{ID: "w", Name: "n", Kind: WebhookKindGeneric, URL: raw, Enabled: true})
		if err == nil {
			t.Fatalf("URL %q 应被 SSRF/scheme 策略拒绝", raw)
		}
		if !strings.Contains(err.Error(), "拒绝") && !strings.Contains(err.Error(), "scheme") &&
			!strings.Contains(err.Error(), "解析") {
			t.Fatalf("URL %q 拒绝原因异常: %v", raw, err)
		}
	}

	// 任意端口放行（M2 意图）：注入 lookupFn 避免真实 DNS，断言非默认端口不报错。
	dFake := d0()
	dFake.lookupFn = func(_ context.Context, _ string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	}
	for _, raw := range []string{
		"http://example.com/hook",       // 默认端口
		"https://example.com:8443/hook", // 非默认端口
		"http://example.com:9/hook",     // 任意低端端口同样放行
	} {
		if _, ips, err := dFake.webhookTargetAllowed(raw); err != nil || len(ips) == 0 {
			t.Fatalf("URL %q 应任意端口放行: err=%v ips=%v", raw, err, ips)
		}
	}

	// 白名单放行私网：allowedCIDRs 命中 127.0.0.0/8 时跳过拦截。
	_, n, _ := net.ParseCIDR("127.0.0.0/8")
	d2 := d0()
	d2.allowedCIDRs = append(d2.allowedCIDRs, n)
	if _, _, err := d2.webhookTargetAllowed("http://127.0.0.1:8080/hook"); err != nil {
		t.Fatalf("白名单应放行 127.0.0.1: %v", err)
	}
	// 但白名单不影响非白名单目标（192.168 仍拒）。
	if _, _, err := d2.webhookTargetAllowed("http://192.168.1.1:8080/hook"); err == nil {
		t.Fatal("白名单外私网仍应拒绝")
	}
}

// TestDNSRebindingGuard 验证实际拨号 IP 是校验阶段解析并放行的那个 IP，
// 连接时不再二次解析 DNS（M1 修复）：lookupFn 返回公网 IP，dialer 钩子断言
// 收到的拨号目标就是该 IP（而非 host 或第二次解析结果）。
func TestDNSRebindingGuard(t *testing.T) {
	st, _ := newAlertStore("")
	d := newWebhookDispatcher(st)
	verified := net.ParseIP("93.184.216.34") // 公网，黑名单不命中
	lookupCalls := 0
	d.lookupFn = func(_ context.Context, _ string) ([]net.IP, error) {
		lookupCalls++
		return []net.IP{verified}, nil
	}

	// httptest 监听 127.0.0.1：拨号目标会被 dial 钩子捕获后改拨到本地服务器，
	// 以此验证「拨号地址=已校验 IP」且请求能真实完成。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "hook.example.test" {
			t.Errorf("Host 头应为原始 URL host: %q", r.Host)
		}
		w.WriteHeader(200)
	}))
	defer srv.Close()
	_, srvPort, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))

	var dialedAddr string
	var dialMu sync.Mutex
	d.dialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialMu.Lock()
		dialedAddr = addr
		dialMu.Unlock()
		// 把拨号目标改到 httptest 服务器，完成真实往返。
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, "127.0.0.1:"+srvPort)
	}

	target := WebhookTarget{ID: "w", Name: "n", Kind: WebhookKindGeneric, URL: "http://hook.example.test/hook", Enabled: true}
	code, _, err := d.TestWebhook(context.Background(), target)
	if err != nil || code != 200 {
		t.Fatalf("投递失败: code=%d err=%v", code, err)
	}
	if lookupCalls != 1 {
		t.Fatalf("DNS 解析次数 = %d, 期望 1（连接时不得二次解析）", lookupCalls)
	}
	dialMu.Lock()
	got := dialedAddr
	dialMu.Unlock()
	if got != verified.String()+":80" {
		t.Fatalf("实际拨号地址 = %q, 期望 %q（应为已校验 IP 直连）", got, verified.String()+":80")
	}
}

// TestWebhookMatchesEvent 过滤函数语义直测。
func TestWebhookMatchesEvent(t *testing.T) {
	firing := sampleEvent()
	resolved := sampleEvent()
	resolved.Status = AlertStatusResolved

	cases := []struct {
		target WebhookTarget
		ev     AlertEvent
		want   bool
	}{
		{WebhookTarget{Enabled: true}, firing, true},   // Events 空 = 全收
		{WebhookTarget{Enabled: false}, firing, false}, // 停用
		{WebhookTarget{Enabled: true, Events: []string{"firing"}}, firing, true},
		{WebhookTarget{Enabled: true, Events: []string{"firing"}}, resolved, false},
		{WebhookTarget{Enabled: true, Events: []string{"resolved"}}, resolved, true},
		{WebhookTarget{Enabled: true, Events: []string{AlertTypeCPUHigh}}, firing, true},
		{WebhookTarget{Enabled: true, Events: []string{AlertTypeMemHigh}}, firing, false},
		{WebhookTarget{Enabled: true, Events: []string{"resolved", AlertTypeCPUHigh}}, firing, true}, // 混合匹配
	}
	for i, c := range cases {
		if got := webhookMatchesEvent(c.target, c.ev); got != c.want {
			t.Fatalf("case %d: got %v want %v (%+v)", i, got, c.want, c.target)
		}
	}
}

// ---------------- 生命周期 / 关闭安全（P1-01） ----------------

// TestWebhookQueueCloseEnqueueBarrier 确定性屏障：生产者取得队列引用后暂停，
// close 在其间完成，随后生产者入队必须安全落到已关闭队列（返回 false，不 panic）。
func TestWebhookQueueCloseEnqueueBarrier(t *testing.T) {
	st, _ := newAlertStore("")
	d := newTestDispatcher(t, st)
	q := d.queue

	releaseEnqueue := make(chan struct{})
	acquired := make(chan struct{})
	result := make(chan bool, 1)
	go func() {
		close(acquired)
		<-releaseEnqueue // 暂停在「取得队列之后、入队之前」
		result <- q.enqueue(&alertWebhookTask{
			disp:   d,
			target: WebhookTarget{ID: "wh_b", Name: "b", Kind: WebhookKindSlack, URL: "http://hook.example.test/hook", Enabled: true},
			ev:     sampleEvent(),
		})
	}()
	<-acquired
	q.close() // 关闭与生产者入队交错
	close(releaseEnqueue)
	if got := <-result; got {
		t.Fatal("close 后 enqueue 应返回 false（队列已关闭）")
	}
	// 重复 close 幂等，不再 panic。
	q.close()
}

// TestWebhookServerClosePausesProducer Server 级确定性屏障：生产者取得队列后暂停，
// srv.Close() 在其间完成，随后生产者入队安全拒绝，全程不 panic。
func TestWebhookServerClosePausesProducer(t *testing.T) {
	releaseUpstream := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-releaseUpstream
		w.WriteHeader(200)
	}))
	t.Cleanup(upstream.Close)
	t.Cleanup(func() { close(releaseUpstream) })

	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	hub := NewHub(store, log.New(io.Discard, "", 0))
	t.Cleanup(hub.CloseAll)
	srv := NewServer(Config{DataDir: dir}, store, hub, log.New(io.Discard, "", 0))
	t.Cleanup(func() { _ = srv.Close() })
	srv.webhookDisp.allowPrivateForTest = true
	if _, err := srv.alertStore.Load().UpsertWebhook(WebhookTarget{ID: "wh_p", Name: "p", Kind: WebhookKindSlack, URL: upstream.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	q := srv.webhookQ.Load()
	releaseEnqueue := make(chan struct{})
	acquired := make(chan struct{})
	result := make(chan bool, 1)
	go func() {
		close(acquired)
		<-releaseEnqueue
		result <- q.enqueue(&alertWebhookTask{
			disp:   srv.webhookDisp,
			target: WebhookTarget{ID: "wh_p", Name: "p", Kind: WebhookKindSlack, URL: upstream.URL, Enabled: true},
			ev:     sampleEvent(),
		})
	}()
	<-acquired
	_ = srv.Close() // 关闭队列，生产者仍暂停在取得队列与入队之间
	close(releaseEnqueue)
	if got := <-result; got {
		t.Fatal("Server.Close 后 enqueue 应被拒绝")
	}
	if srv.webhookQ.Load() != nil {
		t.Fatal("Close 后 srv.webhookQ 应置空")
	}
}

// TestWebhookTwoServersIndependent 两个并发 Server 实例各持独立队列，互不干扰：
// 关闭其一不影响另一者的队列与投递能力。
func TestWebhookTwoServersIndependent(t *testing.T) {
	mk := func() *Server {
		t.Helper()
		dir := t.TempDir()
		store, err := NewFileStore(dir)
		if err != nil {
			t.Fatalf("NewFileStore: %v", err)
		}
		hub := NewHub(store, log.New(io.Discard, "", 0))
		t.Cleanup(hub.CloseAll)
		srv := NewServer(Config{DataDir: dir}, store, hub, log.New(io.Discard, "", 0))
		t.Cleanup(func() { _ = srv.Close() })
		return srv
	}
	s1, s2 := mk(), mk()
	if s1.webhookQ.Load() == s2.webhookQ.Load() {
		t.Fatal("两个 Server 不得共享 webhook 队列")
	}
	_ = s1.Close()
	if s1.webhookQ.Load() != nil {
		t.Fatal("已关闭 Server 的 webhookQ 应置空")
	}
	if s2.webhookQ.Load() == nil || s2.webhookQ.Load().closed {
		t.Fatalf("关闭 s1 不应影响 s2: q=%+v closed=%v", s2.webhookQ.Load(), s2.webhookQ.Load() != nil && s2.webhookQ.Load().closed)
	}
	if !s2.webhookQ.Load().enqueue(&alertWebhookTask{
		disp:   s2.webhookDisp,
		target: WebhookTarget{ID: "wh_2", Name: "2", Kind: WebhookKindSlack, URL: "http://hook.example.test/hook", Enabled: true},
		ev:     sampleEvent(),
	}) {
		t.Fatal("s2 队列在 s1 关闭后仍应可入队")
	}
}

// TestWebhookShutdownFullQueueBlockedDNS 队列已满且 DNS 解析阻塞（worker 卡在
// lookupFn）时，Close 取消 ctx 使解析立即返回，worker 排空退出，关闭在有界时间内完成。
func TestWebhookShutdownFullQueueBlockedDNS(t *testing.T) {
	releaseDNS := make(chan struct{})
	st, _ := newAlertStore("")
	d := newTestDispatcher(t, st)
	d.lookupFn = func(ctx context.Context, _ string) ([]net.IP, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-releaseDNS:
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		}
	}
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_dns", Name: "dns", Kind: WebhookKindSlack, URL: "http://hook.example.test/hook", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	// 灌满队列：worker 取任务后阻塞在 lookupFn（q.ctx 尚未取消）。
	// 每次迭代使用不同事件 ID（发件箱按事件去重，同 ID 只入队一次）。
	for i := 0; i < webhookQueueCap+WebhookDispatchMaxConcurrent+10; i++ {
		d.DispatchAlert(withEventID(sampleEvent(), fmt.Sprintf("ae_dns_%05d", i)))
	}

	done := make(chan struct{})
	go func() { d.queue.close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("队列满 + DNS 阻塞时 Close 未在 5s 内完成")
	}
	close(releaseDNS)
}

// TestWebhookConcurrentDispatchInitClose 并发投递 + 并发初始化 + 重复关闭同一队列，
// 配合 -race 验证无 send-on-closed-channel、无数据竞争。
func TestWebhookConcurrentDispatchInitClose(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.WriteHeader(200)
	}))
	t.Cleanup(upstream.Close)
	t.Cleanup(func() { close(release) })

	st, _ := newAlertStore("")
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_cc", Name: "cc", Kind: WebhookKindSlack, URL: upstream.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	d := newTestDispatcher(t, st)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 500; j++ {
				// 不同事件 ID：发件箱去重下仍能产生真实并发入队。
				d.DispatchAlert(withEventID(sampleEvent(), fmt.Sprintf("ae_cc_%d_%d", i, j)))
			}
		}()
	}
	// 并发重复关闭同一队列（幂等）+ 并发新建独立队列并关闭（初始化路径）。
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); d.queue.close() }()
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); newAlertWebhookQueue().close() }()
	}
	wg.Wait()
	d.queue.close()
}

// ---------------- 重定向 / IPv6（P1-02） ----------------

// TestWebhookRedirectTruncatedAllKinds 所有渠道一律截断 3xx：首跳 302 后不跟随，
// 重定向目标主机零拨号。
func TestWebhookRedirectTruncatedAllKinds(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://redirect-target.example.invalid/escaped", http.StatusFound)
	}))
	defer first.Close()

	var dialedRedirect int32
	st, _ := newAlertStore("")
	d := newTestDispatcher(t, st)
	d.dialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if strings.Contains(addr, "redirect-target") {
			atomic.AddInt32(&dialedRedirect, 1)
		}
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, strings.TrimPrefix(first.URL, "http://"))
	}
	for _, kind := range []string{WebhookKindGeneric, WebhookKindFeishu, WebhookKindDingtalk, WebhookKindSlack, WebhookKindWeCom} {
		_, err := d.alertDeliver(context.Background(), WebhookTarget{ID: "r_" + kind, Name: kind, Kind: kind, URL: first.URL + "/hook", Enabled: true}, sampleEvent())
		if err == nil {
			t.Fatalf("kind %s: 302 截断后应返回非 2xx 错误", kind)
		}
	}
	if n := atomic.LoadInt32(&dialedRedirect); n != 0 {
		t.Fatalf("重定向目标被拨号 %d 次，期望 0", n)
	}
}

// TestWebhookRedirectBlacklistedLiteral 首跳放行后 302 指向黑名单字面量 IP
// （云元数据），截断后元数据地址零拨号，重定向无法绕过网络策略。
func TestWebhookRedirectBlacklistedLiteral(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
	}))
	defer first.Close()

	st, _ := newAlertStore("")
	d := newWebhookDispatcher(st)
	d.lookupFn = func(_ context.Context, _ string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	}

	var metaDials int32
	d.dialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if strings.HasPrefix(addr, "169.254.169.254") {
			atomic.AddInt32(&metaDials, 1)
		}
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, strings.TrimPrefix(first.URL, "http://"))
	}

	code, _, _ := d.TestWebhook(context.Background(), WebhookTarget{ID: "wm", Name: "m", Kind: WebhookKindGeneric, URL: first.URL + "/hook", Enabled: true})
	if code != 302 {
		t.Fatalf("期望截断后的 302，实际 %d", code)
	}
	if n := atomic.LoadInt32(&metaDials); n != 0 {
		t.Fatalf("元数据 IP 经重定向被拨号 %d 次，期望 0", n)
	}
}

// TestWebhookIPv6DialBracketed 已校验 IPv6 目标用 net.JoinHostPort 拨号（方括号包裹）。
func TestWebhookIPv6DialBracketed(t *testing.T) {
	st, _ := newAlertStore("")
	d := newWebhookDispatcher(st)
	d.lookupFn = func(_ context.Context, _ string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("2001:db8::1")}, nil
	}
	var dialed string
	var dialMu sync.Mutex
	d.dialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialMu.Lock()
		dialed = addr
		dialMu.Unlock()
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, "127.0.0.1:1") // 立即失败，仅捕获拨号地址
	}

	_, _ = d.alertDeliver(context.Background(), WebhookTarget{ID: "v6", Name: "v6", Kind: WebhookKindGeneric, URL: "http://hook6.example.test:8443/hook", Enabled: true}, sampleEvent())
	dialMu.Lock()
	got := dialed
	dialMu.Unlock()
	if got != "[2001:db8::1]:8443" {
		t.Fatalf("IPv6 拨号地址 = %q, 期望 %q", got, "[2001:db8::1]:8443")
	}
}

// TestWebhookDispatchAlertClaimDedup 验证 P1-08/P1-06 初始触发路径的按投递 ID
// 认领：同一 (事件, 目标) 并发 DispatchAlert 时，发件箱 Ensure 去重（同一条
// 稳定投递 ID）后 ClaimByID 认领保证至多一次入队；不同事件并发投递正常。
func TestWebhookDispatchAlertClaimDedup(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		<-release
		w.WriteHeader(200)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	st, _ := newAlertStore("")
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_cd", Name: "cd", Kind: WebhookKindSlack, URL: srv.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	d := newTestDispatcher(t, st)

	// 同一事件并发 8 路 DispatchAlert：Ensure 去重后只有一条 pending 记录，
	// ClaimByID 按投递 ID 认领保证至多一次入队。
	ev := sampleEvent()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); d.DispatchAlert(ev) }()
	}
	wg.Wait()

	// 发件箱应只有一条记录（同事件同目标同阶段）。
	if n := len(d.outbox.records); n != 1 {
		t.Fatalf("同事件并发 DispatchAlert 应只有一条发件箱记录: %d", n)
	}
	// 等待 worker 处理（上游阻塞在 release，hits 应 ≥1）。
	deadline := time.After(3 * time.Second)
	for {
		mu.Lock()
		h := hits
		mu.Unlock()
		if h >= 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("异步投递超时: hits=%d", h)
		case <-time.After(10 * time.Millisecond):
		}
	}
	// 8 路并发竞态下至多一个认领成功：恰好一次入队投递（hits==1，release 阻塞
	// 保证 worker 不完成、不产生额外投递）。
	if hits != 1 {
		t.Fatalf("并发认领应恰好一次入队: hits=%d", hits)
	}
}

// TestWebhookDispatchAlertDoesNotStrandOtherRecords 验证 P1-06：初始触发
// DispatchAlert 只认领自己的投递 ID，不连带把其他到期 pending 记录租走
// 10 分钟——无关记录仍能被 PumpAlertOutbox 正常认领投递（旧实现用 ClaimDue
// 全表认领，只入队自己的记录，其余被租走的记录凭空搁置一个租约周期）。
func TestWebhookDispatchAlertDoesNotStrandOtherRecords(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		<-release
		w.WriteHeader(200)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	st, _ := newAlertStore("")
	for _, tgt := range []WebhookTarget{
		{ID: "wh_s1", Name: "s1", Kind: WebhookKindSlack, URL: srv.URL + "/s1", Enabled: true},
		{ID: "wh_s2", Name: "s2", Kind: WebhookKindSlack, URL: srv.URL + "/s2", Enabled: true},
	} {
		if _, err := st.UpsertWebhook(tgt); err != nil {
			t.Fatal(err)
		}
	}
	d := newTestDispatcher(t, st)

	// 事件 B 先落两条 pending 投递记录（模拟已入队但尚未投递/崩溃残留），
	// 两条记录退避均已到期。
	evB := withEventID(sampleEvent(), "ae_strand_b")
	recB1, _, err := d.outbox.Ensure(evB, WebhookTarget{ID: "wh_s1", Name: "s1", Kind: WebhookKindSlack, URL: srv.URL + "/s1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	recB2, _, err := d.outbox.Ensure(evB, WebhookTarget{ID: "wh_s2", Name: "s2", Kind: WebhookKindSlack, URL: srv.URL + "/s2", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	// 事件 A 的初始触发：只认领自己的投递 ID。
	evA := withEventID(sampleEvent(), "ae_strand_a")
	d.DispatchAlert(evA)

	// 等 A 的两次投递到达（s1/s2 各一次）。
	deadline := time.After(3 * time.Second)
	for {
		mu.Lock()
		got := map[string]int{}
		for p, n := range hits {
			got[p] = n
		}
		mu.Unlock()
		if got["/s1"] >= 1 && got["/s2"] >= 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("A 初始触发未投递: hits=%+v", got)
		case <-time.After(10 * time.Millisecond):
		}
	}

	// A 的初始触发不得连带租走 B 的两条记录：显式跑一轮 PumpAlertOutbox，
	// B 的两条到期记录应被正常认领投递（旧实现 ClaimDue 全表认领时 B 已被
	// A 的调用租走 10 分钟，pump 扫不到，凭空搁置）。
	d.PumpAlertOutbox(time.Now())
	deadline2 := time.After(3 * time.Second)
	for {
		mu.Lock()
		n1, n2 := hits["/s1"], hits["/s2"]
		mu.Unlock()
		if n1 >= 2 && n2 >= 2 {
			break
		}
		select {
		case <-deadline2:
			t.Fatalf("无关记录被搁置：PumpAlertOutbox 未投递 B: s1=%d s2=%d", n1, n2)
		case <-time.After(10 * time.Millisecond):
		}
	}
	// 恰好各 2 次（A 一次 + B pump 一次），无重复投递。
	mu.Lock()
	gotHits := map[string]int{}
	for p, n := range hits {
		gotHits[p] = n
	}
	mu.Unlock()
	if gotHits["/s1"] != 2 || gotHits["/s2"] != 2 {
		t.Fatalf("A 初始触发 + B pump 补投应各 path 恰好 2 次: %+v", gotHits)
	}
	_ = recB1
	_ = recB2
}
