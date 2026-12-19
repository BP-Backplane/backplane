package master

// S2 per-IP 统计存储：来源区分（proxy / gateway）+ 滚动窗口 + 版本化持久化。
//
// 数据模型：
//   - 存储身份 aiIPSeriesKey{NodeID, ServiceID, Source, IP}：同一地址被代理与网关
//     同时观察时各记一行（无端到端请求标识可跨来源去重，合并计数为观察数）。
//   - 每条序列保留 lifetime 累计量 + 稀疏分钟桶（24h）+ 稀疏小时桶（7d），窗口
//     查询按桶求和；legacy 导入序列无桶（不伪造历史分布），窗口结果标记 partial。
//   - 网关去重指纹（gateway_seen）：有界、24h 保留，持久化只存哈希（不存原始
//     request ID / 推理负载）。
//
// 持久化采用与 aiHistoryStore 相同的代际（generation）模式：变更递增 gen，锁内
// 复制不可变快照，锁外序列化 + writeFileAtomic；persistMu 串行化物理写入；写盘
// 成功且 gen 未变才清 dirty，失败保留 dirty 待下轮重试。每 30s 或每 50 次接受
// 的观察强制落盘（低流量安装也必须有真实周期 flush）。Close 停 ticker、join
// 在途写盘后做最终同步落盘。

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const (
	maxAIIPStatsPerService = 10000            // 每 (节点,服务,来源) 最多保留的 IP 条数
	aiIPStatsFlushEvery    = 50               // 每 N 次接受的记账强制落一次盘
	aiIPStatsPersistEvery  = 30 * time.Second // 周期 flush 间隔
	aiIPStatsFile          = "ai-ip-stats.json"

	aiIPMinuteRetentionSec    = 24 * 3600     // 分钟桶保留 24h
	aiIPHourRetentionSec      = 7 * 24 * 3600 // 小时桶保留 7d
	maxAIGatewaySeen          = 100_000       // 去重指纹硬上限
	aiGatewaySeenRetentionSec = 24 * 3600     // 去重指纹保留 24h
	maxAISeriesTotal          = 200_000       // 全局序列上限（跨服务）
	maxAIGatewayObsPerPoll    = 128           // 单次 ingest 观察数上限（防御性）
)

// aiIPSeriesKey 是序列的存储身份（S2 §2.3）。
type aiIPSeriesKey struct {
	NodeID    string
	ServiceID string
	Source    string
	IP        string
}

// aiIPBucketCounts 是一个稀疏时间桶内的计数。
type aiIPBucketCounts struct {
	Requests         uint64 `json:"r"`
	Errors           uint64 `json:"e,omitempty"`
	PromptTokens     uint64 `json:"pt,omitempty"`
	CompletionTokens uint64 `json:"ct,omitempty"`
}

// aiIPSeries 是一条 (节点, 服务, 来源, IP) 序列。
type aiIPSeries struct {
	Requests         uint64
	Errors           uint64
	PromptTokens     uint64
	CompletionTokens uint64
	LastSeen         int64
	Approximate      bool
	// Legacy 标记由旧版 ai-ip-stats.json 导入的序列：只有 lifetime 总量，无桶
	// 覆盖（不从 last_seen_unix 伪造分钟桶），窗口查询结果须标 partial。
	Legacy    bool
	Minute    map[int64]aiIPBucketCounts // 稀疏分钟桶（键 = 分钟起点 unix 秒）
	Hour      map[int64]aiIPBucketCounts // 稀疏小时桶（键 = 小时起点 unix 秒）
	UpdatedAt int64
}

type aiIPStatEntry struct {
	Requests uint64 `json:"requests"`
	LastSeen int64  `json:"last_seen_unix"`
}

// aiIPStatsFileDoc 是 ai-ip-stats.json 的版本化文档。Services 保留旧版结构
// （serviceKey -> ip -> entry，proxy lifetime），Series 为 S2 全量序列，
// GatewaySeen 为去重指纹哈希列表（每项 "指纹|收录时间unix秒"，旧版纯哈希项
// 加载时以当前时间补录），GatewayHighWater 为旧 Agent client_ips 快照的每 IP
// 高水位（P1-04：跨重启持久化，估计边界不丢失）。
type aiIPStatsFileDoc struct {
	Version          int                                 `json:"version,omitempty"`
	Generated        int64                               `json:"generated_unix,omitempty"`
	Services         map[string]map[string]aiIPStatEntry `json:"services,omitempty"`
	Series           []aiIPSeriesPersist                 `json:"series,omitempty"`
	GatewaySeen      []string                            `json:"gateway_seen,omitempty"`
	GatewayHighWater []aiIPHighWaterPersist              `json:"gw_high_water,omitempty"`
}

type aiIPHighWaterPersist struct {
	Key              string `json:"k"`
	Requests         uint64 `json:"r"`
	Errors           uint64 `json:"e,omitempty"`
	PromptTokens     uint64 `json:"pt,omitempty"`
	CompletionTokens uint64 `json:"ct,omitempty"`
}

type aiIPSeriesPersist struct {
	NodeID           string                     `json:"node_id"`
	ServiceID        string                     `json:"service_id"`
	Source           string                     `json:"source"`
	IP               string                     `json:"ip"`
	Requests         uint64                     `json:"requests"`
	Errors           uint64                     `json:"errors,omitempty"`
	PromptTokens     uint64                     `json:"prompt_tokens,omitempty"`
	CompletionTokens uint64                     `json:"completion_tokens,omitempty"`
	LastSeen         int64                      `json:"last_seen_unix"`
	Approximate      bool                       `json:"approximate,omitempty"`
	Legacy           bool                       `json:"legacy,omitempty"`
	Minute           map[int64]aiIPBucketCounts `json:"min,omitempty"`
	Hour             map[int64]aiIPBucketCounts `json:"hour,omitempty"`
}

// aiIPWriters 跟踪在途异步落盘 goroutine（Flush 先等待它们结束再同步写）。
// 不用 sync.WaitGroup：Wait 与并发 Add 在计数归零后复用会触发竞态（Add 必须
// happens-before Wait），通道方案在任意并发序下安全。
type aiIPWriters struct {
	mu sync.Mutex
	n  int
	ch chan struct{}
}

func (w *aiIPWriters) add() {
	w.mu.Lock()
	w.n++
	if w.n == 1 {
		w.ch = make(chan struct{})
	}
	w.mu.Unlock()
}

func (w *aiIPWriters) done() {
	w.mu.Lock()
	w.n--
	if w.n == 0 && w.ch != nil {
		close(w.ch)
		w.ch = nil
	}
	w.mu.Unlock()
}

func (w *aiIPWriters) wait() {
	w.mu.Lock()
	ch := w.ch
	w.mu.Unlock()
	if ch != nil {
		<-ch
	}
}

// aiIPStatsStore 是 per-IP 计数的内存 + 磁盘存储（挂在 Server.aiIPStats）。
type aiIPStatsStore struct {
	mu        sync.Mutex
	persistMu sync.Mutex
	writers   aiIPWriters
	path      string
	data      map[aiIPSeriesKey]*aiIPSeries
	// gatewaySeen 去重指纹 -> 收录时间（unix 秒）。
	gatewaySeen map[string]int64
	// gwHighWater 旧版 Agent 网关 client_ips 快照的每 IP 高水位（随文档持久化，
	// 重启后估计边界保留；缺失时由首次快照重新初始化，不会重复累计）。
	// 键 = serviceKey|gw|ip。
	gwHighWater map[string]aiIPBucketCounts
	dirty       bool
	flushing    bool
	gen         uint64
	lastSave    time.Time
	unsavedReqs int
	legacyLoad  bool
	closed      bool
	tickerDone  chan struct{}
	tickerWG    sync.WaitGroup
}

func newAIIPStatsStore(dataDir string) *aiIPStatsStore {
	st := &aiIPStatsStore{
		data:        make(map[aiIPSeriesKey]*aiIPSeries),
		gatewaySeen: make(map[string]int64),
		gwHighWater: make(map[string]aiIPBucketCounts),
		tickerDone:  make(chan struct{}),
	}
	if dataDir != "" {
		st.path = filepath.Join(dataDir, aiIPStatsFile)
		st.load()
		st.tickerWG.Add(1)
		go st.tickerLoop()
	}
	return st
}

// tickerLoop 周期强制 flush：低流量安装没有后续请求触发持久化时，30s 一次的
// 真实周期落盘保证已接受的记账不丢。
func (s *aiIPStatsStore) tickerLoop() {
	defer s.tickerWG.Done()
	t := time.NewTicker(aiIPStatsPersistEvery)
	defer t.Stop()
	for {
		select {
		case <-s.tickerDone:
			return
		case <-t.C:
			s.persistLocked(true)
		}
	}
}

func (s *aiIPStatsStore) load() {
	if s.path == "" {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var doc aiIPStatsFileDoc
	if json.Unmarshal(raw, &doc) != nil {
		return
	}
	now := time.Now().Unix()
	for _, entry := range doc.GatewaySeen {
		if entry == "" {
			continue
		}
		// 新格式 "指纹|收录时间"；旧版纯哈希指纹以加载时间补录。
		fp, ts := entry, now
		if i := strings.LastIndex(entry, "|"); i > 0 {
			fp = entry[:i]
			if parsed, err := strconv.ParseInt(entry[i+1:], 10, 64); err == nil && parsed > 0 {
				ts = parsed
			}
		}
		if fp != "" {
			s.gatewaySeen[fp] = ts
		}
	}
	for _, hw := range doc.GatewayHighWater {
		if hw.Key != "" {
			s.gwHighWater[hw.Key] = aiIPBucketCounts{
				Requests: hw.Requests, Errors: hw.Errors,
				PromptTokens: hw.PromptTokens, CompletionTokens: hw.CompletionTokens,
			}
		}
	}
	if doc.Version >= 2 {
		for _, rec := range doc.Series {
			key := aiIPSeriesKey{NodeID: rec.NodeID, ServiceID: rec.ServiceID, Source: rec.Source, IP: strings.TrimSpace(rec.IP)}
			if key.IP == "" || rec.Requests == 0 {
				continue
			}
			se := &aiIPSeries{
				Requests: rec.Requests, Errors: rec.Errors,
				PromptTokens: rec.PromptTokens, CompletionTokens: rec.CompletionTokens,
				LastSeen: rec.LastSeen, Approximate: rec.Approximate, Legacy: rec.Legacy,
				Minute: rec.Minute, Hour: rec.Hour, UpdatedAt: rec.LastSeen,
			}
			if se.Minute == nil {
				se.Minute = map[int64]aiIPBucketCounts{}
			}
			if se.Hour == nil {
				se.Hour = map[int64]aiIPBucketCounts{}
			}
			s.data[key] = se
		}
		if len(doc.Series) == 0 {
			// 版本号为 2 但无序列：空库。
			return
		}
		return
	}
	// 旧版文件：services（serviceKey -> ip -> entry）导入为 source=proxy 序列，
	// 保留 lifetime 总量，不回填分钟桶（Legacy 标记，窗口结果 partial）。
	for svc, ips := range doc.Services {
		if len(ips) == 0 {
			continue
		}
		nodeID, serviceID, _ := splitAIStatsKey(svc)
		for ip, e := range ips {
			ip = strings.TrimSpace(ip)
			if ip == "" || e.Requests == 0 {
				continue
			}
			s.data[aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceProxy, IP: ip}] = &aiIPSeries{
				Requests: e.Requests, LastSeen: e.LastSeen, Approximate: true, Legacy: true,
				Minute: map[int64]aiIPBucketCounts{}, Hour: map[int64]aiIPBucketCounts{}, UpdatedAt: e.LastSeen,
			}
		}
	}
	if len(s.data) > 0 {
		s.legacyLoad = true
	}
}

// seriesLocked 取（或建）序列并做保留裁剪；调用方持 mu。
func (s *aiIPStatsStore) seriesLocked(key aiIPSeriesKey, now time.Time) *aiIPSeries {
	if se, ok := s.data[key]; ok {
		return s.trimSeriesLocked(se, now)
	}
	// 每 (节点,服务,来源) IP 上限：淘汰请求量最小者（确定性：量、时间、IP）。
	svcCount := 0
	for k := range s.data {
		if k.NodeID == key.NodeID && k.ServiceID == key.ServiceID && k.Source == key.Source {
			svcCount++
		}
	}
	for svcCount >= maxAIIPStatsPerService {
		var victim aiIPSeriesKey
		victimReq := ^uint64(0)
		found := false
		for k, se := range s.data {
			if k.NodeID != key.NodeID || k.ServiceID != key.ServiceID || k.Source != key.Source {
				continue
			}
			if !found || se.Requests < victimReq || (se.Requests == victimReq && (se.LastSeen < s.data[victim].LastSeen || (se.LastSeen == s.data[victim].LastSeen && k.IP < victim.IP))) {
				victim, victimReq, found = k, se.Requests, true
			}
		}
		if !found {
			break
		}
		delete(s.data, victim)
		svcCount--
	}
	// 全局序列上限：确定性淘汰不活跃低量序列。
	if len(s.data) >= maxAISeriesTotal {
		type ent struct {
			k aiIPSeriesKey
			t int64
			r uint64
		}
		ents := make([]ent, 0, len(s.data))
		for k, se := range s.data {
			ents = append(ents, ent{k, se.UpdatedAt, se.Requests})
		}
		sort.Slice(ents, func(i, j int) bool {
			if ents[i].t != ents[j].t {
				return ents[i].t < ents[j].t
			}
			if ents[i].r != ents[j].r {
				return ents[i].r < ents[j].r
			}
			return ents[i].k.IP < ents[j].k.IP
		})
		for _, e := range ents {
			if len(s.data) < maxAISeriesTotal {
				break
			}
			if e.k == key {
				continue
			}
			delete(s.data, e.k)
		}
	}
	se := &aiIPSeries{
		Minute: map[int64]aiIPBucketCounts{}, Hour: map[int64]aiIPBucketCounts{},
		UpdatedAt: now.Unix(),
	}
	s.data[key] = se
	return se
}

// trimSeriesLocked 按保留期裁剪过期稀疏桶（摄取与周期维护时调用）。
func (s *aiIPStatsStore) trimSeriesLocked(se *aiIPSeries, now time.Time) *aiIPSeries {
	minCutoff := now.Add(-time.Duration(aiIPMinuteRetentionSec) * time.Second).Unix()
	for ts := range se.Minute {
		if ts < minCutoff {
			delete(se.Minute, ts)
		}
	}
	hourCutoff := now.Add(-time.Duration(aiIPHourRetentionSec) * time.Second).Unix()
	for ts := range se.Hour {
		if ts < hourCutoff {
			delete(se.Hour, ts)
		}
	}
	return se
}

// trimExpiredLocked 全局过期桶裁剪（周期维护）。
func (s *aiIPStatsStore) trimExpiredLocked(now time.Time) {
	minCutoff := now.Add(-time.Duration(aiIPMinuteRetentionSec) * time.Second).Unix()
	hourCutoff := now.Add(-time.Duration(aiIPHourRetentionSec) * time.Second).Unix()
	for _, se := range s.data {
		for ts := range se.Minute {
			if ts < minCutoff {
				delete(se.Minute, ts)
			}
		}
		for ts := range se.Hour {
			if ts < hourCutoff {
				delete(se.Hour, ts)
			}
		}
	}
	seenCutoff := now.Add(-time.Duration(aiGatewaySeenRetentionSec) * time.Second).Unix()
	for fp, ts := range s.gatewaySeen {
		if ts < seenCutoff {
			delete(s.gatewaySeen, fp)
		}
	}
	if len(s.gatewaySeen) > maxAIGatewaySeen {
		s.trimGatewaySeenLocked()
	}
}

func (s *aiIPStatsStore) trimGatewaySeenLocked() {
	type ent struct {
		fp string
		t  int64
	}
	ents := make([]ent, 0, len(s.gatewaySeen))
	for fp, ts := range s.gatewaySeen {
		ents = append(ents, ent{fp, ts})
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].t < ents[j].t })
	for _, e := range ents {
		if len(s.gatewaySeen) <= maxAIGatewaySeen {
			break
		}
		delete(s.gatewaySeen, e.fp)
	}
}

// addBucket 在分钟/小时桶累加计数。
func addBucket(m map[int64]aiIPBucketCounts, ts int64, c aiIPBucketCounts) {
	if ts <= 0 {
		return
	}
	if m == nil {
		return
	}
	e := m[ts]
	e.Requests += c.Requests
	e.Errors += c.Errors
	e.PromptTokens += c.PromptTokens
	e.CompletionTokens += c.CompletionTokens
	m[ts] = e
}

func minuteKey(ts int64) int64 { return ts - ts%60 }
func hourKey(ts int64) int64   { return ts - ts%3600 }

// aiGatewayFingerprint 构造去重指纹（哈希后入库/持久化，不存原始 request ID）。
// 缺 request ID 时采用文档化的 best-effort 指纹：IP + 完成时间（秒）+ 状态码。
func aiGatewayFingerprint(nodeID, serviceID, ip, requestID string, finishedAt float64, status int) string {
	rid := strings.TrimSpace(requestID)
	if rid == "" {
		rid = fmt.Sprintf("nf|%.0f|%d", finishedAt, status)
	}
	h := fnv.New64a()
	fmt.Fprintf(h, "obs|%s|%s|%s|%s|%.0f|%d", nodeID, serviceID, ip, rid, finishedAt, status)
	return fmt.Sprintf("%016x", h.Sum64())
}

// record 记一次来自 ip 的代理观察（source=proxy）。close 后拒绝新记账。
func (s *aiIPStatsStore) record(serviceKey, ip string, now time.Time) {
	if s == nil || serviceKey == "" || ip == "" {
		return
	}
	nodeID, serviceID, _ := splitAIStatsKey(serviceKey)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	key := aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceProxy, IP: ip}
	se := s.seriesLocked(key, now)
	se.Requests++
	se.LastSeen = now.Unix()
	se.UpdatedAt = now.Unix()
	addBucket(se.Minute, minuteKey(now.Unix()), aiIPBucketCounts{Requests: 1})
	addBucket(se.Hour, hourKey(now.Unix()), aiIPBucketCounts{Requests: 1})
	s.gen++
	s.unsavedReqs++
	force := s.unsavedReqs >= aiIPStatsFlushEvery
	s.mu.Unlock()
	s.persistLocked(force)
}

// aiGatewayRecentAcc 是一次旧版轮询中某 IP 新接受的 recent_requests 合计
// （P1-04：用于从 client_ips 聚合增量中扣除已覆盖部分，避免重叠记录重复计数）。
type aiGatewayRecentAcc struct {
	reqs, errs, pt, ct uint64
}

// acceptGatewayObsTx 把去重指纹、序列计数、稀疏桶、LastSeen 与代际递增作为
// 一次事务在 store 锁内提交（P1-06：异步落盘快照不可能只捕获指纹而丢掉对应
// 计数）。返回 false 表示指纹重复或 store 已关闭。
func (s *aiIPStatsStore) acceptGatewayObsTx(nodeID, serviceID, ip, fp string, d aiIPBucketCounts, atUnix int64, approximate bool, now time.Time) bool {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	if _, dup := s.gatewaySeen[fp]; dup {
		s.mu.Unlock()
		return false
	}
	s.gatewaySeen[fp] = now.Unix()
	if len(s.gatewaySeen) > maxAIGatewaySeen {
		s.trimGatewaySeenLocked()
	}
	key := aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceGateway, IP: ip}
	se := s.seriesLocked(key, now)
	se.Requests += d.Requests
	se.Errors += d.Errors
	se.PromptTokens += d.PromptTokens
	se.CompletionTokens += d.CompletionTokens
	if atUnix > se.LastSeen { // LastSeen 单调：较旧观察不得回拨。
		se.LastSeen = atUnix
	}
	se.UpdatedAt = now.Unix()
	se.Approximate = se.Approximate || approximate
	addBucket(se.Minute, minuteKey(atUnix), d)
	addBucket(se.Hour, hourKey(atUnix), d)
	s.gen++
	s.unsavedReqs += int(d.Requests)
	force := s.unsavedReqs >= aiIPStatsFlushEvery
	s.mu.Unlock()
	s.persistLocked(force)
	return true
}

// legacyGatewayHWTx 旧 Agent client_ips 高水位事务（P1-04/P1-05/P1-06）：读 prev、
// 算增量、更新高水位、变更序列与桶全部在同一次锁持有内完成。
//
// 增量语义（先比较后相减，uint64 永不回绕）：
//   - 字段 cur >= prev：增量 = cur - prev；
//   - 字段 cur < prev（滚动队列缩水）：该字段无法确立新流量，增量 0，高水位保留
//     旧值（spec：保留上次观察，不虚构新请求）；
//   - 全字段归零（网关重启清空队列）：高水位归零，其后整个聚合重新计为新流量；
//   - 聚合无变化：零增量，不虚构。
//
// covered 是本次轮询该 IP 新接受的 recent_requests 合计，聚合增量先扣除其重叠
// 部分（P1-04：绝不把重叠 recent 样本与完整网关聚合整体相加）。
func (s *aiIPStatsStore) legacyGatewayHWTx(nodeID, serviceID, ip string, cur aiIPBucketCounts, covered *aiGatewayRecentAcc, hwKey string, now time.Time) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	prev := s.gwHighWater[hwKey]
	var d aiIPBucketCounts
	if cur.Requests == 0 && cur.Errors == 0 && cur.PromptTokens == 0 && cur.CompletionTokens == 0 {
		s.gwHighWater[hwKey] = cur // 计数器重置：高水位归零。
	} else {
		if cur.Requests >= prev.Requests {
			d.Requests = cur.Requests - prev.Requests
		}
		if cur.Errors >= prev.Errors {
			d.Errors = cur.Errors - prev.Errors
		}
		if cur.PromptTokens >= prev.PromptTokens {
			d.PromptTokens = cur.PromptTokens - prev.PromptTokens
		}
		if cur.CompletionTokens >= prev.CompletionTokens {
			d.CompletionTokens = cur.CompletionTokens - prev.CompletionTokens
		}
		s.gwHighWater[hwKey] = aiIPBucketCounts{
			Requests:         maxU64(prev.Requests, cur.Requests),
			Errors:           maxU64(prev.Errors, cur.Errors),
			PromptTokens:     maxU64(prev.PromptTokens, cur.PromptTokens),
			CompletionTokens: maxU64(prev.CompletionTokens, cur.CompletionTokens),
		}
	}
	if covered != nil {
		d.Requests -= minU64(d.Requests, covered.reqs)
		d.Errors -= minU64(d.Errors, covered.errs)
		d.PromptTokens -= minU64(d.PromptTokens, covered.pt)
		d.CompletionTokens -= minU64(d.CompletionTokens, covered.ct)
	}
	if d.Requests == 0 && d.Errors == 0 && d.PromptTokens == 0 && d.CompletionTokens == 0 {
		s.mu.Unlock()
		return // 聚合无变化：保留上次观察，不虚构新请求。
	}
	key := aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceGateway, IP: ip}
	se := s.seriesLocked(key, now)
	se.Requests += d.Requests
	se.Errors += d.Errors
	se.PromptTokens += d.PromptTokens
	se.CompletionTokens += d.CompletionTokens
	at := now.Unix()
	if at > se.LastSeen {
		se.LastSeen = at
	}
	se.UpdatedAt = at
	se.Approximate = true
	addBucket(se.Minute, minuteKey(at), d)
	addBucket(se.Hour, hourKey(at), d)
	s.gen++
	s.unsavedReqs += int(d.Requests)
	force := s.unsavedReqs >= aiIPStatsFlushEvery
	s.mu.Unlock()
	s.persistLocked(force)
}

func minU64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

func boolToU64(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

// persistLocked 标记脏数据并按节流异步落盘（调用方可不持锁）。force=true 时
// 绕过 30s 节流（每 50 次接受观察 / 周期 ticker）。
func (s *aiIPStatsStore) persistLocked(force bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.path == "" || s.closed {
		s.mu.Unlock()
		return
	}
	s.dirty = true
	if s.flushing {
		s.mu.Unlock()
		return
	}
	if !force && time.Since(s.lastSave) < aiIPStatsPersistEvery {
		s.mu.Unlock()
		return
	}
	s.flushing = true
	gen := s.gen
	s.writers.add()
	s.mu.Unlock()
	go func() {
		defer s.writers.done()
		s.writeSnapshot(gen)
	}()
}

func (s *aiIPStatsStore) snapshotDocLocked() aiIPStatsFileDoc {
	doc := aiIPStatsFileDoc{
		Version:     2,
		Generated:   time.Now().Unix(),
		Services:    make(map[string]map[string]aiIPStatEntry),
		GatewaySeen: make([]string, 0, len(s.gatewaySeen)),
	}
	for k, se := range s.data {
		if se.Requests == 0 {
			continue
		}
		// 桶 map 深拷贝：异步写盘 goroutine 序列化期间主 goroutine 可继续
		// addBucket 变更活 map（race 修复）。
		minute := make(map[int64]aiIPBucketCounts, len(se.Minute))
		for ts, b := range se.Minute {
			minute[ts] = b
		}
		hour := make(map[int64]aiIPBucketCounts, len(se.Hour))
		for ts, b := range se.Hour {
			hour[ts] = b
		}
		doc.Series = append(doc.Series, aiIPSeriesPersist{
			NodeID: k.NodeID, ServiceID: k.ServiceID, Source: k.Source, IP: k.IP,
			Requests: se.Requests, Errors: se.Errors,
			PromptTokens: se.PromptTokens, CompletionTokens: se.CompletionTokens,
			LastSeen: se.LastSeen, Approximate: se.Approximate, Legacy: se.Legacy,
			Minute: minute, Hour: hour,
		})
		// 旧版结构兼容：proxy lifetime 计数同时写入 services（旧 Master 可读）。
		if k.Source == protocol.AIIPSourceProxy {
			svcKey := aiStatsKey(k.NodeID, k.ServiceID)
			if doc.Services[svcKey] == nil {
				doc.Services[svcKey] = make(map[string]aiIPStatEntry)
			}
			doc.Services[svcKey][k.IP] = aiIPStatEntry{Requests: se.Requests, LastSeen: se.LastSeen}
		}
	}
	// 指纹持久化为 "哈希|收录时间" 串列表（不存原始 request ID；收录时间随文档
	// 保存，重启后 24h 保留期按原收录时间计算，不以加载时间顶替）。
	fps := make([]string, 0, len(s.gatewaySeen))
	for fp, ts := range s.gatewaySeen {
		fps = append(fps, fmt.Sprintf("%s|%d", fp, ts))
	}
	sort.Strings(fps)
	doc.GatewaySeen = fps
	for key, hw := range s.gwHighWater {
		doc.GatewayHighWater = append(doc.GatewayHighWater, aiIPHighWaterPersist{
			Key: key, Requests: hw.Requests, Errors: hw.Errors,
			PromptTokens: hw.PromptTokens, CompletionTokens: hw.CompletionTokens,
		})
	}
	return doc
}

func (s *aiIPStatsStore) writeSnapshot(gen uint64) {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.mu.Lock()
	doc := s.snapshotDocLocked()
	now := time.Now()
	s.trimExpiredLocked(now)
	path := s.path
	s.mu.Unlock()

	var writeErr error
	raw, err := json.Marshal(doc)
	if err == nil {
		writeErr = writeFileAtomic(path, raw)
	}

	s.mu.Lock()
	s.flushing = false
	if err == nil && writeErr == nil {
		s.lastSave = time.Now()
		if s.gen == gen {
			s.dirty = false
			s.unsavedReqs = 0
		}
	}
	s.mu.Unlock()
}

// persist 强制同步落盘（测试与 Close 路径使用）：触发一次异步写并等待其完成，
// 返回时磁盘内容必为当前内存快照。
func (s *aiIPStatsStore) persist() {
	if s == nil {
		return
	}
	s.persistLocked(true)
	_ = s.Flush()
}

// Flush 供 Close 时强制落盘（同步执行）。先等待在途异步落盘（writers），再同步
// 写当前快照：Close 返回后不再有任何写盘活动。
func (s *aiIPStatsStore) Flush() error {
	if s == nil {
		return nil
	}
	s.writers.wait()
	s.mu.Lock()
	if s.path == "" {
		s.mu.Unlock()
		return nil
	}
	s.flushing = true
	gen := s.gen
	s.mu.Unlock()
	s.writeSnapshot(gen)
	s.mu.Lock()
	dirty := s.dirty
	s.mu.Unlock()
	if dirty {
		return fmt.Errorf("ai-ip-stats 最终落盘失败")
	}
	return nil
}

// Close 停止接受新记账、停周期 ticker、join 在途写盘并做最终同步落盘。
func (s *aiIPStatsStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	select {
	case <-s.tickerDone:
	default:
		close(s.tickerDone)
	}
	s.tickerWG.Wait()
	return s.Flush()
}

// ---------------- 查询 ----------------

// aiIPQueryFilter 是一次 ip-stats 查询的过滤条件。
type aiIPQueryFilter struct {
	NodeID    string
	ServiceID string
	Source    string // "" = 两者；proxy / gateway
	IP        string
	Window    string // 30m / 1h / 24h / 7d / all（"" = all）
	FromUnix  int64
	GroupBy   string // ip / ip_source
}

type aiIPQueryRow struct {
	protocol.AIIPStat
	NodeID    string
	ServiceID string
}

type aiIPQueryResult struct {
	Rows      []aiIPQueryRow
	TotalRows int
	TotalIPs  int
	TotalReqs uint64
	Truncated bool
	Partial   bool
}

// windowSeconds 解析窗口字符串；未知/空返回 0（lifetime）。
func aiIPWindowSeconds(window string) int64 {
	switch window {
	case "30m":
		return 1800
	case "1h":
		return 3600
	case "24h":
		return 86400
	case "7d":
		return 7 * 86400
	default:
		return 0
	}
}

// query 按过滤条件聚合作授权观察。keep 在排序/截断之前生效（P0-02 语义）。
func (s *aiIPStatsStore) query(keep func(aiIPSeriesKey) bool, f aiIPQueryFilter, limit int) aiIPQueryResult {
	if s == nil {
		return aiIPQueryResult{}
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	type agg struct {
		ip, source             string
		mixedSource            bool
		requests, errs, pt, ct uint64
		lastSeen               int64
		approximate            bool
	}
	byIP := make(map[string]*agg)
	type ipSourceKey struct{ ip, source string }
	byIPSource := make(map[ipSourceKey]*agg)
	partial := f.Window != "" && f.Window != "all" && s.legacyLoad

	winSec := aiIPWindowSeconds(f.Window)
	from := now.Unix() - winSec

	for k, se := range s.data {
		if keep != nil && !keep(k) {
			continue
		}
		if f.Source != "" && k.Source != f.Source {
			continue
		}
		if f.NodeID != "" && k.NodeID != f.NodeID {
			continue
		}
		if f.ServiceID != "" && k.ServiceID != f.ServiceID {
			continue
		}
		if f.IP != "" && k.IP != f.IP {
			continue
		}
		var reqs, errs, pt, ct uint64
		if winSec > 0 {
			if winSec <= 86400 {
				for ts, b := range se.Minute {
					if ts >= from {
						reqs += b.Requests
						errs += b.Errors
						pt += b.PromptTokens
						ct += b.CompletionTokens
					}
				}
			} else {
				for ts, b := range se.Hour {
					if ts >= from {
						reqs += b.Requests
						errs += b.Errors
						pt += b.PromptTokens
						ct += b.CompletionTokens
					}
				}
			}
			if se.Legacy || (se.Requests > 0 && len(se.Minute) == 0 && len(se.Hour) == 0) {
				partial = true
			}
		} else {
			reqs, errs, pt, ct = se.Requests, se.Errors, se.PromptTokens, se.CompletionTokens
		}
		if reqs == 0 {
			continue
		}
		if f.GroupBy == "ip_source" {
			// 输出维度即聚合维度：(ip, source)。节点/服务身份不参与输出，跨节点
			// 同 IP 同来源合并为一行（P1-07：不再产生不可区分的重复行）。
			ak := ipSourceKey{ip: k.IP, source: k.Source}
			a, ok := byIPSource[ak]
			if !ok {
				a = &agg{ip: k.IP, source: k.Source}
				byIPSource[ak] = a
			}
			a.requests += reqs
			a.errs += errs
			a.pt += pt
			a.ct += ct
			if se.LastSeen > a.lastSeen {
				a.lastSeen = se.LastSeen
			}
			a.approximate = a.approximate || se.Approximate
		} else {
			a, ok := byIP[k.IP]
			if !ok {
				a = &agg{ip: k.IP}
				byIP[k.IP] = a
			}
			a.requests += reqs
			a.errs += errs
			a.pt += pt
			a.ct += ct
			if se.LastSeen > a.lastSeen {
				a.lastSeen = se.LastSeen
			}
			a.approximate = a.approximate || se.Approximate
			// 显式混合来源状态：一旦置混合即保持混合，不受 map 迭代顺序影响
			// （P1-07：混合行绝不指定任意来源）。
			if !a.mixedSource {
				if a.source == "" {
					a.source = k.Source
				} else if a.source != k.Source {
					a.mixedSource = true
					a.source = ""
				}
			}
		}
	}

	var out []aiIPQueryRow
	var total uint64
	ips := make(map[string]struct{})
	if f.GroupBy == "ip_source" {
		for ak, a := range byIPSource {
			total += a.requests
			ips[a.ip] = struct{}{}
			out = append(out, aiIPQueryRow{
				AIIPStat: protocol.AIIPStat{
					IP: a.ip, Requests: a.requests, LastSeenUnix: a.lastSeen,
					Source: ak.source, Errors: a.errs,
					PromptTokens: a.pt, CompletionTokens: a.ct, Approximate: a.approximate,
				},
			})
		}
	} else {
		for ip, a := range byIP {
			total += a.requests
			ips[ip] = struct{}{}
			out = append(out, aiIPQueryRow{
				AIIPStat: protocol.AIIPStat{
					IP: ip, Requests: a.requests, LastSeenUnix: a.lastSeen,
					Source: a.source, Errors: a.errs,
					PromptTokens: a.pt, CompletionTokens: a.ct, Approximate: a.approximate,
				},
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		if out[i].IP != out[j].IP {
			return out[i].IP < out[j].IP
		}
		return out[i].Source < out[j].Source
	})
	res := aiIPQueryResult{
		Rows: out, TotalRows: len(out), TotalIPs: len(ips), TotalReqs: total, Partial: partial,
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
		res.Rows = out
		res.Truncated = true
	}
	return res
}
