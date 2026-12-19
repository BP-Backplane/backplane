package master

// S5 · Master 侧有界加速卡观测环：按 (节点, 设备) 保存真实 GPU/NPU 观测
// （时间戳、显存、温度），供诊断关联使用。数据只来自成功 AI 轮询的
// AIServicesSnapshot.GPUs，或轮询缺失时的拓扑报告回退（回退观测必须使用
// NodeTopologyReport.CollectedAt 作为时间戳，绝不重新打上新时间戳；陈旧回退
// 观测由诊断侧的邻近窗口自然排除）。Master 重启后历史为空，证据不足时诊断
// 侧自动跳过关联，绝不捏造。

import (
	"strconv"
	"sync"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const (
	aiAccelRetentionSec = 30 * 60 // 30 分钟保留
	aiAccelMaxPerDevice = 360     // 每设备最多 360 条观测
)

// aiAccelObs 是一条加速卡观测（只存诊断所需字段）。topoFallback 标记该观测来自
// 拓扑报告回退而非新鲜 AI 轮询。
type aiAccelObs struct {
	T            int64   `json:"t"`
	Index        int     `json:"i,omitempty"`
	MemUsedMB    uint64  `json:"mu,omitempty"`
	MemTotalMB   uint64  `json:"mt,omitempty"`
	TempC        float64 `json:"tc,omitempty"`
	TopoFallback bool    `json:"tf,omitempty"`
}

// aiAcceleratorHistory 是按节点/设备组织的观测环集合。
type aiAcceleratorHistory struct {
	mu    sync.Mutex
	nodes map[string]map[string]*aiAccelRing // nodeID -> deviceKey -> ring
}

type aiAccelRing struct {
	obs []aiAccelObs
}

func newAIAcceleratorHistory() *aiAcceleratorHistory {
	return &aiAcceleratorHistory{nodes: make(map[string]map[string]*aiAccelRing)}
}

// aiAccelDeviceKey 计算设备身份：优先 (vendor, BDF)，缺 BDF 时回退 (vendor, index)。
func aiAccelDeviceKey(g protocol.GPUDynamicMetric) string {
	vendor := g.Vendor
	if vendor == "" {
		vendor = "unknown"
	}
	if g.BDF != "" {
		return vendor + "|" + g.BDF
	}
	return vendor + "|#" + strconv.Itoa(g.Index)
}

// record 记录一批 GPU 观测。ts 为观测时间戳（新鲜轮询用轮询时刻；拓扑回退用
// CollectedAt）。同一设备同一时间戳的重复回退不重复入环。
func (h *aiAcceleratorHistory) record(nodeID string, gpus []protocol.GPUDynamicMetric, ts int64, topoFallback bool) {
	if h == nil || nodeID == "" || len(gpus) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	devs := h.nodes[nodeID]
	if devs == nil {
		devs = make(map[string]*aiAccelRing)
		h.nodes[nodeID] = devs
	}
	for _, g := range gpus {
		if g.MemTotalMB == 0 && g.TempC == 0 {
			continue // 无任何诊断所需字段的观测不入环
		}
		key := aiAccelDeviceKey(g)
		ring := devs[key]
		if ring == nil {
			ring = &aiAccelRing{}
			devs[key] = ring
		}
		if n := len(ring.obs); n > 0 && ring.obs[n-1].T == ts {
			continue // 重复时间戳（如同一份陈旧拓扑报告被反复回退）不重复记录
		}
		ring.obs = append(ring.obs, aiAccelObs{T: ts, Index: g.Index, MemUsedMB: g.MemUsedMB, MemTotalMB: g.MemTotalMB, TempC: g.TempC, TopoFallback: topoFallback})
		// 保留限制：30 分钟 / 360 条。
		cutoff := ts - aiAccelRetentionSec
		start := 0
		for start < len(ring.obs) && ring.obs[start].T < cutoff {
			start++
		}
		if start > 0 {
			ring.obs = append([]aiAccelObs(nil), ring.obs[start:]...)
		}
		if len(ring.obs) > aiAccelMaxPerDevice {
			ring.obs = append([]aiAccelObs(nil), ring.obs[len(ring.obs)-aiAccelMaxPerDevice:]...)
		}
	}
}

// evidence 返回节点在 [now-retention, now] 内的全部加速卡观测（转为诊断证据）。
func (h *aiAcceleratorHistory) evidence(nodeID string, now int64) []acceleratorEvidence {
	if h == nil || nodeID == "" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	devs := h.nodes[nodeID]
	if devs == nil {
		return nil
	}
	cutoff := now - aiAccelRetentionSec
	var out []acceleratorEvidence
	for key, ring := range devs {
		vendor, bdf := splitAccelKey(key)
		for _, o := range ring.obs {
			if o.T < cutoff || o.T > now {
				continue
			}
			out = append(out, acceleratorEvidence{
				NodeID: nodeID, Vendor: vendor, BDF: bdf, Index: o.Index,
				Timestamp: o.T, MemUsedMB: o.MemUsedMB, MemTotalMB: o.MemTotalMB, TempC: o.TempC,
			})
		}
	}
	return out
}

// splitAccelKey 还原设备 key 中的 vendor/BDF（index 回退形态 BDF 为空）。
func splitAccelKey(key string) (vendor, bdf string) {
	for i := 0; i < len(key); i++ {
		if key[i] == '|' {
			return key[:i], key[i+1:]
		}
	}
	return key, ""
}
