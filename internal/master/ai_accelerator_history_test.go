package master

// S5 · 加速卡观测环测试：保留窗口、每设备条数上限、设备身份键（BDF 优先/
// index 回退）、同时间戳去重、证据窗口过滤与拓扑回退标记。

import (
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestAIAccelDeviceKey(t *testing.T) {
	if k := aiAccelDeviceKey(protocol.GPUDynamicMetric{Vendor: "nvidia", Index: 0, BDF: "0000:aa:00.0"}); k != "nvidia|0000:aa:00.0" {
		t.Fatalf("bdf key wrong: %q", k)
	}
	if k := aiAccelDeviceKey(protocol.GPUDynamicMetric{Vendor: "huawei", Index: 2}); k != "huawei|#2" {
		t.Fatalf("index fallback key wrong: %q", k)
	}
	if k := aiAccelDeviceKey(protocol.GPUDynamicMetric{Index: 1}); k != "unknown|#1" {
		t.Fatalf("unknown vendor key wrong: %q", k)
	}
}

func TestAIAccelRingRetentionAndCap(t *testing.T) {
	h := newAIAcceleratorHistory()
	now := int64(1700000000)
	gpus := []protocol.GPUDynamicMetric{{Vendor: "nvidia", Index: 0, BDF: "0000:aa:00.0", MemUsedMB: 1000, MemTotalMB: 2000, TempC: 50}}
	// 每 15s 一条，连续 400 条（超过 360 上限与 30 分钟保留）。
	for i := 0; i < 400; i++ {
		h.record("n1", gpus, now-int64(399-i)*15, false)
	}
	evs := h.evidence("n1", now)
	if len(evs) != 121 { // 30min/15s = 120 条在窗内 + 当前时刻 1 条
		t.Fatalf("expected 121 observations in window, got %d", len(evs))
	}
	for _, e := range evs {
		if e.Timestamp < now-aiAccelRetentionSec {
			t.Fatalf("stale observation kept: %+v", e)
		}
	}
}

func TestAIAccelRingSameTimestampDedup(t *testing.T) {
	h := newAIAcceleratorHistory()
	now := int64(1700000000)
	gpus := []protocol.GPUDynamicMetric{
		{Vendor: "nvidia", Index: 0, BDF: "0000:aa:00.0", MemUsedMB: 1000, MemTotalMB: 2000, TempC: 50},
		{Vendor: "huawei", Index: 2, MemUsedMB: 3000, MemTotalMB: 4000, TempC: 60}, // 无 BDF：index 回退
	}
	h.record("n1", gpus, now, false)
	// 同一时间戳重复记录（同一份陈旧拓扑报告被反复回退）不重复入环。
	h.record("n1", gpus[:1], now, true)
	h.record("n1", gpus, now, true)
	evs := h.evidence("n1", now)
	if len(evs) != 2 {
		t.Fatalf("expected 2 device observations, got %+v", evs)
	}
	// index 回退设备证据带正确 Index。
	var huaweiIdx int = -1
	for _, e := range evs {
		if e.Vendor == "huawei" {
			huaweiIdx = e.Index
		}
	}
	if huaweiIdx != 2 {
		t.Fatalf("index fallback lost: %+v", evs)
	}
}

func TestAIAccelRingEmptyObservationSkipped(t *testing.T) {
	h := newAIAcceleratorHistory()
	now := int64(1700000000)
	h.record("n1", []protocol.GPUDynamicMetric{{Vendor: "nvidia", Index: 0}}, now, false)
	if len(h.evidence("n1", now)) != 0 {
		t.Fatal("empty observation must not be recorded")
	}
	// 空节点/空批次安全。
	h.record("", gpusFixture(), now, false)
	if len(h.evidence("nope", now)) != 0 {
		t.Fatal("unknown node must have no evidence")
	}
}

func gpusFixture() []protocol.GPUDynamicMetric {
	return []protocol.GPUDynamicMetric{{Vendor: "nvidia", Index: 0, BDF: "x", MemUsedMB: 1, MemTotalMB: 2, TempC: 3}}
}

func TestAIAccelEvidenceWindowFilter(t *testing.T) {
	h := newAIAcceleratorHistory()
	now := int64(1700000000)
	gpus := []protocol.GPUDynamicMetric{{Vendor: "nvidia", Index: 0, BDF: "0000:aa:00.0", MemUsedMB: 1000, MemTotalMB: 2000, TempC: 50}}
	h.record("n1", gpus, now-aiAccelRetentionSec-10, false) // 窗外
	h.record("n1", gpus, now-10, false)                     // 窗内
	h.record("n1", gpus, now+10, false)                     // 未来（now 之后）
	evs := h.evidence("n1", now)
	if len(evs) != 1 || evs[0].Timestamp != now-10 {
		t.Fatalf("window filter wrong: %+v", evs)
	}
}
