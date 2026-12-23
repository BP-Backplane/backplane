package master

// WP-05 持久化历史完整性：开放桶跨 flush/重启保留、桶时间戳唯一、保留上限确定性、
// 落盘失败保留 dirty、抢占累计计数器窗口增量。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestAIHistoryOpenBucketSurvivesFlushAndRestart(t *testing.T) {
	dir := t.TempDir()
	st := newAIHistoryStore(dir)
	defer st.Flush()
	// 两条采样落在同一分钟内，第三条进入下一分钟：flush 后开放桶必须随盘保留。
	base := time.Now().Add(-5 * time.Minute).Truncate(time.Minute)
	svc := protocol.AIServiceRecord{
		NodeID: "n1", ID: "docker:vllm", ContainerID: "cid1", Name: "vllm",
		Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, GenToksPerSec: 10, AvgTTFTMs: 20},
	}
	st.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base)
	st.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(10*time.Second))
	st.Flush()

	raw, err := os.ReadFile(filepath.Join(dir, aiHistFile))
	if err != nil {
		t.Fatalf("read persisted file: %v", err)
	}
	var doc aiHistoryFileDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	se := doc.Series["n1|docker:cid1"]
	if se == nil {
		t.Fatal("series missing in persisted doc")
	}
	if se.MinOpen == nil {
		t.Fatalf("open minute bucket must persist across flush: %+v", se)
	}
	if se.MinOpen.T != base.Unix()/60*60 {
		t.Fatalf("open bucket window mismatch: %+v", se.MinOpen)
	}

	// 重启后开放桶继续累计，且不与已收口桶产生重复时间戳。
	st2 := newAIHistoryStore(dir)
	defer st2.Flush()
	se2 := st2.data["n1|docker:cid1"]
	if se2 == nil || se2.MinOpen == nil {
		t.Fatal("open bucket lost across restart")
	}
	if se2.MinOpen.N != 2 {
		t.Fatalf("open bucket sample count after restart: %+v", se2.MinOpen)
	}
	st2.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, base.Add(20*time.Second))
	if se2.MinOpen == nil || se2.MinOpen.N != 3 {
		t.Fatalf("open bucket must keep accumulating after restart: %+v", se2.MinOpen)
	}
	assertUniqueBucketTimestamps(t, se2.Minute)
}

func assertUniqueBucketTimestamps(t *testing.T, bs []aiHistBucket) {
	t.Helper()
	for i := 1; i < len(bs); i++ {
		if bs[i].T <= bs[i-1].T {
			t.Fatalf("bucket timestamps not unique/increasing at %d: %d then %d", i, bs[i-1].T, bs[i].T)
		}
	}
}

func TestAIHistoryRetentionCapsAndUniqueTimestamps(t *testing.T) {
	st := newAIHistoryStore("")
	now := time.Now().Unix()
	minT := now / aiHistMinBucketSec * aiHistMinBucketSec
	se := &aiHistorySeries{NodeID: "n1", Key: "n1|docker:x", MinOpen: &aiHistBucket{T: minT - aiHistMinBucketSec, N: 1}}
	// 超量分钟桶（全部早于 minT）与超量原始采样：appendSample 收口开放桶时必须确定性截断到上限。
	for i := 0; i < aiHistMinMaxBuckets+60; i++ {
		ts := minT - 2*aiHistMinBucketSec - int64(aiHistMinMaxBuckets+59-i)*aiHistMinBucketSec
		se.Minute = append(se.Minute, aiHistBucket{T: ts, N: 1})
	}
	for i := 0; i < aiHistFineMaxSamples+50; i++ {
		se.Fine = append(se.Fine, aiHistSample{T: now - int64(aiHistFineMaxSamples-i)*15, Valid: true})
	}
	samp := aiHistSample{T: now, Valid: true, Gen: 5}
	st.appendSample(se, samp)
	if len(se.Minute) > aiHistMinMaxBuckets {
		t.Fatalf("minute buckets not capped: %d", len(se.Minute))
	}
	if len(se.Fine) > aiHistFineMaxSamples {
		t.Fatalf("fine samples not capped: %d", len(se.Fine))
	}
	assertUniqueBucketTimestamps(t, se.Minute)

	// 加载归一化：旧版 flush 折叠产物（开放桶与末桶同窗）必须合并去重。
	se2 := &aiHistorySeries{
		Minute:  []aiHistBucket{{T: 600, N: 1}, {T: 660, N: 2}},
		MinOpen: &aiHistBucket{T: 660, N: 1, SumGen: 7},
	}
	normalizeLoadedSeries(se2)
	if se2.MinOpen != nil {
		t.Fatal("duplicate open bucket must merge into last closed bucket")
	}
	if len(se2.Minute) != 2 || se2.Minute[1].N != 3 || se2.Minute[1].SumGen != 7 {
		t.Fatalf("merge mismatch: %+v", se2.Minute)
	}
}

func TestAIHistoryPersistFailureKeepsDirty(t *testing.T) {
	dir := t.TempDir()
	st := newAIHistoryStore(dir)
	defer st.Flush()
	// blocker 是普通文件，MkdirAll(dir/blocker) 必然失败 → 落盘报错。
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	st.path = filepath.Join(blocker, "ai-history.json")
	svc := protocol.AIServiceRecord{NodeID: "n1", ID: "d", ContainerID: "c", Metrics: &protocol.AIMetricsSnapshot{SampleValid: true}}
	st.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, time.Now())
	st.Flush()
	st.mu.Lock()
	dirty := st.dirty
	st.mu.Unlock()
	if !dirty {
		t.Fatal("dirty must be retained when persistence fails")
	}
}

func TestAIPreemptSampleDeltaWindows(t *testing.T) {
	st := newAIHistoryStore("")
	now := time.Now()
	mk := func(cum float64, delta float64) protocol.AIServiceRecord {
		return protocol.AIServiceRecord{
			NodeID: "n1", ID: "d", ContainerID: "c",
			Metrics: &protocol.AIMetricsSnapshot{SampleValid: true, PreemptionTotal: cum, PreemptionsDelta: delta},
		}
	}
	svc := mk(0, 0)
	st.recordSnapshot("n1", []protocol.AIServiceRecord{svc}, now)
	se := st.data["n1|docker:c"]
	if se == nil {
		t.Fatal("series missing")
	}
	// 首条累计观测记 0 增量（无基线不产生尖刺）。
	if se.Fine[0].Preempt != 0 {
		t.Fatalf("first cumulative observation must record 0 delta, got %v", se.Fine[0].Preempt)
	}
	// 常量累计计数器 → 0 新增抢占。
	st.recordSnapshot("n1", []protocol.AIServiceRecord{mk(100, 0)}, now.Add(15*time.Second))
	if se.Fine[1].Preempt != 0 {
		t.Fatalf("constant counter must yield 0 delta, got %v", se.Fine[1].Preempt)
	}
	// 累计增长 → 差值。
	st.recordSnapshot("n1", []protocol.AIServiceRecord{mk(150, 0)}, now.Add(30*time.Second))
	if se.Fine[2].Preempt != 50 {
		t.Fatalf("expected delta 50, got %v", se.Fine[2].Preempt)
	}
	// 计数器复位 → 取新值，不为负。
	st.recordSnapshot("n1", []protocol.AIServiceRecord{mk(10, 0)}, now.Add(45*time.Second))
	if se.Fine[3].Preempt != 10 {
		t.Fatalf("reset must yield new value as delta, got %v", se.Fine[3].Preempt)
	}
	// Agent 上报窗口增量时优先使用。
	st.recordSnapshot("n1", []protocol.AIServiceRecord{mk(999, 7)}, now.Add(60*time.Second))
	if se.Fine[4].Preempt != 7 {
		t.Fatalf("agent delta must win, got %v", se.Fine[4].Preempt)
	}
}
