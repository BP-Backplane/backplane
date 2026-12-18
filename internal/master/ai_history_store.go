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
// 分层算法（P1-08 / R5-E P1-06）：fine 原始采样优先使用（保留窗口内最精确）；
// fine 覆盖不到的时段由 minute 桶补齐；minute 也覆盖不到的更早时段由 coarse 桶
// 补齐。层归属以「更细层实际覆盖起点」对齐到桶格点划界，任意非对齐偏移（如
// +15s 相位）下保证 [from, to) 内每条物理采样恰好被计一次（无双计、无丢失）：
//   - fine 层：[from, to) 内全部原始采样；
//   - minute 层：桶起点 T 落在 [minuteLo, min(to, minuteFineBound)) 的已收口桶
//     （含开放桶）。minuteFineBound = min(查询上界, max(查询下界, fine 覆盖桶起点
//     向上对齐到分钟格点))——fine 无覆盖时取查询上界（minute 全计）；对齐界 ≤ 查询
//     下界时取查询下界（fine 覆盖整个窗口，minute 全跳）；对齐界在窗口内部时只计
//     fine 未覆盖的桶（对齐界之后的桶整桶被 fine 完整覆盖，跳过避免双计）。
//   - coarse 层：桶起点 T 落在 [coarseLo, min(to, coarseBound)) 的已收口桶（含
//     开放桶）。coarseBound 取更细层实际覆盖起点向上对齐到 15 分钟格点：有 minute
//     层时 minuteLo（minute 覆盖 [minuteLo, minuteFineBound)），否则 fineLo（fine
//     覆盖 [from, to)）。对齐界之后的 15 分钟桶与更细层覆盖完全重叠，全部跳过。
//
// 开放桶（MinOpen/CoarseOpen）与已收口桶同等对待。每桶/采样按窗口起点 T 确定性
// 归属查询桶 i=(T-from)/step；调用方负责按各自聚合结构 fold（foldBucket/
// foldSample）。这是 queryAIHistory 与 aggregateWindow 共用的唯一分层算法，保证
// 两者对同一窗口的样本计数完全一致且无丢失、无双计。
func collectTieredSamples(se *aiHistorySeries, from, to int64,
	foldBucket func(aiHistBucket), foldSample func(aiHistSample)) {
	// fine 覆盖起点：最老 fine 采样时间戳；无原始层时为 +Inf。
	fineLo := int64(math.MaxInt64)
	if len(se.Fine) > 0 {
		fineLo = se.Fine[0].T
	}
	// minuteFineBound：fine 覆盖桶起点向上对齐到分钟格点（fine 无覆盖时为 +Inf）。
	// 桶起点 >= 该界时整桶已被 fine 完整覆盖，跳过避免双计。
	minuteFineBound := alignBucketUp(fineLo, aiHistMinBucketSec)
	minuteLo := int64(math.MaxInt64)
	if len(se.Minute) > 0 {
		minuteLo = se.Minute[0].T
	}
	coarseLo := int64(math.MaxInt64)
	if len(se.Coarse) > 0 {
		coarseLo = se.Coarse[0].T
	}

	// fine 层：全部落在 [from, to) 的原始采样。
	for _, samp := range se.Fine {
		if samp.T < from || samp.T >= to {
			continue
		}
		foldSample(samp)
	}

	// minute 层：只计 fine 未覆盖的桶 [max(from, minuteLo), min(to, minuteFineBound))。
	// from 下界防早于查询窗口的桶越界计入；minuteFineBound 对齐界超出窗口时取窗口上界。
	minuteFrom := max64(from, minuteLo)
	minuteTo := min64(to, minuteFineBound)
	for _, b := range se.Minute {
		if b.T < minuteFrom || b.T >= minuteTo {
			continue
		}
		foldBucket(b)
	}
	if se.MinOpen != nil && se.MinOpen.T >= minuteFrom && se.MinOpen.T < minuteTo {
		foldBucket(*se.MinOpen)
	}

	// coarse 层：只计更细层未覆盖的桶 [max(from, coarseLo), min(to, coarseBound))。
	// coarseBound 取更细层实际覆盖起点向上对齐到 15 分钟格点：有 minute 层时
	// minuteLo（minute 覆盖 [minuteLo, minuteFineBound)），否则 fineLo（fine 覆盖
	// [from, to)）；均无时 +Inf。对齐界之后的桶与更细层覆盖完全重叠，全部跳过。
	coarseBound := int64(math.MaxInt64)
	if minuteLo != math.MaxInt64 {
		coarseBound = alignBucketUp(minuteLo, aiHistCoarseBucketSec)
	} else if fineLo != math.MaxInt64 {
		coarseBound = alignBucketUp(fineLo, aiHistCoarseBucketSec)
	}
	coarseFrom := max64(from, coarseLo)
	coarseTo := min64(to, coarseBound)
	for _, b := range se.Coarse {
		if b.T < coarseFrom || b.T >= coarseTo {
			continue
		}
		foldBucket(b)
	}
	if se.CoarseOpen != nil && se.CoarseOpen.T >= coarseFrom && se.CoarseOpen.T < coarseTo {
		foldBucket(*se.CoarseOpen)
	}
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
