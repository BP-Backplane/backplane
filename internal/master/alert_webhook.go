package master

// 告警中心 Webhook 投递器：4 渠道（generic/feishu/dingtalk/slack）HTTP 投递、
// SSRF 防护、异步并发投递与同步探测（TestWebhook）。
//
// 设计要点：
//   - 投递前解析 URL host 的 DNS（net.Resolver.LookupIPAddr，IPv4+IPv6，ctx 感知），
//     任一解析结果命中回环/link-local/私网段即拒绝（默认策略）；
//     allowPrivateForTest 白名单跳过私网拦截，仅供 httptest 单测真实 HTTP 往返使用，
//     仍拒绝非 http/https scheme；
//   - 防 DNS rebinding：校验阶段解析出的已放行 IP 列表直接注入 doRequest 的
//     自定义 Transport.DialContext 闭包，连接时直连已校验 IP 不再二次解析，
//     消除「校验时解析」与「连接时解析」之间的 TOCTOU 窗口（M1 修复）；
//     所有渠道一律禁用重定向（CheckRedirect 截断 3xx），杜绝重定向目标绕过
//     SSRF 校验/直连策略；字面量 IP 直连回退已收紧为仅在校验通过的 IP 集合内拨号；
//   - 失败重试：投递记录落持久化通知发件箱（alert_notification_outbox.go），
//     失败 attempts+1 并按指数退避等待，重试由 AlertEvaluator tick 经
//     PumpAlertOutbox 驱动，重试耗尽置 failed 终态；
//   - DispatchAlert 异步：Server 独占的有界队列（webhookQueueCap）+ 固定 worker 池
//     （WebhookDispatchMaxConcurrent）；队列满时非阻塞丢弃并打印丢弃告警，
//     调用方绝不阻塞、绝不无限堆 goroutine；队列由 Server.Close 关闭，
//     关闭后新投递直接丢弃，关闭与入队经同一把锁同步，杜绝向已关闭 channel 发送；
//   - TestWebhook 同步投递一次探测，4xx/5xx 也返回实际 status_code 并附错误。

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// SSRF 黑名单网段：回环、IPv6 回环、link-local（含云元数据 169.254.169.254）、
// 三段 RFC1918 私网、IPv6 ULA 私网。任一 DNS 解析结果命中即拒绝投递。
var alertSSRFCidrBlocklist = []string{
	"127.0.0.0/8",    // IPv4 回环
	"::1/128",        // IPv6 回环
	"169.254.0.0/16", // IPv4 link-local（含元数据 169.254.169.254）
	"fe80::/10",      // IPv6 link-local
	"10.0.0.0/8",     // 私网 A
	"172.16.0.0/12",  // 私网 B
	"192.168.0.0/16", // 私网 C
	"fc00::/7",       // IPv6 ULA 私网
}

var alertSSRFBlockedNets = mustParseAlertCIDRs(alertSSRFCidrBlocklist)

// mustParseAlertCIDRs 解析黑名单 CIDR 列表；包级初始化失败属编译期缺陷，直接 panic。
func mustParseAlertCIDRs(list []string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(list))
	for _, c := range list {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic("invalid SSRF blocklist CIDR " + c + ": " + err.Error())
		}
		out = append(out, n)
	}
	return out
}

// alertIPBlocked 判断 IP 是否命中黑名单网段；IPv4-mapped IPv6 统一转换后再匹配。
func alertIPBlocked(ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	for _, n := range alertSSRFBlockedNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// alertBlockedIP 返回 ips 中首个命中黑名单的 IP 描述；全部放行返回空串。
func alertBlockedIP(ips []net.IP) string {
	for _, ip := range ips {
		if alertIPBlocked(ip) {
			return ip.String()
		}
	}
	return ""
}

// WebhookDispatchMaxConcurrent 异步投递的有界并发上限（worker 池固定 worker 数）。
const WebhookDispatchMaxConcurrent = 8

// webhookQueueCap 有界投递队列容量：worker 全部阻塞时最多积压这么多待投递任务，
// 超出即非阻塞丢弃（告警场景宁可丢投递也不无限堆 goroutine/内存）。
const webhookQueueCap = 1024

// alertWebhookQueue Server 独占的有界投递队列 + 固定 worker 池。
// mu 同步 admission 与 closure：enqueue 持锁检查 closed 后非阻塞发送，
// close 在同一把锁内置位 closed 后才取消在途投递、关闭 channel 并等待 worker 退出，
// 杜绝「向已关闭 channel 发送」与「关闭后仍创建 worker」。
type alertWebhookQueue struct {
	mu     sync.Mutex
	closed bool
	tasks  chan *alertWebhookTask // 有界任务队列
	ctx    context.Context        // 取消信号：Close 时取消，in-flight HTTP 投递立即失败
	cancel context.CancelFunc
	wg     sync.WaitGroup // 跟踪全部 worker，Close 时等待退出
}

// alertWebhookTask 一次待投递：目标 + 事件 + 投递器（闭包携带，worker 直接复用）。
// deliveryID 非空时 worker 投递结果写回通知发件箱（delivered/failed + 退避重试）。
type alertWebhookTask struct {
	disp       *WebhookDispatcher
	target     WebhookTarget
	ev         AlertEvent
	deliveryID string
}

// newAlertWebhookQueue 构造队列并启动固定 worker 池；归单个 Server 独占，
// 不得跨 Server 共享（避免多实例互相取消/泄漏 worker）。
func newAlertWebhookQueue() *alertWebhookQueue {
	ctx, cancel := context.WithCancel(context.Background())
	q := &alertWebhookQueue{tasks: make(chan *alertWebhookTask, webhookQueueCap), ctx: ctx, cancel: cancel}
	for i := 0; i < WebhookDispatchMaxConcurrent; i++ {
		q.wg.Add(1)
		go q.run()
	}
	return q
}

// run 是单个 worker 主循环：从队列取任务逐次投递，队列关闭后退出（剩余积压直接丢弃）。
// 携带 deliveryID 的任务投递完成后把结果写回通知发件箱（成功 delivered；失败
// attempts+1 并按退避等待下次重试，重试由 evaluator tick 经 PumpAlertOutbox 驱动）。
func (q *alertWebhookQueue) run() {
	defer q.wg.Done()
	for task := range q.tasks {
		if q.ctx.Err() != nil {
			break // 关闭已取消：剩余积压不再投递
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					fmt.Printf("alert webhook panic: target=%s event=%s: %v\n", task.target.ID, task.ev.ID, r)
				}
			}()
			code, err := task.disp.alertDeliver(q.ctx, task.target, task.ev)
			if task.deliveryID != "" && task.disp.outbox != nil {
				if err != nil {
					task.disp.outbox.MarkFailed(task.deliveryID, err.Error())
				} else {
					task.disp.outbox.MarkDelivered(task.deliveryID)
				}
			}
			if err != nil {
				fmt.Printf("alert webhook dispatch failed: target=%s(%s) event=%s status=%d: %v\n", task.target.ID, task.target.Name, task.ev.ID, code, err)
			}
		}()
	}
}

// enqueue 非阻塞 admission：队列满或已关闭直接丢弃（返回 false），调用方绝不阻塞。
// 与 close 共用同一把锁，保证关闭后不再有任何发送。
func (q *alertWebhookQueue) enqueue(task *alertWebhookTask) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	select {
	case q.tasks <- task:
		return true
	default:
		return false
	}
}

// close 取消全部在途投递、排空队列并退出全部 worker；幂等。供 Server.Close 接线。
func (q *alertWebhookQueue) close() {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	q.mu.Unlock()
	q.cancel()
	close(q.tasks)
	q.wg.Wait()
}

// alertWebhookDropped 累计因队列满被丢弃的投递任务数（可观测指标，单测断言用）。
var alertWebhookDropped atomic.Int64

// WebhookDispatcher 负责把 AlertEvent 投递到已配置的 Webhook 目标。
type WebhookDispatcher struct {
	store  *AlertStore
	client *http.Client
	smtp   AlertSMTPConfig

	// allowPrivateForTest 为 true 时跳过私网/回环/link-local 拦截（仍拒非 http/https），
	// 仅供单测用 httptest.Server（127.0.0.1 回环地址）做真实 HTTP 往返；生产构造恒为 false。
	allowPrivateForTest bool
	// allowedCIDRs 额外的放行网段白名单（预留扩展点，默认空）；命中白名单同样跳过私网拦截。
	allowedCIDRs []*net.IPNet
	// nowFn 时间注入点（钉钉/飞书签名需要毫秒时间戳）；默认 time.Now。
	nowFn func() time.Time
	// lookupFn DNS 解析注入点（单测 mock DNS 用）；默认 net.Resolver.LookupIPAddr（ctx 感知）。
	lookupFn func(ctx context.Context, host string) ([]net.IP, error)
	// dialFn TCP 拨号注入点（单测断言实际拨号 IP 用）；默认 net.Dialer.DialContext。
	dialFn func(ctx context.Context, network, addr string) (net.Conn, error)
	// queue 本投递器独占的有界投递队列（构造时启动 worker，Server.Close 关闭）。
	queue *alertWebhookQueue
	// outbox 持久化通知发件箱：每个 (事件, 目标, 阶段) 一条投递记录，承载稳定
	// 投递 ID、有界重试退避与可观测投递状态；构造时按 AlertStore 数据目录初始化，
	// 重试扫描由 AlertEvaluator tick 经 PumpAlertOutbox 驱动。
	outbox *AlertNotificationOutbox
}

// alertWebhookSignatureHeaderKey 把 generic 渠道签名密钥从渲染中间态传递到
// 投递阶段的临时 header key（仅包内使用，发出前必须删除，绝不外泄到请求头）。
const alertWebhookSignatureHeaderKey = "X-Backplane-Signature-key"

// newWebhookDispatcher 构造投递器：5s HTTP 超时、默认 SSRF 黑名单策略、异步投递走独占有界队列 + 固定 worker 池，
// 并按 AlertStore 数据目录初始化持久化通知发件箱（纯内存 store 时发件箱同为纯内存模式）。
func newWebhookDispatcher(store *AlertStore) *WebhookDispatcher {
	d := &WebhookDispatcher{
		store:  store,
		client: &http.Client{Timeout: 5 * time.Second},
		nowFn:  time.Now,
		lookupFn: func(ctx context.Context, host string) ([]net.IP, error) {
			var r net.Resolver
			addrs, err := r.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			ips := make([]net.IP, 0, len(addrs))
			for _, a := range addrs {
				ips = append(ips, a.IP)
			}
			return ips, nil
		},
		queue: newAlertWebhookQueue(),
	}
	if store != nil {
		dataDir := ""
		if store.historyPath != "" {
			dataDir = filepath.Dir(store.historyPath)
		}
		d.outbox = newAlertNotificationOutbox(dataDir, store)
	}
	return d
}

// webhookTargetAllowed 校验目标 URL（无 ctx 场景，等价于 context.Background()）。
func (d *WebhookDispatcher) webhookTargetAllowed(rawURL string) (*url.URL, []net.IP, error) {
	return d.webhookTargetAllowedCtx(context.Background(), rawURL)
}

// webhookTargetAllowedCtx 校验目标 URL：scheme 必须 http/https；默认拒绝解析结果命中
// SSRF 黑名单的目标（allowPrivateForTest 或命中 allowedCIDRs 白名单时跳过）。
// 返回可投递的 *url.URL、已通过黑名单校验的解析 IP 列表（供 dialer 直连防
// DNS rebinding）或错误。DNS 解析使用 ctx 感知的 LookupIPAddr，可被取消。
// 注：不限制端口——任意端口放行（SSRF 黑名单已兜底内网/保留地址，
// 端口白名单无安全增益且妨碍合法自建端口 webhook）。
func (d *WebhookDispatcher) webhookTargetAllowedCtx(ctx context.Context, rawURL string) (*url.URL, []net.IP, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil, fmt.Errorf("Webhook URL 解析失败: %w", err) //nolint:staticcheck // ST1005: 以专有名词 Webhook 开头
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, nil, fmt.Errorf("Webhook URL scheme %q 仅支持 http/https", u.Scheme) //nolint:staticcheck // ST1005: 以专有名词 Webhook 开头
	}
	if u.Hostname() == "" {
		return nil, nil, fmt.Errorf("Webhook URL 缺少主机名") //nolint:staticcheck // ST1005: 以专有名词 Webhook 开头
	}
	ips, err := d.lookupFn(ctx, u.Hostname())
	if err != nil {
		return nil, nil, err
	}
	// allowPrivateForTest 全跳过黑名单；否则命中 allowedCIDRs 白名单也跳过。
	if !d.allowPrivateForTest && !d.ipsInAllowedCIDRs(ips) {
		if blocked := alertBlockedIP(ips); blocked != "" {
			return nil, nil, fmt.Errorf("Webhook URL 目标 %s 命中内网/保留地址（%s），拒绝投递", u.Hostname(), blocked) //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
		}
	}
	return u, ips, nil
}

// ipsInAllowedCIDRs 判断任一解析 IP 落在白名单网段内（与主路径对称：任一命中即放行）。
func (d *WebhookDispatcher) ipsInAllowedCIDRs(ips []net.IP) bool {
	for _, ip := range ips {
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		for _, n := range d.allowedCIDRs {
			if n.Contains(ip) {
				return true
			}
		}
	}
	return false
}

// hostInAllowedCIDRs 已废弃：白名单判定改为 ipsInAllowedCIDRs（对全部 DNS
// 结果任一命中即放行，与主路径对称），避免只看首个解析结果的不对称行为。

// alertDeliverPort 已删除：端口校验意图定为「不限制端口」。
// 理由：SSRF 黑名单已兜底内网/保留地址，端口白名单（80/443）无额外安全增益，
// 且妨碍合法自建端口 webhook（如内网穿透、非标准端口接收器）；历史实现的
// webhookURLHasPort 在 scheme 校验通过后恒为 true，属死代码，一并移除。

// ---------------- 渲染与签名 ----------------

// alertHmacSHA256Hex 计算 HMAC-SHA256(key, msg) 的小写 hex 摘要（generic 渠道签名）。
func alertHmacSHA256Hex(key string, msg []byte) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(msg)
	return hex.EncodeToString(mac.Sum(nil))
}

// alertFeishuSign 按飞书自定义机器人规范计算签名：
// sign = base64(HMAC-SHA256(key = timestamp+"\n"+signingSecret, msg = ""))。
// 注：Golang 官方 SDK 与飞书开放平台文档的实现均为「密钥含换行、消息为空」这一组合
// （Python 官方示例即 hmac.new((timestamp + "\n" + secret).encode(), msg=b”, digestmod=sha256)），
// 此处以该实现为准；若目标机器人校验不过可对照平台文档调整。
func alertFeishuSign(timestamp string, signingSecret string) string {
	mac := hmac.New(sha256.New, []byte(timestamp+"\n"+signingSecret))
	mac.Write(nil)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// alertDingtalkSign 按钉钉加签规范计算签名：
// sign = urlEncode(base64(HMAC-SHA256(key = signingSecret, msg = timestamp毫秒 + "\n" + signingSecret)))。
func alertDingtalkSign(timestampMS int64, signingSecret string) string {
	msg := strconv.FormatInt(timestampMS, 10) + "\n" + signingSecret
	mac := hmac.New(sha256.New, []byte(signingSecret))
	mac.Write([]byte(msg))
	return url.QueryEscape(base64.StdEncoding.EncodeToString(mac.Sum(nil)))
}

// webhookMessage 是各渠道渲染前的中间结构（统一由 AlertEvent 派生）。
type webhookMessage struct {
	Title    string
	Text     string
	Payload  any    // 渠道特定请求体（JSON POST）
	extraURL string // 需要拼接 query 的渠道（钉钉加签 timestamp&sign）
	headers  map[string]string
}

// alertSeverityLabel 严重级别中文标签。
func alertSeverityLabel(sev string) string {
	switch sev {
	case SeverityInfo:
		return "提示"
	case SeverityWarning:
		return "警告"
	case SeverityCritical:
		return "严重"
	default:
		return sev
	}
}

// renderWebhookMessage 把 AlertEvent 渲染为渠道特定请求体（d.nowFn 用于签名时间戳）。
func (d *WebhookDispatcher) renderWebhookMessage(ev AlertEvent, target WebhookTarget) webhookMessage {
	statusText := "告警触发"
	if ev.Status == AlertStatusResolved {
		statusText = "告警恢复"
	}
	title := fmt.Sprintf("[%s] %s", alertSeverityLabel(ev.Severity), statusText)
	text := fmt.Sprintf("%s\n主机: %s\n规则: %s\n详情: %s\n触发时间: %s",
		ev.Title, ev.Hostname, ev.RuleID, ev.Detail,
		time.Unix(ev.TriggeredAtUnix, 0).Format("2006-01-02 15:04:05"))
	if ev.ResolvedAtUnix != nil {
		text += fmt.Sprintf("\n恢复时间: %s", time.Unix(*ev.ResolvedAtUnix, 0).Format("2006-01-02 15:04:05"))
	}

	base := webhookMessage{Title: title, Text: text}
	switch target.Kind {
	case WebhookKindGeneric:
		m := base
		m.Payload = map[string]any{"event": ev, "target_name": target.Name}
		if target.Secret != "" {
			// 签名需基于序列化后 body 字节计算（必须与实际 POST 字节一致），
			// 这里仅传递密钥，由 alertDeliver 序列化后统一计算 X-Backplane-Signature。
			m.headers = map[string]string{alertWebhookSignatureHeaderKey: target.Secret}
		}
		return m
	case WebhookKindFeishu:
		m := base
		content := map[string]any{"text": text}
		if target.SigningSecret != "" {
			ts := strconv.FormatInt(d.nowFn().Unix(), 10)
			m.Payload = map[string]any{
				"timestamp": ts,
				"sign":      alertFeishuSign(ts, target.SigningSecret),
				"msg_type":  "text",
				"content":   content,
			}
		} else {
			m.Payload = map[string]any{"msg_type": "text", "content": content}
		}
		return m
	case WebhookKindDingtalk:
		m := base
		m.Payload = map[string]any{
			"msgtype":  "markdown",
			"markdown": map[string]string{"title": title, "text": "### " + title + "\n\n" + strings.ReplaceAll(text, "\n", "\n\n")},
		}
		if target.SigningSecret != "" {
			tsMS := d.nowFn().UnixMilli()
			m.extraURL = fmt.Sprintf("timestamp=%d&sign=%s", tsMS, alertDingtalkSign(tsMS, target.SigningSecret))
		}
		return m
	case WebhookKindWeCom:
		m := base
		if len(text) > 2048 {
			end := 2045
			for text[end]&0xc0 == 0x80 {
				end--
			}
			text = text[:end] + "..."
		}
		m.Payload = map[string]any{"msgtype": "text", "text": map[string]string{"content": text}}
		return m
	case WebhookKindSlack:
		m := base
		m.Payload = map[string]any{
			"text": text,
			"blocks": []map[string]any{
				{"type": "section", "text": map[string]string{"type": "mrkdwn", "text": "*" + title + "*\n" + text}},
			},
		}
		return m
	default:
		m := base
		m.Payload = map[string]any{"text": text}
		return m
	}
}

// ---------------- 投递 ----------------

// alertDeliver 同步投递一次（含 SSRF 校验、渲染签名、POST）。
// 返回 HTTP 状态码；2xx 返回 nil 错误，非 2xx 返回附带 body 摘要的错误。
// ctx 透传给 http.NewRequestWithContext（支持 TestWebhook 的 ctx 超时）。
func (d *WebhookDispatcher) alertDeliver(ctx context.Context, target WebhookTarget, ev AlertEvent) (int, error) {
	// 已取消的任务（关闭后排空的积压/上游超时）直接跳过，不再进入 DNS 解析与投递。
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if target.Kind == WebhookKindEmail {
		if err := d.smtp.deliver(ctx, target.Email, d.renderWebhookMessage(ev, target)); err != nil {
			return 0, err
		}
		return http.StatusNoContent, nil
	}
	_, verifiedIPs, err := d.webhookTargetAllowedCtx(ctx, target.URL)
	if err != nil {
		return 0, err
	}

	msg := d.renderWebhookMessage(ev, target)
	finalURL := target.URL
	if msg.extraURL != "" {
		sep := "?"
		if strings.Contains(finalURL, "?") {
			sep = "&"
		}
		finalURL += sep + msg.extraURL
	}

	raw, err := json.Marshal(msg.Payload)
	if err != nil {
		return 0, fmt.Errorf("Webhook 请求体序列化失败: %w", err) //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}
	if secret, ok := msg.headers[alertWebhookSignatureHeaderKey]; ok && secret != "" {
		// generic 渠道：对序列化后的 body 字节做 HMAC-SHA256，hex 放签名头。
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, finalURL, bytes.NewReader(raw))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Backplane-Signature", alertHmacSHA256Hex(secret, raw))
		return d.doRequest(ctx, req, verifiedIPs, false)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, finalURL, bytes.NewReader(raw))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	return d.doRequest(ctx, req, verifiedIPs, target.Kind == WebhookKindWeCom)
}

func (d *WebhookDispatcher) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if d.dialFn != nil {
		return d.dialFn(ctx, network, addr)
	}
	return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
}

// doRequest 执行请求并归一化结果：2xx 视为成功。
// 防 DNS rebinding：不使用 d.client 默认 dialer（会二次解析 DNS），而是基于
// d.client 克隆一个 Transport，DialContext 闭包捕获 webhookTargetAllowed 阶段
// 已通过 SSRF 校验的 IP 列表直接拨号，杜绝「校验时解析」与「连接时解析」两次
// DNS 之间被翻转的 TOCTOU 窗口。URL 中的原始 host:port 保持交给 TLS SNI/
// Host 头（DialContext 收到的 address 仍是 host:port，只替换拨号 IP）。
// 重定向：所有渠道一律截断 3xx（ErrUseLastResponse），重定向目标不参与投递，
// 无法绕过校验阶段的 SSRF 黑名单与直连策略；字面量 IP 目标直接拨该 IP
// （已在校验阶段过黑名单），主机名目标只拨已校验 IP 集合中的首个。
func (d *WebhookDispatcher) doRequest(ctx context.Context, req *http.Request, verifiedIPs []net.IP, wecom bool) (int, error) {
	client := *d.client // 复制超时配置
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.Transport = &http.Transport{
		Proxy: func(*http.Request) (*url.URL, error) { return nil, nil }, // 不走代理，确保直连已校验 IP
		DialContext: func(ctx2 context.Context, _, addr string) (net.Conn, error) {
			// addr 为 host:port；把 host 替换为首个已校验 IP，端口保持不变。
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return d.dialContext(ctx2, "tcp", addr)
			}
			dialIP := net.ParseIP(host)
			if dialIP == nil {
				if len(verifiedIPs) == 0 {
					return nil, fmt.Errorf("Webhook 目标 %s 无已校验 IP，拒绝拨号", host) //nolint:staticcheck // ST1005: 以专有名词 Webhook 开头
				}
				dialIP = verifiedIPs[0]
			}
			if v4 := dialIP.To4(); v4 != nil {
				dialIP = v4
			}
			return d.dialContext(ctx2, "tcp", net.JoinHostPort(dialIP.String(), port))
		},
	}
	defer client.CloseIdleConnections() // 一次性 Transport，用完释放连接池
	resp, err := client.Do(req)
	if err != nil {
		if wecom {
			return 0, fmt.Errorf("企业微信 Webhook 请求失败")
		}
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("Webhook 目标返回非 2xx 状态码: %d", resp.StatusCode) //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}
	body := io.LimitReader(resp.Body, 4096)
	if wecom {
		var result struct {
			ErrorCode *int `json:"errcode"`
		}
		if err := json.NewDecoder(body).Decode(&result); err != nil || result.ErrorCode == nil {
			return resp.StatusCode, fmt.Errorf("企业微信响应格式无效")
		}
		if *result.ErrorCode != 0 {
			return resp.StatusCode, fmt.Errorf("企业微信拒绝消息（错误码 %d）", *result.ErrorCode)
		}
	}
	_, _ = io.Copy(io.Discard, body)
	return resp.StatusCode, nil
}

// webhookMatchesEvent 判断目标订阅是否匹配事件：
// Enabled 必须为 true；Events 为空表示全接收；否则匹配
// "firing"（事件 firing）、"resolved"（事件 resolved）或事件 RuleType 精确项。
func webhookMatchesEvent(t WebhookTarget, ev AlertEvent) bool {
	if !t.Enabled {
		return false
	}
	if len(t.Events) == 0 {
		return true
	}
	for _, e := range t.Events {
		switch e {
		case "firing", "resolved":
			if e == ev.Status {
				return true
			}
		default:
			if e == ev.RuleType {
				return true
			}
		}
	}
	return false
}

// DispatchAlert 异步投递事件到全部匹配目标：每个 (事件, 目标) 先在通知发件箱
// 落投递记录（稳定 ID + pending/suppressed 状态），pending 记录一次性入本投递器
// 独占有界队列（容量 webhookQueueCap，worker 池固定 WebhookDispatchMaxConcurrent 个），
// 调用方立即返回；队列满或已关闭时非阻塞丢弃并计数告警（alertWebhookDropped），
// 被丢弃的 pending 记录由后续 PumpAlertOutbox 扫描重试。
// 事件携带 silenced 标记（维护窗口）时只落 suppressed 记录不入队。
// 投递失败经发件箱有界重试（指数退避），重试耗尽置 failed。store 为 nil 时静默跳过。
//
// 返回值 ok 报告投递凭据是否已确认持久化：存在发件箱时，全部匹配目标 Ensure
// 落盘成功（新建/已有记录/suppressed）返回 true，任一目标 Ensure 落盘失败返回
// false（内存已回滚，调用方据此保留补投递待办由下一轮 tick 重试）；无发件箱
// （纯内存降级）时返回 false——投递凭据无从持久化，同样由调用方保留待办。
// 队列入队失败不影响返回值（pending 记录已持久化，由退避扫描兜底）。
//
// 防并发重复投递（P1-08/P1-06）：入队前经 ClaimByID 只认领本投递 ID——同一
// 记录 ID 在退避扫描（PumpDue）与初始触发路径（DispatchAlert）之间至多只有
// 一个在途投递尝试；认领失败（租约未过期/记录非 pending）说明已有在途尝试，
// 跳过本次入队。关键：不连带扫描其他到期记录——若用 ClaimDue 全表认领，
// 并发 PumpAlertOutbox 先认领的无关记录会被本调用租走 10 分钟却无人入队
// （本路径只入队自己的记录），无关重试被凭空搁置。
func (d *WebhookDispatcher) DispatchAlert(ev AlertEvent) bool {
	if d == nil || d.store == nil {
		return false
	}
	q := d.queue
	if q == nil {
		return false // 队列未初始化/已关闭：丢弃新投递
	}
	dropped := 0
	outboxOK := d.outbox != nil
	for _, t := range d.store.ListWebhooksInternal() {
		if !webhookMatchesEvent(t, ev) {
			continue
		}
		if d.outbox != nil {
			rec, _, err := d.outbox.Ensure(ev, t)
			if err != nil {
				fmt.Printf("alert outbox: 投递记录写入失败 event=%s target=%s: %v\n", ev.ID, t.ID, err)
				outboxOK = false
				continue
			}
			if rec.State != OutboxDeliveryPending {
				continue // suppressed 记录不入队；已存在的 pending 由退避扫描驱动
			}
			// 认领入队（P1-08/P1-06）：按投递 ID 原子认领自己的记录——新建
			// pending 记录 NextAttemptAtUnix=now 必然命中；已存在的 pending
			// （崩溃恢复补建/并发重复触发）仅在无在途租约且退避已到时认领，
			// 避免连带租走其他到期记录（ClaimDue 全表语义）。
			if _, claimed := d.outbox.ClaimByID(rec.ID, time.Now()); !claimed {
				continue // 已有在途投递尝试（竞态败者）或未到重试时间
			}
			if q.enqueue(&alertWebhookTask{disp: d, target: t, ev: ev, deliveryID: rec.ID}) {
				continue
			}
			dropped++
			continue
		}
		if q.enqueue(&alertWebhookTask{disp: d, target: t, ev: ev}) {
			continue
		}
		dropped++
	}
	if dropped > 0 {
		n := alertWebhookDropped.Add(int64(dropped))
		fmt.Printf("alert webhook queue full (%d/%d buffered): dropped %d pending deliveries (total dropped %d)\n",
			webhookQueueCap-dropped, webhookQueueCap, dropped, n)
	}
	return outboxOK
}

// PumpAlertOutbox 发件箱重试扫描：退避时间已到的 pending 投递经 ClaimDue
// 原子认领后重新入队（目标已删除置 failed；已停用/订阅不再匹配直接置 failed
// 终态不再投递）。由 AlertEvaluator.runTick 每轮调用；队列满导致入队失败不
// 消耗重试次数，租约过期后下一轮扫描自动重试。
func (d *WebhookDispatcher) PumpAlertOutbox(now time.Time) {
	if d == nil || d.outbox == nil || d.queue == nil {
		return
	}
	d.outbox.PumpDue(now, func(rec OutboxDelivery, target WebhookTarget) {
		_ = d.queue.enqueue(&alertWebhookTask{disp: d, target: target, ev: rec.Event, deliveryID: rec.ID})
	})
}

// HasEventPhase 报告该事件指定阶段（firing/resolved）是否存在投递记录（任意
// 状态），委托内部通知发件箱查询（AlertEvaluator 补投递对账的凭据查询接口，
// 生产接线 ev.disp = *WebhookDispatcher 必须满足）。d/outbox 为 nil（纯内存
// 降级/未初始化）时返回 false——调用方据此保守保留补投递待办。
func (d *WebhookDispatcher) HasEventPhase(eventID, phase string) bool {
	if d == nil || d.outbox == nil {
		return false
	}
	return d.outbox.HasEventPhase(eventID, phase)
}

// HasDelivery 报告指定投递 ID（outboxDeliveryID 约定：event|target|phase 派生
// 的稳定 ID）的记录是否存在（任意状态），委托内部通知发件箱查询。重启后
// rehydrate 按目标逐一核对 resolved 投递凭据（投递 ID 含阶段与目标）经本
// 方法查询；d/outbox 为 nil 时返回 false（无凭据可核对，保守入待办）。
func (d *WebhookDispatcher) HasDelivery(deliveryID string) bool {
	if d == nil || d.outbox == nil {
		return false
	}
	return d.outbox.HasDelivery(deliveryID)
}

// TestWebhook 同步投递一次探测（不查 Enabled/Events 过滤，直接投递给定目标）。
// 返回实际 HTTP 状态码；4xx/5xx 时 statusCode 为真实值且 err 非 nil；
// SSRF/scheme 拒绝时返回 err（statusCode 为 0）。ctx 超时透传给 HTTP 请求。
func (d *WebhookDispatcher) TestWebhook(ctx context.Context, target WebhookTarget) (statusCode int, elapsedMs int64, err error) {
	if d == nil {
		return 0, 0, fmt.Errorf("WebhookDispatcher 未初始化") //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}
	start := time.Now()
	probe := AlertEvent{
		ID:              "ae_probe",
		RuleID:          "probe",
		RuleType:        AlertTypeNodeOffline,
		NodeID:          "probe",
		Hostname:        "probe",
		Severity:        SeverityInfo,
		Title:           "告警通知连通性测试",
		Detail:          "来自 Backplane 告警中心的探测事件",
		Status:          AlertStatusFiring,
		TriggeredAtUnix: time.Now().Unix(),
	}
	code, err := d.alertDeliver(ctx, target, probe)
	return code, time.Since(start).Milliseconds(), err
}
