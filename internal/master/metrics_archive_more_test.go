package master

// compactMetricsArchive 分支补充：跨多个 15 分钟桶的聚合切换、纯旧数据尾部
// flush、细留存边界内的原始样本直通。纯函数表驱动测试。

import (
	"testing"
)

func TestCompactMetricsArchiveBucketTransitions(t *testing.T) {
	// 常量：metricRollupSec=900，metricFineRetentionSec=86400。
	const now = int64(200000)
	const retention = int64(7 * 24 * 3600)

	samples := []HostMetricSample{
		{TS: 1000, CPUPct: 10},      // 桶 900
		{TS: 1700, CPUPct: 20},      // 桶 900（均值 15）
		{TS: 5000, CPUPct: 30},      // 桶 4500（与 900 不连续 → 触发桶切换 flush）
		{TS: 5100, CPUPct: 40},      // 桶 4500（均值 35）
		{TS: now - 100, CPUPct: 50}, // 细留存边界内直通
		{TS: now - 50, CPUPct: 60},  // 细留存边界内直通
	}
	got := compactMetricsArchive(samples, now, retention)

	// 期望：桶900聚合、桶4500聚合、两个原始样本。
	if len(got) != 4 {
		t.Fatalf("expected 4 samples, got %d: %+v", len(got), got)
	}
	if got[0].TS != 900 || got[0].CPUPct != 15 {
		t.Errorf("bucket 900 mismatch: %+v", got[0])
	}
	if got[1].TS != 4500 || got[1].CPUPct != 35 {
		t.Errorf("bucket 4500 mismatch: %+v", got[1])
	}
	if got[2].TS != now-100 || got[3].TS != now-50 {
		t.Errorf("fine-retention samples must pass through: %+v", got[2:])
	}
}

func TestCompactMetricsArchiveFlushesTailBucket(t *testing.T) {
	// 全部样本位于细留存边界之前：循环结束后仍需 flush 最后一个桶。
	const now = int64(200000)
	const retention = int64(7 * 24 * 3600)

	samples := []HostMetricSample{
		{TS: 1000, CPUPct: 10},
		{TS: 1700, CPUPct: 30},
	}
	got := compactMetricsArchive(samples, now, retention)
	if len(got) != 1 || got[0].TS != 900 || got[0].CPUPct != 20 {
		t.Fatalf("tail bucket flush mismatch: %+v", got)
	}
}

func TestCompactMetricsArchiveDropsTooOldSamples(t *testing.T) {
	// retention 收紧后，早于 oldest（向上取整到桶边界）的样本被丢弃。
	const now = int64(200000)
	const retention = int64(5000) // oldest = 195000 → 对齐后 195300? 取整向上：(195000+899)/900*900

	samples := []HostMetricSample{
		{TS: 1000, CPUPct: 10},   // 远早于 oldest → 丢弃
		{TS: 195300, CPUPct: 20}, // oldest 对齐边界
		{TS: now - 10, CPUPct: 30},
	}
	got := compactMetricsArchive(samples, now, retention)
	for _, s := range got {
		if s.TS == 1000 {
			t.Fatalf("too-old sample retained: %+v", got)
		}
	}
	if len(got) == 0 {
		t.Fatal("expected at least the fine-retention sample")
	}
}
