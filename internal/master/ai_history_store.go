package master

// F-05 每服务持久化 AI 性能历史：分层存储（30m 原始采样 / 24h 分钟桶 / 30d 15 分钟桶），
// 按节点内稳定服务身份归档，进程重启不丢，落盘 DataDir/ai-history.json（节流 + 原子写）。
//
// 只存指标与身份元数据（名称/引擎/角色/来源），绝不存 prompt、凭据或环境变量。
// 采样缺失记为显式 gap 样本（missing != zero）：轮询失败或服务从快照消失都会落 gap，
// 覆盖率与桶内样本数由查询层据此计算 coverage_pct。

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const (
	aiHistFile               = "ai-history.json"
	aiHistPersistEvery       = 30 * time.Second
	aiHistMaxSeries          = 2048
	aiHistFineRetentionSec   = 30 * 60
	aiHistFineMaxSamples     = 200 // 15s 采样 ×200 ≈ 50min，覆盖 30m 原始层有余量
	aiHistMinRetentionSec    = 24 * 3600
	aiHistMinBucketSec       = 60
	aiHistMinMaxBuckets      = aiHistMinRetentionSec / aiHistMinBucketSec // 1440
	aiHistCoarseRetentionSec = 30 * 24 * 3600
	aiHistCoarseBucketSec    = 15 * 60
	aiHistCoarseMaxBuckets   = aiHistCoarseRetentionSec / aiHistCoarseBucketSec // 2880
)

// aiHistSample 是一条原始采样（15s 轮询一条）。Valid=false 表示本轮该服务无可用引擎指标；
// Gap=true 表示该服务本轮未出现在节点快照中（或节点轮询失败），显式标记缺失。
type aiHistSample struct {
	T       int64   `json:"t"`
	Valid   bool    `json:"v,omitempty"`
	Gap     bool    `json:"gap,omitempty"`
	Gen     float64 `json:"g,omitempty"`
	Prompt  float64 `json:"p,omitempty"`
	TTFT    float64 `json:"tt,omitempty"`
	TPOT    float64 `json:"tp,omitempty"`
	E2E     float64 `json:"e2e,omitempty"`
	QTime   float64 `json:"qt,omitempty"`
	Prefill float64 `json:"pf,omitempty"`
	Run     int     `json:"r,omitempty"`
	Wait    int     `json:"w,omitempty"`
	KV      float64 `json:"kv,omitempty"`
	Prefix  float64 `json:"ph,omitempty"`
	Preempt float64 `json:"pr,omitempty"`
}

// aiHistBucket 是分钟/15 分钟聚合桶：保存各指标的和与样本计数，查询时还原均值/最大值。
type aiHistBucket struct {
	T          int64   `json:"t"`
	N          int     `json:"n"`
	Valid      int     `json:"v,omitempty"`
	Gaps       int     `json:"gaps,omitempty"`
	MaxTTFT    float64 `json:"mt,omitempty"`
	MaxGen     float64 `json:"mg,omitempty"`
	SumGen     float64 `json:"sg,omitempty"`
	SumPrompt  float64 `json:"sp,omitempty"`
	SumTTFT    float64 `json:"st,omitempty"`
	SumTPOT    float64 `json:"stp,omitempty"`
	SumE2E     float64 `json:"se,omitempty"`
	SumQTime   float64 `json:"sq,omitempty"`
	SumPre     float64 `json:"su,omitempty"`
	SumPrefill float64 `json:"sfp,omitempty"`
	SumKV      float64 `json:"sk,omitempty"`
	SumPrefix  float64 `json:"sf,omitempty"`
	RunSum     int     `json:"sr,omitempty"`
	WaitSum    int     `json:"sw,omitempty"`
}

func (b *aiHistBucket) fold(s aiHistSample) {
	b.N++
	if s.Gap {
		b.Gaps++
		return
	}
	if s.Valid {
		b.Valid++
	}
	b.SumGen += s.Gen
	b.SumPrompt += s.Prompt
	b.SumTTFT += s.TTFT
	b.SumTPOT += s.TPOT
	b.SumE2E += s.E2E
	b.SumQTime += s.QTime
	b.SumPre += s.Preempt
	b.SumPrefill += s.Prefill
	b.SumKV += s.KV
	b.SumPrefix += s.Prefix
	b.RunSum += s.Run
	b.WaitSum += s.Wait
	if s.TTFT > b.MaxTTFT {
		b.MaxTTFT = s.TTFT
	}
	if s.Gen > b.MaxGen {
		b.MaxGen = s.Gen
	}
}

type aiHistorySeries struct {
	NodeID    string `json:"node_id"`
	Key       string `json:"key"`
	RecordID  string `json:"record_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Engine    string `json:"engine,omitempty"`
	Role      string `json:"role,omitempty"`
	Source    string `json:"source,omitempty"`
	UpdatedAt int64  `json:"updated_at_unix"`

	Fine   []aiHistSample `json:"fine,omitempty"`
	Minute []aiHistBucket `json:"min,omitempty"`
	Coarse []aiHistBucket `json:"coarse,omitempty"`
	// 未收口的开放桶随盘持久化（min_open/coarse_open）：flush 不再折叠开放桶，
	// 重启后继续在原窗口累计，桶时间戳保持唯一。
	MinOpen    *aiHistBucket `json:"min_open,omitempty"`
	CoarseOpen *aiHistBucket `json:"coarse_open,omitempty"`

	// preemptCum 记录最近一次累计抢占计数（用于旧 Agent 无 delta 字段时求窗口增量）。
	preemptCum    float64
	hasPreemptCum bool
}

type aiHistoryStore struct {
	mu sync.Mutex
	// persistMu 串行化「序列化快照 + 原子写盘」整段磁盘 I/O：并发 flush 不得
	// 以旧快照覆盖新快照（older async flush NEVER overwrites newer Flush()）。
	// 锁序：mu -> persistMu（取 persistMu 时绝不持 mu，写盘全程可释放 mu）。
	persistMu sync.Mutex
	// writers 跟踪在途异步落盘 goroutine；Flush 先等待它们结束再同步写，
	// 保证 Close 后不再有任何写盘活动（TempDir 清理不再与异步写竞态）。
	writers  sync.WaitGroup
	path     string
	data     map[string]*aiHistorySeries
	lastSeen map[string]map[string]int64 // nodeID -> historyKey -> 最近一次出现时间
	dirty    bool
	lastSave time.Time
	// gen 每次采样递增；落盘成功后仅当 gen 未变才清 dirty（写盘期间有新采样则保留）。
	flushing bool
	gen      uint64
}

func newAIHistoryStore(dataDir string) *aiHistoryStore {
	st := &aiHistoryStore{
		data:     make(map[string]*aiHistorySeries),
		lastSeen: make(map[string]map[string]int64),
	}
	if dataDir != "" {
		st.path = filepath.Join(dataDir, aiHistFile)
		st.load()
	}
	return st
}

type aiHistoryFileDoc struct {
	Series map[string]*aiHistorySeries `json:"series"`
}

func (s *aiHistoryStore) load() {
	if s.path == "" {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var doc aiHistoryFileDoc
	if json.Unmarshal(raw, &doc) != nil {
		return
	}
	now := time.Now().Unix()
	for k, se := range doc.Series {
		if se == nil {
			continue
		}
		se.Key = k
		normalizeLoadedSeries(se)
		s.data[k] = se
		if se.NodeID != "" && se.UpdatedAt > now-aiHistCoarseRetentionSec {
			if s.lastSeen[se.NodeID] == nil {
				s.lastSeen[se.NodeID] = make(map[string]int64)
			}
			s.lastSeen[se.NodeID][k] = se.UpdatedAt
		}
	}
}

// normalizeLoadedSeries 对从磁盘恢复的序列执行确定性保留限制：各层截断到上限、
// 开放桶与最后一个已收口桶时间戳重复时合并（旧版 flush 折叠产物），保证桶唯一。
func normalizeLoadedSeries(se *aiHistorySeries) {
	if len(se.Fine) > aiHistFineMaxSamples {
		se.Fine = se.Fine[len(se.Fine)-aiHistFineMaxSamples:]
	}
	if len(se.Minute) > aiHistMinMaxBuckets {
		se.Minute = se.Minute[len(se.Minute)-aiHistMinMaxBuckets:]
	}
	if len(se.Coarse) > aiHistCoarseMaxBuckets {
		se.Coarse = se.Coarse[len(se.Coarse)-aiHistCoarseMaxBuckets:]
	}
	if se.MinOpen != nil && len(se.Minute) > 0 && se.Minute[len(se.Minute)-1].T == se.MinOpen.T {
		mergeAIBuckets(&se.Minute[len(se.Minute)-1], *se.MinOpen)
		se.MinOpen = nil
	}
	if se.CoarseOpen != nil && len(se.Coarse) > 0 && se.Coarse[len(se.Coarse)-1].T == se.CoarseOpen.T {
		mergeAIBuckets(&se.Coarse[len(se.Coarse)-1], *se.CoarseOpen)
		se.CoarseOpen = nil
	}
}

// mergeAIBuckets 把 src 桶累计进 dst（开放桶与同窗已收口桶合并时用）。
func mergeAIBuckets(dst *aiHistBucket, src aiHistBucket) {
	dst.N += src.N
	dst.Valid += src.Valid
	dst.Gaps += src.Gaps
	dst.SumGen += src.SumGen
	dst.SumPrompt += src.SumPrompt
	dst.SumTTFT += src.SumTTFT
	dst.SumTPOT += src.SumTPOT
	dst.SumE2E += src.SumE2E
	dst.SumQTime += src.SumQTime
	dst.SumPre += src.SumPre
	dst.SumPrefill += src.SumPrefill
	dst.SumKV += src.SumKV
	dst.SumPrefix += src.SumPrefix
	dst.RunSum += src.RunSum
	dst.WaitSum += src.WaitSum
	if src.MaxTTFT > dst.MaxTTFT {
		dst.MaxTTFT = src.MaxTTFT
	}
	if src.MaxGen > dst.MaxGen {
		dst.MaxGen = src.MaxGen
	}
}

// aiServiceHistoryKey 计算节点内稳定服务身份：容器用 container_id，systemd 用 unit，
// 手动端点用 manual_id，裸进程用 pid+cmdline 哈希（PID 复用不会与旧进程合并）。
func aiServiceHistoryKey(svc protocol.AIServiceRecord) string {
	var id string
	switch {
	case svc.ContainerID != "":
		id = "docker:" + svc.ContainerID
	case svc.SystemdUnit != "":
		id = "systemd:" + svc.SystemdUnit
	case svc.ManualID != "":
		id = "manual:" + svc.ManualID
	case svc.PID > 0:
		h := fnv.New32a()
		_, _ = h.Write([]byte(strings.TrimSpace(svc.Cmdline)))
		id = fmt.Sprintf("pid:%d:%08x", svc.PID, h.Sum32())
	default:
		id = svc.ID
	}
	return strings.TrimSpace(svc.NodeID) + "|" + id
}

func aiSampleFromMetrics(ts int64, m *protocol.AIMetricsSnapshot) aiHistSample {
	if m == nil {
		return aiHistSample{T: ts}
	}
	return aiHistSample{
		T:       ts,
		Valid:   m.SampleValid,
		Gen:     m.GenToksPerSec,
		Prompt:  m.PromptToksPerSec,
		TTFT:    m.AvgTTFTMs,
		TPOT:    m.AvgTPOTMs,
		E2E:     m.AvgE2EMs,
		QTime:   m.AvgQueueTimeMs,
		Prefill: m.AvgPrefillMs,
		Run:     m.RequestsRunning,
		Wait:    m.RequestsWaiting,
		KV:      m.KVCacheUsagePct,
		Prefix:  m.PrefixCacheHitRatePct,
		Preempt: m.PreemptionTotal,
	}
}

// recordSnapshot 归档一次节点轮询结果：出现的服务落采样，上轮出现但本轮缺失的服务落 gap 采样。
func (s *aiHistoryStore) recordSnapshot(nodeID string, svcs []protocol.AIServiceRecord, now time.Time) {
	if s == nil || nodeID == "" {
		return
	}
	nowUnix := now.Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen++

	seen := make(map[string]struct{}, len(svcs))
	for _, svc := range svcs {
		key := aiServiceHistoryKey(svc)
		seen[key] = struct{}{}
		se := s.data[key]
		if se == nil {
			se = &aiHistorySeries{NodeID: nodeID, Key: key}
			s.data[key] = se
		}
		se.Name = svc.Name
		se.Engine = svc.Engine
		se.Role = svc.Role
		se.Source = svc.Source
		se.RecordID = svc.ID
		se.UpdatedAt = nowUnix
		samp := aiSampleFromMetrics(nowUnix, svc.Metrics)
		if svc.Metrics != nil {
			// 抢占按窗口增量归档：常量计数器 -> 0，复位 -> 取新值，绝不为负。
			samp.Preempt = aiPreemptSampleDelta(se, svc.Metrics)
		}
		s.appendSample(se, samp)
		if s.lastSeen[nodeID] == nil {
			s.lastSeen[nodeID] = make(map[string]int64)
		}
		s.lastSeen[nodeID][key] = nowUnix
	}
	// 缺失即 gap：仅对最近 10 分钟内出现过的服务补记，避免为陈旧身份无限补洞。
	for key, last := range s.lastSeen[nodeID] {
		if _, ok := seen[key]; ok {
			continue
		}
		if nowUnix-last > 10*60 {
			delete(s.lastSeen[nodeID], key)
			continue
		}
		se := s.data[key]
		if se == nil {
			continue
		}
		s.appendSample(se, aiHistSample{T: nowUnix, Gap: true})
	}
	s.evictLocked()
	s.persistLocked()
}

// aiPreemptSampleDelta 计算本次采样落入历史的抢占增量：优先用 Agent 上报的窗口增量
// （preemptions_delta，已做复位处理）；旧 Agent 缺省时按累计值自行求差并处理复位
// （回退取新值，首个累计观测记 0，避免重启/首采产生人为尖刺）。
func aiPreemptSampleDelta(se *aiHistorySeries, m *protocol.AIMetricsSnapshot) float64 {
	if m.PreemptionsDelta > 0 {
		if m.PreemptionTotal > 0 {
			se.preemptCum = m.PreemptionTotal
			se.hasPreemptCum = true
		}
		return m.PreemptionsDelta
	}
	if m.PreemptionTotal <= 0 {
		return 0
	}
	if se.hasPreemptCum {
		d := m.PreemptionTotal - se.preemptCum
		if d < 0 {
			d = m.PreemptionTotal // 计数器复位：取新值，不产生负增量
		}
		se.preemptCum = m.PreemptionTotal
		return d
	}
	se.preemptCum = m.PreemptionTotal
	se.hasPreemptCum = true
	return 0
}

// recordNodePollFailed 在节点轮询失败时为其全部已知服务补记 gap 采样（缺失 != 零）。
func (s *aiHistoryStore) recordNodePollFailed(nodeID string, now time.Time) {
	if s == nil || nodeID == "" {
		return
	}
	nowUnix := now.Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen++
	for key, last := range s.lastSeen[nodeID] {
		if nowUnix-last > 10*60 {
			delete(s.lastSeen[nodeID], key)
			continue
		}
		se := s.data[key]
		if se == nil {
			continue
		}
		s.appendSample(se, aiHistSample{T: nowUnix, Gap: true})
	}
	s.persistLocked()
}

// appendSample 追加原始采样并把已收口的分钟/15 分钟开放桶折叠进环形缓冲（调用方持锁）。
// 开放桶用指针表示且随盘持久化：折叠只发生在窗口推进时，flush 不再触碰开放桶，
// 因此桶时间戳严格唯一（折叠后的桶 T 小于新开放桶 T）。
func (s *aiHistoryStore) appendSample(se *aiHistorySeries, samp aiHistSample) {
	se.Fine = append(se.Fine, samp)
	if len(se.Fine) > aiHistFineMaxSamples {
		se.Fine = se.Fine[len(se.Fine)-aiHistFineMaxSamples:]
	}
	minT := samp.T / aiHistMinBucketSec * aiHistMinBucketSec
	if se.MinOpen != nil && minT > se.MinOpen.T {
		se.Minute = append(se.Minute, *se.MinOpen)
		if len(se.Minute) > aiHistMinMaxBuckets {
			se.Minute = se.Minute[len(se.Minute)-aiHistMinMaxBuckets:]
		}
		se.MinOpen = nil
	}
	if se.MinOpen == nil {
		se.MinOpen = &aiHistBucket{T: minT}
	}
	se.MinOpen.fold(samp)

	coarseT := samp.T / aiHistCoarseBucketSec * aiHistCoarseBucketSec
	if se.CoarseOpen != nil && coarseT > se.CoarseOpen.T {
		se.Coarse = append(se.Coarse, *se.CoarseOpen)
		if len(se.Coarse) > aiHistCoarseMaxBuckets {
			se.Coarse = se.Coarse[len(se.Coarse)-aiHistCoarseMaxBuckets:]
		}
		se.CoarseOpen = nil
	}
	if se.CoarseOpen == nil {
		se.CoarseOpen = &aiHistBucket{T: coarseT}
	}
	se.CoarseOpen.fold(samp)

	// 淘汰超出保留窗口的数据。
	fineCutoff := samp.T - aiHistFineRetentionSec
	if len(se.Fine) > 0 && se.Fine[len(se.Fine)-1].T > fineCutoff {
		i := 0
		for i < len(se.Fine) && se.Fine[i].T < fineCutoff {
			i++
		}
		if i > 0 {
			se.Fine = se.Fine[i:]
		}
	}
	trimBuckets(&se.Minute, samp.T-aiHistMinRetentionSec)
	trimBuckets(&se.Coarse, samp.T-aiHistCoarseRetentionSec)
}

func trimBuckets(bs *[]aiHistBucket, cutoff int64) {
	if len(*bs) == 0 || (*bs)[len(*bs)-1].T <= cutoff {
		return
	}
	i := 0
	for i < len(*bs) && (*bs)[i].T < cutoff {
		i++
	}
	if i > 0 {
		*bs = (*bs)[i:]
	}
}

func (s *aiHistoryStore) evictLocked() {
	if len(s.data) <= aiHistMaxSeries {
		return
	}
	type entry struct {
		key string
		t   int64
	}
	entries := make([]entry, 0, len(s.data))
	for k, se := range s.data {
		entries = append(entries, entry{k, se.UpdatedAt})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].t < entries[j].t })
	for _, e := range entries {
		if len(s.data) <= aiHistMaxSeries {
			break
		}
		delete(s.data, e.key)
	}
}

// persistLocked 标记脏数据并按节流异步落盘（调用方持锁）。序列化与磁盘 I/O
// 在锁外进行：锁内仅构建不可变快照；落盘失败保留 dirty，等待下次节流重试。
func (s *aiHistoryStore) persistLocked() {
	s.dirty = true
	if s.path == "" || s.flushing {
		return
	}
	if time.Since(s.lastSave) < aiHistPersistEvery {
		return
	}
	s.flushing = true
	gen := s.gen
	s.writers.Add(1)
	go func() {
		defer s.writers.Done()
		s.writeSnapshot(gen)
	}()
}

// snapshotDocLocked 在持锁期间构建落盘文档的不可变快照（调用方持锁）。
func (s *aiHistoryStore) snapshotDocLocked() aiHistoryFileDoc {
	doc := aiHistoryFileDoc{Series: make(map[string]*aiHistorySeries, len(s.data))}
	for k, se := range s.data {
		if len(se.Fine) == 0 && len(se.Minute) == 0 && len(se.Coarse) == 0 &&
			se.MinOpen == nil && se.CoarseOpen == nil {
			continue
		}
		cp := *se
		cp.Fine = append([]aiHistSample(nil), se.Fine...)
		cp.Minute = append([]aiHistBucket(nil), se.Minute...)
		cp.Coarse = append([]aiHistBucket(nil), se.Coarse...)
		if se.MinOpen != nil {
			open := *se.MinOpen
			cp.MinOpen = &open
		}
		if se.CoarseOpen != nil {
			open := *se.CoarseOpen
			cp.CoarseOpen = &open
		}
		doc.Series[k] = &cp
	}
	return doc
}

// writeSnapshot 序列化快照并原子写盘；整段「marshal + writeFileAtomic」在
// persistMu 内串行执行：并发（含 Flush 同步路径）写入按获取锁的顺序落盘，
// 后发起的写入必然携带更新的数据，older async flush 不可能覆盖 newer Flush()。
// 成功后仅当期间无新采样（gen 未变）才清除 dirty，写盘期间的新采样保持 dirty
// 待下轮落盘。
func (s *aiHistoryStore) writeSnapshot(gen uint64) {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.mu.Lock()
	doc := s.snapshotDocLocked()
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
		}
	}
	s.mu.Unlock()
}

// Flush 供 Close 时强制落盘（同步执行）。先等待在途异步落盘结束（writers），
// 再同步写当前快照：Close 返回后不再有任何写盘活动，且同步写必然携带最新数据。
func (s *aiHistoryStore) Flush() {
	if s == nil {
		return
	}
	s.writers.Wait()
	s.mu.Lock()
	if s.path == "" || !s.dirty {
		s.mu.Unlock()
		return
	}
	s.flushing = true
	gen := s.gen
	s.mu.Unlock()
	s.writeSnapshot(gen)
}

// collectTieredSamples 收集序列在 [from, to) 内全部采样，按「原始层优先」的无损
// 分层算法（P1-08 / R5-E P1-06 / R6-A P1-01）：fine 原始采样优先使用（保留窗口内
// 最精确）；fine 覆盖不到的时段由 minute 桶补齐；minute 也覆盖不到的更早时段由
// coarse 桶补齐。层归属以「更细层实际覆盖区间」划界，任意非对齐偏移（如 +15s
// 相位）下保证 [from, to) 内每条物理采样恰好被计一次（无双计、无丢失）：
//   - fine 层：[from, to) 内全部原始采样，覆盖 [fineLo, fineHi]。
//   - minute 层：桶起点 T 落在 [minuteLo, min(to, minuteFineBound)) 的已收口桶
//     （含开放桶）。minuteFineBound = alignBucketUp(fineLo, 60)（fine 无覆盖时
//     +Inf）。跨越 fineLo 的边界桶（fineLo 落在桶内）整桶计入后，减去与 fine
//     重叠 [max(b.T, fineLo), min(b.T+60, fineHi+1)) 内的采样计数与加权和——这些
//     采样由 fine 层计入，桶只保留 fine 未覆盖的 remainder（如 :00 采样），fine
//     计入 :15/:30/:45；跨越窗口下界 from 的桶再按 fine 未覆盖时长比例扣除窗口外
//     部分（aiHistBucketProportionalOutside）。
//   - coarse 层：桶起点 T 落在 [coarseLo, min(to, coarseBound)) 的已收口桶（含
//     开放桶）。coarseBound 取更细层实际覆盖起点向上对齐到 15 分钟格点：有 minute
//     层时 minuteLo，否则 fineLo；均无时 +Inf。每个计入的 coarse 桶减去更细层覆盖
//     的采样：minute 覆盖 [minuteLo, minuteHi) 与桶范围 [b.T, b.T+900) 的重叠
//     （扣除落在重叠内的 minute 桶整桶累计），以及 minute 桶未覆盖（被驱逐）的
//     fine 采样（桶范围内 minute bucket 不在重叠内的 fine 采样）；再按 minute 未
//     覆盖时长比例扣除跨越窗口边界 [from, to) 的部分。这样跨越 minuteLo 或窗口
//     边界的 coarse 桶不会把更细层已覆盖的采样泄漏进当前窗口（如基线窗口吞掉
//     当前窗口的 9 条采样）。
//
// 开放桶（MinOpen/CoarseOpen）与已收口桶同等对待。每桶/采样按窗口起点 T 确定性
// 归属查询桶 i=(T-from)/step；调用方负责按各自聚合结构 fold（foldBucket/
// foldSample）。这是 queryAIHistory 与 aggregateWindow 共用的唯一分层算法，保证
// 两者对同一窗口的样本计数完全一致且无丢失、无双计。
func collectTieredSamples(se *aiHistorySeries, from, to int64,
	foldBucket func(aiHistBucket), foldSample func(aiHistSample)) {
	// fine 覆盖 [fineLo, fineHi]（含端点）；无原始层时为哨兵（fineLo=+Inf, fineHi=-Inf）。
	fineLo := int64(math.MaxInt64)
	fineHi := int64(math.MinInt64)
	if len(se.Fine) > 0 {
		fineLo = se.Fine[0].T
		fineHi = se.Fine[len(se.Fine)-1].T
	}
	// minute 覆盖 [minuteLo, minuteHi)：minuteHi 为开放桶右界（exclusive）。
	minuteLo := int64(math.MaxInt64)
	if len(se.Minute) > 0 {
		minuteLo = se.Minute[0].T
	}
	minuteHi := int64(math.MinInt64)
	if se.MinOpen != nil {
		minuteHi = se.MinOpen.T + aiHistMinBucketSec
	} else if len(se.Minute) > 0 {
		minuteHi = se.Minute[len(se.Minute)-1].T + aiHistMinBucketSec
	}

	// fine 层：全部落在 [from, to) 的原始采样。
	for _, samp := range se.Fine {
		if samp.T < from || samp.T >= to {
			continue
		}
		foldSample(samp)
	}

	// minute 层：计 fine 未完整覆盖的桶 [minuteLo, min(to, minuteFineBound))。
	// 跨越 fineLo 的边界桶整桶计入后减去 fine 重叠（aiHistBucketMinusFine）；跨越
	// 窗口下界 from 的桶再按 fine 未覆盖时长比例扣除 [b.T, from) 外的部分。
	minuteFineBound := alignBucketUp(fineLo, aiHistMinBucketSec)
	minuteTo := min64(to, minuteFineBound)
	foldMinute := func(b aiHistBucket) {
		eff := aiHistBucketMinusFine(se.Fine, b, fineLo, fineHi)
		// fine 覆盖范围（桶内）：[fineLo, fineHi+1)，clamp 到 [b.T, b.T+60]。
		hiExc := b.T + aiHistMinBucketSec
		if fineHi != math.MinInt64 {
			hiExc = fineHi + 1
		}
		fLo, fHi := aiHistClampCoverage(b.T, aiHistMinBucketSec, fineLo, hiExc)
		foldBucket(aiHistBucketProportionalOutside(eff, b.T, aiHistMinBucketSec, fLo, fHi, from, to))
	}
	for _, b := range se.Minute {
		if b.T >= minuteLo && b.T < minuteTo {
			foldMinute(b)
		}
	}
	if se.MinOpen != nil && se.MinOpen.T >= minuteLo && se.MinOpen.T < minuteTo {
		foldMinute(*se.MinOpen)
	}

	// coarse 层：计更细层未完整覆盖的桶 [coarseLo, min(to, coarseBound))。
	// coarseBound 取更细层实际覆盖起点向上对齐到 15 分钟格点：有 minute 层时
	// minuteLo，否则 fineLo；均无时 +Inf。每个计入的 coarse 桶减去更细层覆盖的
	// 采样（aiHistBucketMinusFiner），再按 minute 未覆盖时长比例扣除跨越窗口
	// 边界 [from, to) 的部分，防止泄漏双计。
	coarseLo := int64(math.MaxInt64)
	if len(se.Coarse) > 0 {
		coarseLo = se.Coarse[0].T
	}
	coarseBound := int64(math.MaxInt64)
	if minuteLo != math.MaxInt64 {
		coarseBound = alignBucketUp(minuteLo, aiHistCoarseBucketSec)
	} else if fineLo != math.MaxInt64 {
		coarseBound = alignBucketUp(fineLo, aiHistCoarseBucketSec)
	}
	coarseTo := min64(to, coarseBound)
	foldCoarse := func(b aiHistBucket) {
		eff := aiHistBucketMinusFiner(se, b, minuteLo, minuteHi, fineLo, fineHi)
		// minute 覆盖范围（桶内）：[minuteLo, minuteHi)，clamp 到 [b.T, b.T+900]。
		fLo, fHi := aiHistClampCoverage(b.T, aiHistCoarseBucketSec, minuteLo, minuteHi)
		foldBucket(aiHistBucketProportionalOutside(eff, b.T, aiHistCoarseBucketSec, fLo, fHi, from, to))
	}
	for _, b := range se.Coarse {
		if b.T >= coarseLo && b.T < coarseTo {
			foldCoarse(b)
		}
	}
	if se.CoarseOpen != nil && se.CoarseOpen.T >= coarseLo && se.CoarseOpen.T < coarseTo {
		foldCoarse(*se.CoarseOpen)
	}
}

// aiHistClampCoverage 把更细层覆盖区间 [lo, hiExc) clamp 到桶 [bT, bT+dur]：
// lo 超出桶右界时取桶右界，hiExc 超出桶右界时取桶右界、早于桶左界时取桶左界，
// 最终保证 bT <= fLo <= fHi <= bT+dur（无覆盖时 fLo == fHi）。
func aiHistClampCoverage(bT, dur, lo, hiExc int64) (int64, int64) {
	bEnd := bT + dur
	fLo := lo
	if fLo > bEnd {
		fLo = bEnd
	}
	fHi := hiExc
	if fHi > bEnd {
		fHi = bEnd
	}
	if fHi < bT {
		fHi = bT
	}
	if fHi < fLo {
		fHi = fLo
	}
	return fLo, fHi
}

// aiHistBucketProportionalOutside 把已减去更细层重叠的桶 eff 按「更细层未覆盖
// 时长中落在 [from, to) 之外」的比例缩减（clamp >=0）。桶 [b.T, b.T+dur) 中
// [fLo, fHi) 由更细层覆盖，未覆盖部分为 [b.T, fLo) ∪ [fHi, b.T+dur)；跨越窗口
// 边界 [from, to) 的桶，其边界外且更细层未覆盖的时长按比例扣除（均匀采样下
// 精确，非均匀采样下近似）。MaxTTFT/MaxGen 保留原值（查询层近似）。
func aiHistBucketProportionalOutside(eff aiHistBucket, bT, dur, fLo, fHi, from, to int64) aiHistBucket {
	bEnd := bT + dur
	// 未覆盖片段：[bT, fLo) 与 [fHi, bEnd)。
	var uncDur, outDur int64
	addFrag := func(lo, hi int64) {
		if hi <= lo {
			return
		}
		uncDur += hi - lo
		// 片段内落在 [from, to) 的时长。
		oLo, oHi := max64(lo, from), min64(hi, to)
		if oLo < oHi {
			outDur += (hi - lo) - (oHi - oLo)
		} else {
			outDur += hi - lo
		}
	}
	addFrag(bT, fLo)
	addFrag(fHi, bEnd)
	if uncDur <= 0 || outDur <= 0 {
		return eff
	}
	frac := float64(uncDur-outDur) / float64(uncDur) // 窗口内占比
	scale := func(v float64) float64 { return max0f(v * frac) }
	scaleI := func(v int) int { return max0i(int(float64(v)*frac + 0.5)) }
	out := eff
	out.N = scaleI(eff.N)
	out.Valid = scaleI(eff.Valid)
	out.Gaps = scaleI(eff.Gaps)
	out.SumGen = scale(eff.SumGen)
	out.SumPrompt = scale(eff.SumPrompt)
	out.SumTTFT = scale(eff.SumTTFT)
	out.SumTPOT = scale(eff.SumTPOT)
	out.SumE2E = scale(eff.SumE2E)
	out.SumQTime = scale(eff.SumQTime)
	out.SumPre = scale(eff.SumPre)
	out.SumPrefill = scale(eff.SumPrefill)
	out.SumKV = scale(eff.SumKV)
	out.SumPrefix = scale(eff.SumPrefix)
	out.RunSum = scaleI(eff.RunSum)
	out.WaitSum = scaleI(eff.WaitSum)
	return out
}

// aiHistBucketMinusFine 把分钟桶 b 减去与 fine 采样重叠的部分（各计数与加权和
// clamp >=0）。fine 覆盖 [fineLo, fineHi]；桶 [b.T, b.T+60) 与 fine 的重叠
// [max(b.T, fineLo), min(b.T+60, fineHi+1)) 内的采样从桶中扣除——这些采样由
// fine 层计入，桶只保留 fine 未覆盖的 remainder。MaxTTFT/MaxGen 保留桶原值
// （无法精确还原非重叠采样的最大值，查询层近似）。
func aiHistBucketMinusFine(fine []aiHistSample, b aiHistBucket, fineLo, fineHi int64) aiHistBucket {
	lo := max64(b.T, fineLo)
	hi := b.T + aiHistMinBucketSec
	if fineHi != math.MinInt64 && hi > fineHi+1 {
		hi = fineHi + 1
	}
	if lo >= hi {
		return b
	}
	var sub aiHistBucket
	for _, s := range fine {
		if s.T < lo {
			continue
		}
		if s.T >= hi {
			break
		}
		sub.fold(s)
	}
	return aiHistBucketSubtract(b, sub)
}

// aiHistBucketMinusFiner 把 coarse 桶 b 减去更细层覆盖的部分（clamp >=0）：
//   - minute 覆盖 [minuteLo, minuteHi) 与桶 [b.T, b.T+900) 的重叠 [mLo, mHi)：
//     扣除落在重叠内的 minute 桶整桶累计（这些采样由 minute 层计入）；
//   - minute 桶未覆盖（被驱逐）的 fine 采样：桶范围内 minute bucket
//     floor(T/60)*60 不在 [mLo, mHi) 内的 fine 采样（由 fine 层计入）。
//
// 这样跨越 minuteLo 或窗口边界 [from, to) 的 coarse 桶不会把更细层已覆盖的采样
// 泄漏进当前窗口。MaxTTFT/MaxGen 保留桶原值（查询层近似）。
func aiHistBucketMinusFiner(se *aiHistorySeries, b aiHistBucket, minuteLo, minuteHi, fineLo, fineHi int64) aiHistBucket {
	cStart := b.T
	cEnd := b.T + aiHistCoarseBucketSec
	var sub aiHistBucket
	// minute 桶重叠：[max(cStart, minuteLo), min(cEnd, minuteHi))。
	mLo := max64(cStart, minuteLo)
	mHi := min64(cEnd, minuteHi)
	if mLo < mHi {
		for _, mb := range se.Minute {
			if mb.T < mLo {
				continue
			}
			if mb.T >= mHi {
				break
			}
			mergeAIBuckets(&sub, mb)
		}
		if se.MinOpen != nil && se.MinOpen.T >= mLo && se.MinOpen.T < mHi {
			mergeAIBuckets(&sub, *se.MinOpen)
		}
	}
	// un-bucketed fine：桶范围内 minute 桶未覆盖的 fine 采样。
	if fineLo != math.MaxInt64 {
		for _, s := range se.Fine {
			if s.T < cStart {
				continue
			}
			if s.T >= cEnd {
				break
			}
			mbT := s.T / aiHistMinBucketSec * aiHistMinBucketSec
			if mbT >= mLo && mbT < mHi {
				continue // 已由 minute 桶整桶扣除
			}
			sub.fold(s)
		}
	}
	return aiHistBucketSubtract(b, sub)
}

// aiHistBucketSubtract 把 sub 从 b 扣除：各计数与加权和 clamp >=0（防负）。
// MaxTTFT/MaxGen 保留 b 原值（无法精确还原非重叠采样的最大值）。
func aiHistBucketSubtract(b, sub aiHistBucket) aiHistBucket {
	eff := b
	eff.N = max0i(b.N - sub.N)
	eff.Valid = max0i(b.Valid - sub.Valid)
	eff.Gaps = max0i(b.Gaps - sub.Gaps)
	eff.SumGen = max0f(b.SumGen - sub.SumGen)
	eff.SumPrompt = max0f(b.SumPrompt - sub.SumPrompt)
	eff.SumTTFT = max0f(b.SumTTFT - sub.SumTTFT)
	eff.SumTPOT = max0f(b.SumTPOT - sub.SumTPOT)
	eff.SumE2E = max0f(b.SumE2E - sub.SumE2E)
	eff.SumQTime = max0f(b.SumQTime - sub.SumQTime)
	eff.SumPre = max0f(b.SumPre - sub.SumPre)
	eff.SumPrefill = max0f(b.SumPrefill - sub.SumPrefill)
	eff.SumKV = max0f(b.SumKV - sub.SumKV)
	eff.SumPrefix = max0f(b.SumPrefix - sub.SumPrefix)
	eff.RunSum = max0i(b.RunSum - sub.RunSum)
	eff.WaitSum = max0i(b.WaitSum - sub.WaitSum)
	return eff
}

func max0i(v int) int {
	if v < 0 {
		return 0
	}
	return v
}

func max0f(v float64) float64 {
	if v < 0 {
		return 0
	}
	return v
}

// alignBucketUp 把时间戳 t 向上对齐到 bucketSec 格点（t 已对齐时原样返回；
// t=+Inf 时原样返回 +Inf，作为「无覆盖层」哨兵）。
func alignBucketUp(t, bucketSec int64) int64 {
	if t == math.MaxInt64 {
		return t
	}
	if r := t % bucketSec; r != 0 {
		return t + (bucketSec - r)
	}
	return t
}

// queryAIHistory 按 step 桶聚合若干序列在 [from,to] 区间的数据；三层采样来源由
// collectTieredSamples 无损划界（fine 优先 → minute 补 → coarse 补，无丢失无双计），
// 开放桶按已收口桶同等对待；空桶输出 gap 点（missing != zero）。
func (s *aiHistoryStore) queryAIHistory(nodeID, serviceID string, from, to int64, step int64) []aiHistoryPoint {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var series []*aiHistorySeries
	for _, se := range s.data {
		if nodeID != "" && se.NodeID != nodeID {
			continue
		}
		if serviceID != "" &&
			se.RecordID != serviceID &&
			se.Key != nodeID+"|"+serviceID &&
			!strings.HasSuffix(se.Key, "|"+serviceID) {
			continue
		}
		if se.UpdatedAt < from-step {
			continue
		}
		series = append(series, se)
	}
	sort.Slice(series, func(i, j int) bool { return series[i].Key < series[j].Key })

	// 点数与 handleAIHistory / aiHistoryScopedParams 同口径上界：输出点数
	// = floor((to-from)/step)+1，步长保证 ≥ ceil(range/(maxPoints-1)) 时点数
	// ≤ maxPoints；此处再收敛一次防御性上限（如 7d + step=300 的调用方）。
	nb := int((to-from)/step) + 1
	if nb > aiHistoryMaxPoints {
		nb = aiHistoryMaxPoints
	}
	accs := make([]aiHistAgg, nb)

	foldBucket := func(a *aiHistAgg, b aiHistBucket) {
		a.n += b.N
		a.valid += b.Valid
		a.gaps += b.Gaps
		a.genSum += b.SumGen
		a.promptSum += b.SumPrompt
		a.ttftSum += b.SumTTFT
		a.tpotSum += b.SumTPOT
		a.e2eSum += b.SumE2E
		a.qtimeSum += b.SumQTime
		a.prefillSum += b.SumPrefill
		a.kvSum += b.SumKV
		a.prefixSum += b.SumPrefix
		a.preemptSum += b.SumPre
		a.runSum += b.RunSum
		a.waitSum += b.WaitSum
		if b.MaxTTFT > a.maxTTFT {
			a.maxTTFT = b.MaxTTFT
		}
		a.seen = true
	}
	foldSample := func(a *aiHistAgg, samp aiHistSample) {
		a.n++
		a.seen = true
		if samp.Gap {
			a.gaps++
			return
		}
		if samp.Valid {
			a.valid++
		}
		a.genSum += samp.Gen
		a.promptSum += samp.Prompt
		a.ttftSum += samp.TTFT
		a.tpotSum += samp.TPOT
		a.e2eSum += samp.E2E
		a.qtimeSum += samp.QTime
		a.prefillSum += samp.Prefill
		a.kvSum += samp.KV
		a.prefixSum += samp.Prefix
		a.preemptSum += samp.Preempt
		a.runSum += samp.Run
		a.waitSum += samp.Wait
		if samp.TTFT > a.maxTTFT {
			a.maxTTFT = samp.TTFT
		}
	}

	for _, se := range series {
		collectTieredSamples(se, from, to,
			func(b aiHistBucket) {
				i := int((b.T - from) / step)
				if i >= 0 && i < nb {
					foldBucket(&accs[i], b)
				}
			},
			func(samp aiHistSample) {
				i := int((samp.T - from) / step)
				if i >= 0 && i < nb {
					foldSample(&accs[i], samp)
				}
			})
	}

	out := make([]aiHistoryPoint, 0, nb)
	for i := 0; i < nb; i++ {
		a := accs[i]
		pt := aiHistoryPoint{TimestampUnix: from + int64(i)*step}
		if !a.seen || a.n == 0 {
			pt.Gap = true
			out = append(out, pt)
			continue
		}
		pt.SampleCount = a.n
		pt.ValidSamples = a.valid
		pt.CoveragePct = round1(float64(a.valid) * 100 / float64(a.n))
		den := float64(a.n)
		if a.valid > 0 {
			vd := float64(a.valid)
			pt.AvgTTFTMs = round1(a.ttftSum / vd)
			pt.MaxTTFTMs = round1(a.maxTTFT)
			pt.AvgTPOTMs = round1(a.tpotSum / vd)
			pt.AvgE2EMs = round1(a.e2eSum / vd)
			pt.AvgPrefillMs = round1(a.prefillSum / vd)
			pt.AvgQueueMs = round1(a.qtimeSum / vd)
			pt.KVCachePct = round1(a.kvSum / vd)
			pt.PrefixHitPct = round1(a.prefixSum / vd)
		}
		pt.GenToksPerSec = round1(a.genSum / den)
		pt.PromptToksSec = round1(a.promptSum / den)
		pt.RunAvg = round1(float64(a.runSum) / den)
		pt.WaitAvg = round1(float64(a.waitSum) / den)
		pt.PreemptTotal = round1(a.preemptSum)
		if a.gaps > 0 && a.valid == 0 {
			pt.Gap = true
		}
		out = append(out, pt)
	}
	return out
}

// aiHistoryPoint 是查询层输出点。
type aiHistoryPoint struct {
	TimestampUnix int64   `json:"timestamp_unix"`
	SampleCount   int     `json:"sample_count"`
	ValidSamples  int     `json:"valid_samples"`
	CoveragePct   float64 `json:"coverage_pct"`
	Gap           bool    `json:"gap,omitempty"`
	AvgTTFTMs     float64 `json:"avg_ttft_ms,omitempty"`
	MaxTTFTMs     float64 `json:"max_ttft_ms,omitempty"`
	AvgTPOTMs     float64 `json:"avg_tpot_ms,omitempty"`
	AvgE2EMs      float64 `json:"avg_e2e_ms,omitempty"`
	AvgPrefillMs  float64 `json:"avg_prefill_ms,omitempty"`
	AvgQueueMs    float64 `json:"avg_queue_time_ms,omitempty"`
	GenToksPerSec float64 `json:"gen_toks_per_sec,omitempty"`
	PromptToksSec float64 `json:"prompt_toks_per_sec,omitempty"`
	RunAvg        float64 `json:"requests_running,omitempty"`
	WaitAvg       float64 `json:"requests_waiting,omitempty"`
	KVCachePct    float64 `json:"kv_cache_usage_pct,omitempty"`
	PrefixHitPct  float64 `json:"prefix_cache_hit_rate_pct,omitempty"`
	PreemptTotal  float64 `json:"preemption_total,omitempty"`
}

// aiHistAgg 是查询聚合中间态。
type aiHistAgg struct {
	n, valid, gaps                      int
	genSum, promptSum, ttftSum, tpotSum float64
	e2eSum, qtimeSum, prefillSum        float64
	kvSum, prefixSum, preemptSum        float64
	runSum, waitSum                     int
	maxTTFT                             float64
	seen                                bool
}

// round1AIHist 查询聚合输出用的 0.1 精度舍入（复用 ai_monitor.go 的 round1）。
