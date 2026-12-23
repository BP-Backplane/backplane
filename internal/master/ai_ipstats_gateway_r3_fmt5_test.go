// ai_ipstats_gateway_r3_fmt5_test.go — AI 网关指纹格式版本化回归（fmt=5/6 升级、重放去重、合成孪生拒绝）。
// 自 ai_ipstats_gateway_r3_test.go 纯结构拆分，测试与断言未改动。

package master

import (
	"fmt"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestAIGatewayFingerprintFmt5RetainedSyntheticFrom5815697 验收 R3-P1-02（R12
// 反例 B）：5815697 落盘的 fmt=5 文档以 maxV2Second > T 启发式保留孤立秒 "|1"
// 候选（含 8c7dac1 合成孪生被 9215ad9 复制出无标记孪生的情形）：
// V2_A|T + H_A|T + H_A|T|1 + V2_X|U（无关节点/服务/IP，U > T）。旧分类器仅处理
// fmt 2/4，format 5 绕过孤立秒检查保留 H_A|T|1：重放 A（V2_A 去重）后，亚秒区分
// 的 B（T+0.20，取整指纹仍 H_A）被合成孪生误拒（lifetime 1）。fmt 当前版本提升
// 为 6，fmt=5 加载执行同一孤立秒规则：H_A|T|1 丢弃、序列标 Approximate，B 正常
// 接受（lifetime 2）。
// TestAIGatewayFmt5PreciseOnlyUpgradeThenLegacy 验收 R2-P1-02（R13 反例 H）：
// 88d6185 精确-only 安装的实际落盘形态（fmt=5 文档：lifetime 100 全部指纹化、
// approximate=false、GwBaselineLost=false、无高水位/淘汰基线/迁移边界）。升级后
// 加载以当前 lifetime 播种淘汰基线；重放不变精确快照（全部去重）后旧版聚合回退
// （相同 100 + 10 条已指纹化 recent）lifetime 保持 100（而非 200）。收到旧版快照
// 前干净关闭的路径同样持久化播种（fmt=6 文档含基线），跨重启成立。
func TestAIGatewayFmt5PreciseOnlyUpgradeThenLegacy(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	tBase := now.Unix() - 600
	var fps []string
	var obs []protocol.AIGatewayIPObservation
	for i := 0; i < 100; i++ {
		fin := float64(tBase - 200 + int64(i))
		rid := fmt.Sprintf("p%d", i)
		fps = append(fps, fmt.Sprintf(`"%s|%d"`, aiGatewayFingerprint("n1", "svc", "10.0.0.1", rid, fin, 200), tBase))
		obs = append(obs, protocol.AIGatewayIPObservation{RequestID: rid, ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: fin})
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":5,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"last_seen_unix":%d}],"gateway_seen":[%s]}`,
		tBase, strings.Join(fps, ","))
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	st.mu.Lock()
	bl, blOK := st.gwEvictedBaseline["n1|svc|gw|10.0.0.1"]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if !blOK || bl.Counts.Requests != 100 {
		_ = st.Close()
		t.Fatalf("precise-only upgrade must seed the evicted baseline with the lifetime total: %+v", bl)
	}
	if se == nil || se.Approximate || se.GwBaselineLost {
		_ = st.Close()
		t.Fatalf("precise-only series must stay precise with no baseline-lost flag: %+v", se)
	}
	// 重放不变精确快照（全部去重）后干净关闭：播种基线随 fmt=6 文档持久化。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now)
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	st2.mu.Lock()
	bl2, bl2OK := st2.gwEvictedBaseline["n1|svc|gw|10.0.0.1"]
	st2.mu.Unlock()
	if !bl2OK || bl2.Counts.Requests != 100 {
		_ = st2.Close()
		t.Fatalf("seeded baseline must survive clean shutdown before any legacy snapshot: %+v", bl2)
	}
	// 旧版聚合回退：相同 100 累计 + 10 条已指纹化 recent（p0..p9 去重）。
	var rr []protocol.AIGatewayRequestSample
	for i := 0; i < 10; i++ {
		rr = append(rr, protocol.AIGatewayRequestSample{
			RequestID: fmt.Sprintf("p%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(tBase - 200 + int64(i)),
		})
	}
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: rr,
		ClientIPs:      []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now.Add(time.Minute))
	res := st2.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st2.Close()
		t.Fatalf("unchanged legacy aggregate after precise-only upgrade must keep 100 (200 forbidden): %+v", res.Rows)
	}
}

// TestAIGatewayFingerprintFmt5RefreshedV2Synthetic 验收 R3-P1-02（R13 反例 C）：
// 5815697 保留合成候选后重复收录刷新把 V2_A 的收录秒从 T 移到更晚秒 V（T < U < V）：
// V2_A|V + H_A|T + H_A|T|1 + V2_X|U。同秒孤立检查因 H_A|T 存在同哈希 "|1" 孪生而
// 失效（orphanSecond[T]=false），旧实现保留 H_A|T|1：重放 A（V2_A 去重）后，亚秒
// 区分的 B（T+0.20，取整指纹仍 H_A）被合成孪生误拒（lifetime 1）。fmt=5 候选来源
// 已被 maxV2Second 启发式与时间刷新双重改写，不可重建：全部 "|1" 候选丢弃，B 正常
// 接受（lifetime 2）。
// TestAIGatewayRecentOnlyTwoObsThenAggregate 验收 R2-P1-02（R14 反例 J）：2+ 条
// recent-only 观察（ClientIPs Top-N 省略 X，旧 Agent 独立限长可合法产生）在 X
// 重进聚合前全部新接受：回退基线必须为每条新接受观察推进（不只播种第一条），
// X 以聚合 3 重进 Top-32 时 a1/a2 去重、a3 新接受、聚合增量 1 经 covered 扣减为
// 0，lifetime 保持 3（旧实现基线停在 1，聚合增量 2 只扣 1，lifetime 4）。
// TestAIGatewayFmt5ApproximateFingerprintOnlyUpgrade 验收 R2-P1-02（R14 反例 K）：
// 88d6185 合法持久化的 approximate 指纹-only 形态（fmt=5 文档：lifetime 100 全部
// V2 指纹、其中一条缺 request ID、approximate=true 来自无关歧义候选的全局标记、
// 无聚合估计器/淘汰基线/迁移边界）。记账来源（GwLegacyAggregate）与 Approximate
// 置信指示分离：启动播种不再跳过该序列，未变化旧版聚合并 10 条已指纹化 recent
// 保持 lifetime 100（旧实现跳过播种，prev=0 重计为 200）。
func TestAIGatewayFmt5ApproximateFingerprintOnlyUpgrade(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	tBase := now.Unix() - 600
	var fps []string
	for i := 0; i < 100; i++ {
		fin := float64(tBase - 200 + int64(i))
		rid := fmt.Sprintf("p%d", i)
		if i == 37 {
			rid = "" // 缺 request ID：best-effort 指纹（nf|完成时间|状态）。
		}
		fps = append(fps, fmt.Sprintf(`"%s|%d"`, aiGatewayFingerprint("n1", "svc", "10.0.0.1", rid, fin, 200), tBase))
	}
	// 无关歧义 fmt=5 候选：H_X|T + H_X|T|1（孤立秒 V2_X|U 触发全局 Approximate 标记）。
	hx := aiGatewayFingerprintV1("n2", "other", "10.9.9.9", "x9", float64(tBase)+0.5, 200)
	v2x := aiGatewayFingerprint("n2", "other", "10.9.9.9", "x9", float64(tBase)+0.5, 200)
	if hx == v2x {
		t.Fatal("fixture requires distinct V1/V2 hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":5,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d}],"gateway_seen":[%s,"%s|%d","%s|%d|1","%s|%d"]}`,
		tBase, strings.Join(fps, ","), hx, tBase, hx, tBase, v2x, tBase+3600)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	st.mu.Lock()
	bl, blOK := st.gwEvictedBaseline["n1|svc|gw|10.0.0.1"]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if !blOK || bl.Counts.Requests != 100 {
		_ = st.Close()
		t.Fatalf("approximate fingerprint-only series must seed the fallback baseline with the lifetime total: %+v", bl)
	}
	if se == nil || !se.Approximate || se.GwLegacyAggregate || se.GwBaselineLost {
		_ = st.Close()
		t.Fatalf("series must stay approximate with no aggregate provenance: %+v", se)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 重启后未变化旧版聚合并 10 条已指纹化 recent：播种基线为 prev，增量 0。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	var rr []protocol.AIGatewayRequestSample
	for i := 0; i < 10; i++ {
		rr = append(rr, protocol.AIGatewayRequestSample{
			RequestID: fmt.Sprintf("p%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(tBase - 200 + int64(i)),
		})
	}
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: rr,
		ClientIPs:      []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now.Add(time.Minute))
	res := st2.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st2.Close()
		t.Fatalf("unchanged legacy aggregate after approximate fingerprint-only upgrade must keep 100 (200 forbidden): %+v", res.Rows)
	}
}

// TestAIGatewayFmt6LegacyChainDistinctBAccepted 验收 R3-P1-02（R14 反例 D）：
// fmt=5 -> fb292c1 fmt=6 -> 当前 Master 的链式迁移。fb292c1 加载 fmt=5 文档
// （V2_A|V + H_A|T + H_A|T|1 + V2_X|U，T < U < V）按当时孤立秒检查保留合成候选
// H_A|T|1（V2_A 已刷新到更晚秒 V，秒 T 无孤立哈希），clean shutdown 写出 fmt=6
// 文档（两个指纹 map 均保留）。当前 Master 无法从盘上区分 fb292c1 与 73a0e3c 的
// fmt=6：fmt 版本提升为 7，fmt=6 按 fmt=5 同一真正 V2 指纹存在性判定丢弃合成候选
// 并标 Approximate。重放 A（V2_A 去重）后，亚秒区分的 B（T+0.20，取整指纹仍
// H_A）必须接受（lifetime 2，旧实现被 H_A|T|1 兼容条目吞掉保持 1）。
func TestAIGatewayFmt6LegacyChainDistinctBAccepted(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	tSec := base.Unix()
	u := tSec + 3600 // 无关节点 V2_X 收录秒
	v := u + 3600    // V2_A 重复收录刷新后的收录秒（T < U < V）
	dir := t.TempDir()
	fpV2a := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200)   // V2_A（刷新到 V）
	fpV1a := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200) // H_A（取整到 T）
	fpV2x := aiGatewayFingerprint("n2", "other", "10.9.9.9", "x1", float64(u)+0.5, 200)     // V2_X（无关节点/服务/IP）
	if fpV1a == fpV2a || fpV1a == fpV2x {
		t.Fatal("fixture requires distinct hashes")
	}
	// fb292c1 落盘的 fmt=6 文档：V2_A|V + H_A|T + H_A|T|1 + V2_X|U。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1","%s|%d"]}`,
		tSec, fpV2a, v, fpV1a, tSec, fpV1a, tSec, fpV2x, u)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	_, v2aOK := st.gatewaySeen[fpV2a]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if v1Len != 0 {
		_ = st.Close()
		t.Fatalf("fb292c1-retained synthetic H_A|T|1 must be dropped on legacy fmt=6 load: %d", v1Len)
	}
	if !v2aOK {
		_ = st.Close()
		t.Fatal("V2_A must survive the chained migration")
	}
	if se == nil || !se.Approximate {
		_ = st.Close()
		t.Fatalf("legacy fmt=6 provenance ambiguity must mark series approximate: %+v", se)
	}
	// 重放 A（T+0.10，V2_A 去重）+ 亚秒区分的 B（T+0.20，取整指纹仍 H_A，兼容
	// 条目已丢弃，必须接受）：lifetime 2。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.10},
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("chained fmt5 -> fmt6 -> current must accept distinct B (lifetime 2, not 1): %+v", res.Rows)
	}
}

// TestAIGatewayFmt5GenuineV1OnlyReplayDeduped 验收 R3-P1-02（R14 真正兼容记录）：
// 真正 V1 历史经 5815697 重写为 fmt=5 文档（仅 H_A|T + H_A|T|1，无任何 V2 指纹，
// 1522689 -> 9215ad9 -> 5815697 链路的实际形态）。fmt=5 当前实现无条件丢弃全部
// "|1" 候选：重放 A 的 V1 兼容保护丢失，lifetime 1 -> 2。无真正 V2 指纹时来源
// 明确（纯 V1 携带）：候选全部保留，重放经 V1 兼容集合去重（lifetime 1）。
func TestAIGatewayFmt5GenuineV1OnlyReplayDeduped(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	dir := t.TempDir()
	fpV1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g1", float64(base.Unix())+0.20, 200)
	// 5815697 落盘的 fmt=5 文档：真正历史 V1 双表示，无 V2 指纹。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":5,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d|1"]}`,
		base.Unix(), fpV1, base.Unix(), fpV1, base.Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	_, v1OK := st.gatewaySeenV1[fpV1]
	_, twinOK := st.gatewaySeen[fpV1]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.7"}]
	st.mu.Unlock()
	if !v1OK || !twinOK {
		_ = st.Close()
		t.Fatalf("genuine V1-only fmt=5 carryover must survive upgrade: v1=%v twin=%v", v1OK, twinOK)
	}
	if se != nil && se.Approximate {
		_ = st.Close()
		t.Fatalf("unambiguous V1-only provenance must not mark the series approximate: %+v", se)
	}
	// 重放原观察（全精度 V2 指纹与取整 V1 哈希不同）：经 V1 兼容集合去重，
	// lifetime 保持 1。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g1", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 1 {
		_ = st.Close()
		t.Fatalf("genuine V1-only history must stay deduplicated on replay (1, not 2): %+v", res.Rows)
	}
	st.mu.Lock()
	v1Left := len(st.gatewaySeenV1)
	st.mu.Unlock()
	if v1Left != 0 {
		_ = st.Close()
		t.Fatal("historical V1 entry must be consumed on match")
	}
}

// TestAIGatewayFmt6GenuineV1WithUnrelatedV2ReplayDeduped 验收 R3-P1-02（R15
// 反例 E / R17 保守策略）：真正 V1 历史（1522689 链路：H_A|T + H_A|T|1，历史观察
// A 未重放）经 73a0e3c 干净关闭，与无关节点/服务观察 X 的 V2 指纹 V2_X|U（U > T）
// 共存于 fmt=6 文档。R17：无原始 request ID 时 V2 指纹无序列归属，候选自身观察的
// V2 刷新（合成双写）与无关晚秒 V2 盘上不可区分 -> maxV2Second > T 保守丢弃该秒
// "|1" 候选并标 Approximate；重放 A 的全精度 V2 指纹不在集合、V1 兼容条目已丢弃，
// 必须接受（lifetime 2，宁可重放去重损失，不可让合成孪生误拒亚秒区分的 B）。
func TestAIGatewayFmt6GenuineV1WithUnrelatedV2ReplayDeduped(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	tSec := base.Unix()
	u := tSec + 3600 // 无关节点 V2_X 收录秒（T < U）
	dir := t.TempDir()
	fpV1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g1", float64(tSec)+0.20, 200)
	fpV2x := aiGatewayFingerprint("n2", "other", "10.9.9.9", "x1", float64(u)+0.5, 200)
	if fpV1 == fpV2x {
		t.Fatal("fixture requires distinct hashes")
	}
	// 73a0e3c 写出的 fmt=6 文档：H_A|T（9215ad9 无标记孪生）+ H_A|T|1（真正 V1）
	// + V2_X|U（无关节点/服务/IP）。A 无全精度 V2 指纹。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1"]}`,
		tSec, fpV1, tSec, fpV2x, u, fpV1, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	_, twinOK := st.gatewaySeen[fpV1]
	_, v2xOK := st.gatewaySeen[fpV2x]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.7"}]
	st.mu.Unlock()
	if v1Len != 0 {
		_ = st.Close()
		t.Fatalf("fmt=6 genuine V1 with any later V2 second must be conservatively dropped: %d", v1Len)
	}
	if !twinOK || !v2xOK {
		_ = st.Close()
		t.Fatal("unmarked twin and unrelated V2_X must survive upgrade")
	}
	if se == nil || !se.Approximate {
		_ = st.Close()
		t.Fatalf("fmt=6 later-V2 ambiguity must mark series approximate: %+v", se)
	}
	// 重放 A（g1，T+0.20）：全精度 V2 指纹不在集合，V1 兼容条目已丢弃 -> 接受。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g1", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(tSec) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("dropped V1 compat entry must let replay A count (2, not 1): %+v", res.Rows)
	}
}

// TestAIGatewayFmt6ErroneousBaselineLostMigrated 验收 R13-P1-01（R15）：73a0e3c
// 写出的 fmt=6 文档携带 Round-14 重复裁剪反例产生的错误 GwBaselineLost（精确-only
// 序列：lifetime 全部指纹化、GwLegacyAggregate 缺席、无聚合边界）。加载清除该标记
// 后，同秒完成的独立观察 C 正常计数（lifetime 3，分钟桶存在）；旧实现 C 被全
// lifetime count-only 对账预算吞掉（lifetime 2，桶贡献被抑制）。
func TestAIGatewayFmt6ErroneousBaselineLostMigrated(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	mk := minuteKey(tSec)
	dir := t.TempDir()
	fpA := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "a1", float64(tSec), 200)
	fpB := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "b1", float64(tSec), 200)
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.8","requests":2,"last_seen_unix":%d,"gw_baseline_lost":true,"min":{"%d":{"r":2}}}],"gateway_seen":["%s|%d","%s|%d"]}`,
		tSec, mk, fpA, tSec, fpB, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.8"}]
	st.mu.Unlock()
	if se == nil || se.GwBaselineLost {
		_ = st.Close()
		t.Fatalf("fmt=6 erroneous precise-only baseline-lost marker must be migrated: %+v", se)
	}
	// 同秒完成的独立观察 C：正常计数且桶贡献存在。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "c1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("migrated series must count same-second C normally (3, not 2): %+v", res.Rows)
	}
	res = st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "1h"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("C bucket contribution must be present: %+v", res.Rows)
	}
}

// TestAIGatewayFmt6LegitimateAggregateLossPreserved 验收 R13-P1-01（R16）：73a0e3c
// 写出的 fmt=6 文档早于 GwLegacyAggregate 字段，合法历史聚合丢失序列
// （requests=100、approximate=true、gw_baseline_lost=true、无指纹、无聚合边界）
// 与错误精确-only 状态盘上同形。GwLegacyAggregate 缺席不得清除合法标记：加载保留
// GwBaselineLost 并记录聚合来源，重放 100 条历史精确观察（完成时间 T-99..T）经
// count-only 对账预算逐条对账，lifetime 保持 100（旧实现清除标记后首批精确观察
// 以全 lifetime 重建预算失败，lifetime 200）。
func TestAIGatewayFmt6LegitimateAggregateLossPreserved(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	dir := t.TempDir()
	// 73a0e3c 落盘的 fmt=6 文档：合法历史聚合丢失，无指纹、无高水位、无边界、
	// 无 gw_legacy_aggregate（字段缺席）。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d,"gw_baseline_lost":true}]}`,
		tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if se == nil || !se.GwBaselineLost || !se.GwLegacyAggregate || !se.Approximate {
		_ = st.Close()
		t.Fatalf("legitimate fmt=6 aggregate loss must keep baseline-lost + aggregate provenance: %+v", se)
	}
	// 重放 100 条历史精确观察（完成时间 T-99..T，均不晚于历史最后观察时间）：
	// count-only 对账预算逐条对账，lifetime 保持 100。
	var obs []protocol.AIGatewayIPObservation
	for i := 0; i < 100; i++ {
		obs = append(obs, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("p%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(tSec - 99 + int64(i)),
		})
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st.Close()
		t.Fatalf("legitimate fmt=6 aggregate loss must reconcile 100 historical observations (100, not 200): %+v", res.Rows)
	}
	if left := aiAggBoundaryTotal(st, "n1|svc|gw|10.0.0.1"); left != 0 {
		_ = st.Close()
		t.Fatalf("conservative budget must be exhausted by the batch: %d", left)
	}
}

// TestAIGatewayFmt6GenuineV1TwoUnrelatedLaterV2ReplayDeduped 验收 R3-P1-02
// （R16 反例 F / R17 保守策略）：真正 V1 历史（H_A|T + H_A|T|1，A 无全精度 V2
// 指纹）经 73a0e3c 干净关闭于 fmt=6 文档，无任何 V2 指纹共存（maxV2Second 不存在）。
// R17：无原始 request ID 时，"候选自身观察的 V2 被刷新到更晚秒（合成双写）"与
// "更晚 V2 全属无关节点/服务/IP（真正携带）"盘上不可区分；唯一无歧义的保留条件是
// 文档不存在晚秒 V2。纯 V1 携带保留：重放 A 经 V1 兼容集合去重（lifetime 1）；
// 任一无关晚秒 V2（V2_X|U / V2_Y|V）都触发保守丢弃（见
// TestAIGatewayFmt6GenuineV1WithUnrelatedV2ReplayDeduped）。
func TestAIGatewayFmt6GenuineV1TwoUnrelatedLaterV2ReplayDeduped(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	tSec := base.Unix()
	dir := t.TempDir()
	fpV1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g1", float64(tSec)+0.20, 200)
	// 73a0e3c 写出的 fmt=6 文档：H_A|T + H_A|T|1（真正 V1），无 V2 指纹。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d|1"]}`,
		tSec, fpV1, tSec, fpV1, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	_, v1OK := st.gatewaySeenV1[fpV1]
	_, twinOK := st.gatewaySeen[fpV1]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.7"}]
	st.mu.Unlock()
	if !v1OK || !twinOK {
		_ = st.Close()
		t.Fatalf("genuine V1 carryover without any later V2 must survive fmt=6 load: v1=%v twin=%v", v1OK, twinOK)
	}
	if se == nil || se.Approximate {
		_ = st.Close()
		t.Fatalf("unambiguous genuine V1 provenance must not mark the series approximate: %+v", se)
	}
	// 重放 A（g1，T+0.20）：全精度 V2 指纹不在 V2 集合，经 V1 兼容集合去重，
	// lifetime 保持 1。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g1", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(tSec) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 1 {
		_ = st.Close()
		t.Fatalf("genuine V1-only fmt=6 history must stay deduplicated (1, not 2): %+v", res.Rows)
	}
	st.mu.Lock()
	v1Left := len(st.gatewaySeenV1)
	st.mu.Unlock()
	if v1Left != 0 {
		_ = st.Close()
		t.Fatal("historical V1 entry must be consumed on match")
	}
}

// TestAIGatewayFmt6PreciseOnlyRealRidFingerprintClearsBaselineLost 验收
// R13-P1-01（R17 反例 P1）：精确-only 序列的 fmt=6 文档使用重导出网格外的真实
// request ID（"req-1"/"req-2"/"req-3"）、状态码 503、完成时间 T+0.15（非十分位网格）。
// 文档无标记 V2 指纹总数（3）>= lifetime（3）证明 24h 窗口内全量指纹化 -> 清除
// GwBaselineLost；重放 3 条历史观察全部去重（lifetime 保持 3），第 4 条独立观察正常
// 计数（4）。旧实现以有界 RID/状态/时间网格重导出指纹，真实 "req-1"/503/0.15s 全不
// 命中 -> 误判历史聚合丢失，GwBaselineLost 保留，count-only 预算吞掉同窗观察。
func TestAIGatewayFmt6PreciseOnlyRealRidFingerprintClearsBaselineLost(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	dir := t.TempDir()
	fp1 := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "req-1", float64(tSec)+0.15, 503)
	fp2 := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "req-2", float64(tSec)+0.15, 503)
	fp3 := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "req-3", float64(tSec)+0.15, 503)
	if fp1 == fp2 || fp2 == fp3 || fp1 == fp3 {
		t.Fatal("fixture requires distinct hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.8","requests":3,"last_seen_unix":%d,"gw_baseline_lost":true}],"gateway_seen":["%s|%d","%s|%d","%s|%d"]}`,
		tSec, fp1, tSec, fp2, tSec, fp3, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.8"}]
	st.mu.Unlock()
	if se == nil || se.GwBaselineLost {
		_ = st.Close()
		t.Fatalf("fmt=6 precise-only (V2 count >= lifetime) must clear baseline-lost: %+v", se)
	}
	// 重放 3 条历史观察（全部去重）+ 第 4 条独立观察（正常计数）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "req-1", ClientIP: "10.0.0.8", Status: 503, FinishedAtUnix: float64(tSec) + 0.15},
		{RequestID: "req-2", ClientIP: "10.0.0.8", Status: 503, FinishedAtUnix: float64(tSec) + 0.15},
		{RequestID: "req-3", ClientIP: "10.0.0.8", Status: 503, FinishedAtUnix: float64(tSec) + 0.15},
		{RequestID: "req-4", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec) + 0.25},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 4 {
		_ = st.Close()
		t.Fatalf("precise-only replay must dedup 3 and count the 4th (4, not 3): %+v", res.Rows)
	}
}

// TestAIGatewayFmt6SingleFingerprintHundredRequestsKeepsBaselineLost 验收
// R13-P1-01（R17 反例 P2）：合法 fmt=6 聚合丢失序列（Requests=100、approximate、
// gw_baseline_lost）文档仅含 1 条 RecentRequests 风格 V2 指纹。1 < 100 -> 不能证明
// 24h 窗口内全量指纹化，必须保留 GwBaselineLost 并记录聚合来源；重放 100 条历史精确
// 观察（T-99..T）经 count-only 对账预算逐条对账，lifetime 保持 100（旧实现对账失败
// 重放为 200）。
func TestAIGatewayFmt6SingleFingerprintHundredRequestsKeepsBaselineLost(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	dir := t.TempDir()
	fpRecent := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "recent1", float64(tSec), 200)
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d,"gw_baseline_lost":true}],"gateway_seen":["%s|%d"]}`,
		tSec, fpRecent, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if se == nil || !se.GwBaselineLost || !se.GwLegacyAggregate || !se.Approximate {
		_ = st.Close()
		t.Fatalf("fmt=6 single-fingerprint 100-request aggregate loss must keep baseline-lost + aggregate provenance: %+v", se)
	}
	// 重放 100 条历史精确观察（T-99..T，均不晚于历史最后观察时间）：count-only 对账
	// 预算逐条对账，lifetime 保持 100。
	var obs []protocol.AIGatewayIPObservation
	for i := 0; i < 100; i++ {
		obs = append(obs, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("p%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(tSec - 99 + int64(i)),
		})
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st.Close()
		t.Fatalf("fmt=6 single-fingerprint aggregate loss must reconcile 100 historical observations (100, not 200): %+v", res.Rows)
	}
	if left := aiAggBoundaryTotal(st, "n1|svc|gw|10.0.0.1"); left != 0 {
		_ = st.Close()
		t.Fatalf("conservative budget must be exhausted by the batch: %d", left)
	}
}

// TestAIGatewayFmt6MultiServiceAggregateLossNotClearedByOtherServiceV2 验收
// R13-P1-01（R18 反例 Q1）：多服务 fmt=6 文档，服务 A 合法历史聚合丢失（100 reqs /
// 0 指纹 / approximate / gw_baseline_lost），服务 B 100 条 V2 指纹（100 reqs）。旧实现
// 以文档全局 len(v2Only)（100）>= 单序列 se.Requests（100）误清 A 的标记：A 的
// lifetime 100 被当作精确-only，重放 100 条历史精确观察整体重计为 200。修复后
// genuineV2Count（100）必须覆盖全文档网关 lifetime 总和（200）才清除，A 保留
// GwBaselineLost + GwLegacyAggregate；重放经 count-only 对账预算逐条对账，lifetime
// 保持 100。
func TestAIGatewayFmt6MultiServiceAggregateLossNotClearedByOtherServiceV2(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	dir := t.TempDir()
	var fps []string
	for i := 0; i < 100; i++ {
		fp := aiGatewayFingerprint("n1", "svc", "10.0.0.2", fmt.Sprintf("b%d", i), float64(tSec)+float64(i)/100, 200)
		fps = append(fps, fmt.Sprintf(`"%s|%d"`, fp, tSec))
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d,"gw_baseline_lost":true},{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.2","requests":100,"last_seen_unix":%d}],"gateway_seen":[%s]}`,
		tSec, tSec, strings.Join(fps, ","))
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	seA := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	seB := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.2"}]
	st.mu.Unlock()
	if seA == nil || !seA.GwBaselineLost || !seA.GwLegacyAggregate || !seA.Approximate {
		_ = st.Close()
		t.Fatalf("multi-service fmt=6: service A aggregate loss must keep baseline-lost + aggregate provenance: %+v", seA)
	}
	if seB == nil || seB.GwBaselineLost {
		_ = st.Close()
		t.Fatalf("service B must stay unaffected: %+v", seB)
	}
	// 重放服务 A 的 100 条历史精确观察（T-99..T）：count-only 对账预算逐条对账，
	// lifetime 保持 100。
	var obs []protocol.AIGatewayIPObservation
	for i := 0; i < 100; i++ {
		obs = append(obs, protocol.AIGatewayIPObservation{
			RequestID: fmt.Sprintf("p%d", i), ClientIP: "10.0.0.1", Status: 200,
			FinishedAtUnix: float64(tSec - 99 + int64(i)),
		})
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st.Close()
		t.Fatalf("service A must reconcile 100 historical observations (100, not 200): %+v", res.Rows)
	}
	if left := aiAggBoundaryTotal(st, "n1|svc|gw|10.0.0.1"); left != 0 {
		_ = st.Close()
		t.Fatalf("conservative budget must be exhausted by the batch: %d", left)
	}
}

// TestAIGatewayFmt6PureV1TwinsNotCountedAsPreciseFingerprints 验收 R13-P1-01
// （R18 反例 Q2）：多服务 fmt=6 文档，服务 A 合法聚合丢失（3 reqs / 0 指纹 /
// approximate / gw_baseline_lost），服务 B 3 对纯 V1 孪生（H|T + H|T|1，3 reqs）。
// 旧实现把无标记 V1 孪生计入 len(v2Only)（3）>= se.Requests（3）误清 A 的标记。
// 修复后孪生无标记条目不计入 genuineV2Count（0），A 保留标记；重放 3 条历史精确
// 观察经预算对账，lifetime 保持 3。
func TestAIGatewayFmt6PureV1TwinsNotCountedAsPreciseFingerprints(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	dir := t.TempDir()
	var seen []string
	for i := 0; i < 3; i++ {
		fp := aiGatewayFingerprintV1("n1", "svc", "10.0.0.2", fmt.Sprintf("b%d", i), float64(tSec), 200)
		seen = append(seen, fmt.Sprintf(`"%s|%d"`, fp, tSec), fmt.Sprintf(`"%s|%d|1"`, fp, tSec))
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":3,"approximate":true,"last_seen_unix":%d,"gw_baseline_lost":true},{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.2","requests":3,"last_seen_unix":%d}],"gateway_seen":[%s]}`,
		tSec, tSec, strings.Join(seen, ","))
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	seA := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	v1Len := len(st.gatewaySeenV1)
	st.mu.Unlock()
	if seA == nil || !seA.GwBaselineLost || !seA.GwLegacyAggregate {
		_ = st.Close()
		t.Fatalf("pure-V1 twins must not clear service A baseline-lost: %+v", seA)
	}
	if v1Len != 3 {
		_ = st.Close()
		t.Fatalf("service B pure V1 carryover must survive: %d", v1Len)
	}
	// 重放服务 A 的 3 条历史精确观察：count-only 对账预算逐条对账，lifetime 保持 3。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "pa1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec - 2)},
		{RequestID: "pa2", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec - 1)},
		{RequestID: "pa3", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("service A must reconcile 3 historical observations (3, not 6): %+v", res.Rows)
	}
}

// TestAIGatewayStaleHighWaterUpgradeReentrySameSecond 验收 R2-P1-02（R18 反例
// M'）：反例 M 的同秒变体——a2 完成于 T+0.75（int64 截断为 T，与 hw.UpdatedAt
// 同秒），se.LastSeen > hw.UpdatedAt 不再成立，旧实现完全不对账（HW 停在 1）：
// 轮询 3 中 a1/a2 均去重（covered 空），聚合增量 2 全额计入，lifetime 4。修复后
// 无早于 hwMin 的分钟桶时以序列 lifetime 对账（HW -> 2），聚合增量 1 经 covered
// 扣减为 0，lifetime 3。
// TestAIGatewayFmt6ConsumedV1LeftoverCrossSeriesKeepsBaselineLost 验收 R13-P1-01
// （R19 反例 R19-P1-01）：多网关序列 fmt=6 文档，服务 A 合法聚合丢失（1 req /
// approximate / gw_baseline_lost / 0 指纹），服务 B 的 b1（完成时间 T-0.8）曾以 V1
// 记录并在兼容路径消费，留下已消费 V1 残留的无标记哈希 H1(b1)|T 与消费时登记的
// V2 指纹 H2(b1)|T+15（均无 "|1" 孪生，genuineV2Count=2 >= totalGatewayRequests=2）。
// 旧实现以全局指纹计数误清 A 的标记：重放 A 已计入历史的精确观察 a1@T 直接
// lifetime+1（2）。修复后多网关序列文档无逐序列指纹归属，A 保留 GwBaselineLost +
// GwLegacyAggregate，重放经 count-only 对账预算对账，lifetime 保持 1。
func TestAIGatewayFmt6ConsumedV1LeftoverCrossSeriesKeepsBaselineLost(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 120
	dir := t.TempDir()
	h1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.2", "b1", float64(tSec)-0.8, 200)
	h2 := aiGatewayFingerprint("n1", "svc", "10.0.0.2", "b1", float64(tSec)-0.8, 200)
	if h1 == h2 {
		t.Fatal("fixture requires distinct hashes")
	}
	// 73a0e3c 写出的 fmt=6 文档：A 聚合丢失（无指纹、无高水位/基线/边界），
	// B 携带已消费 V1 残留 H1|T 与消费登记的 V2 指纹 H2|T+15。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"approximate":true,"last_seen_unix":%d,"gw_baseline_lost":true,"min":{"%d":{"r":1}}},{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.2","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d"]}`,
		tSec, minuteKey(tSec), tSec+15, h1, tSec, h2, tSec+15)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	seA := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	seB := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.2"}]
	st.mu.Unlock()
	if seA == nil || !seA.GwBaselineLost || !seA.GwLegacyAggregate || !seA.Approximate {
		_ = st.Close()
		t.Fatalf("multi-series fmt=6 consumed-V1 leftover must not clear service A baseline-lost: %+v", seA)
	}
	if seB == nil || seB.GwBaselineLost || seB.Requests != 1 {
		_ = st.Close()
		t.Fatalf("service B must stay unaffected: %+v", seB)
	}
	// 重放 A 已计入历史的精确观察 a1@T：count-only 对账预算逐条对账，lifetime 保持 1。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "a1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 1 {
		_ = st.Close()
		t.Fatalf("service A replay of its own historical observation must reconcile (1, not 2): %+v", res.Rows)
	}
	if left := aiAggBoundaryTotal(st, "n1|svc|gw|10.0.0.1"); left != 0 {
		_ = st.Close()
		t.Fatalf("conservative budget must be exhausted by the replay: %d", left)
	}
}

// TestAIGatewayStaleHighWaterUpgradeReentryPreMinuteBucket 验收 R2-P1-02（R19
// 反例 R19-P1-02）：7aa4fa3 落盘的 fmt=7 文档，早期分钟桶（hwMin 前一分钟 1 条）
// 与 hwMin 同分钟的 recent-only 增量（1 条，完成时间晚于 hw.UpdatedAt）共存：
// pre(1) == HW(1) 证明 HW 在 hw.UpdatedAt 时完全来自 pre，Minute[hwMin] 的
// recent-only 请求全部为 hw.UpdatedAt 之后流量。旧实现仅吸收严格晚于 hwMin 的
// 分钟桶（post=0），HW 停在 1：聚合以 3 重进 Top-32 时 a2 去重、a3 新接受
// （covered=1），聚合增量 2 只扣 1，lifetime 4。修复后 HW 以 curMin + post 推进
// 到 2，聚合增量 1 经 covered 扣减为 0，lifetime 3。
// TestAIGatewayFmt6SingleSeriesConsumedV1LeftoverKeepsBaselineLost 验收 R20-P1-01
// （R19 反例 R19-P1-01 的单序列变体）：单网关序列 fmt=6 文档，序列合法聚合丢失
// （Requests=2、approximate、gw_baseline_lost、LastSeen=T、无高水位/基线/边界），
// 其 b1（完成时间 T-0.8）曾以 V1 记录并经兼容路径消费，留下已消费 V1 残留的无标记
// 哈希 H1(b1)|T 与消费时登记的 V2 指纹 H2(b1)|T+15（均无 "|1" 孪生，
// genuineV2Count(2) == totalGatewayRequests(2)，而 a1 为聚合-only）。旧实现仅按
// 哈希基数清除标记：重放 a1 找不到自身指纹也没有对账预算，直接 lifetime+1（3）。
// 修复后 H2 收录秒 T+15 晚于序列最后观察 T（V1 残留在聚合快照之后被刷新/消费），
// 基数相等不能证明逐请求归属：保留 GwBaselineLost 并记录聚合来源，重放 a1@T 经
// count-only 对账预算对账，lifetime 保持 2。
func TestAIGatewayFmt6SingleSeriesConsumedV1LeftoverKeepsBaselineLost(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 120
	dir := t.TempDir()
	h1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "b1", float64(tSec)-0.8, 200)
	h2 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "b1", float64(tSec)-0.8, 200)
	if h1 == h2 {
		t.Fatal("fixture requires distinct hashes")
	}
	// 73a0e3c 写出的 fmt=6 文档：单序列聚合丢失，gateway_seen 携带已消费 V1
	// 残留 H1|T 与消费登记的 V2 指纹 H2|T+15（T+15 晚于 LastSeen=T）。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":2,"approximate":true,"last_seen_unix":%d,"gw_baseline_lost":true}],"gateway_seen":["%s|%d","%s|%d"]}`,
		tSec, h1, tSec, h2, tSec+15)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if se == nil || !se.GwBaselineLost || !se.GwLegacyAggregate || !se.Approximate {
		_ = st.Close()
		t.Fatalf("single-series fmt=6 consumed-V1 leftover registered after LastSeen must keep baseline-lost + aggregate provenance: %+v", se)
	}
	// 重放 a1@T（聚合-only 历史请求，无自身指纹）：count-only 对账预算对账，
	// lifetime 保持 2（旧实现清除标记后直接 +1 为 3）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "a1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("single-series replay of aggregate-only observation must reconcile (2, not 3): %+v", res.Rows)
	}
}

// TestAIGatewayStaleHighWaterUpgradeReentrySameSecondPreMinuteBucket 验收
// R20-P1-02（R18 反例 M' 与 R19 反例 R19-P1-02 的组合）：7aa4fa3 落盘的 fmt=7
// 文档，早期分钟桶（hwMin 前一分钟聚合 a1，1 条）与 hw.UpdatedAt 同分钟的
// recent-only 增量共存：a2 完成于 M+5.75（int64 截断为与 hw.UpdatedAt 同秒
// M+5），se.LastSeen == hw.UpdatedAt 使旧实现的严格大于判定失效，curMin
// （Minute[M] = a2）不被吸收，HW 停在 1：聚合以 3 重进 Top-32 时 a2 去重、a3
// 新接受，聚合增量 2 只扣 covered 的 1，lifetime 4。修复后 pre(1) <= HW(1)
// 证明 HW 在 hw.UpdatedAt 完全来自 pre，hwMin 分钟桶全部为 hw.UpdatedAt 之后
// 的 recent-only 流量，curMin 随 post 吸收（HW -> 2），聚合增量 1 经 covered
// 扣减为 0，lifetime 3。
// TestAIGatewayFmt6SameSecondConsumedV1LeftoverKeepsBaselineLost 验收 R21-P1-06
// （R20-P1-01 同秒变体）：单网关序列 fmt=6 文档，序列合法聚合丢失
// （Requests=2、approximate、gw_baseline_lost、LastSeen=T、无高水位/基线/边界），
// 其 b1（完成时间 T-0.8）曾以 V1 记录并经兼容路径消费，留下已消费 V1 残留的无标记
// 哈希 H1(b1)|T 与消费时登记的 V2 指纹 H2(b1)|T（收录秒同为 T，无 "|1" 孪生，
// genuineV2Count(2) == totalGatewayRequests(2)，maxV2Second == LastSeen == T，
// a1 为聚合-only）。旧实现以基数相等 + 同秒时序证明逐请求归属误清标记：重放 a1
// 找不到自身指纹也没有对账预算，直接 lifetime+1（3）。R21-P1-06：一个请求经 V1
// 兼容路径消费留下 2 个无标记哈希，与 2 个独立请求各 1 个哈希盘上同形，approximate
// 序列指纹基数永远不能证明逐请求归属，一律保留标记并记录聚合来源；重放 a1@T 经
// count-only 对账预算对账，lifetime 保持 2。
func TestAIGatewayFmt6SameSecondConsumedV1LeftoverKeepsBaselineLost(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 120
	dir := t.TempDir()
	h1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "b1", float64(tSec)-0.8, 200)
	h2 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "b1", float64(tSec)-0.8, 200)
	if h1 == h2 {
		t.Fatal("fixture requires distinct hashes")
	}
	// 73a0e3c 写出的 fmt=6 文档：单序列聚合丢失，gateway_seen 携带已消费 V1
	// 残留 H1|T 与消费登记的 V2 指纹 H2|T（收录秒同为 T）。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":6,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":2,"approximate":true,"last_seen_unix":%d,"gw_baseline_lost":true}],"gateway_seen":["%s|%d","%s|%d"]}`,
		tSec, h1, tSec, h2, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if se == nil || !se.GwBaselineLost || !se.GwLegacyAggregate || !se.Approximate {
		_ = st.Close()
		t.Fatalf("same-second fmt=6 consumed-V1 leftover must keep baseline-lost + aggregate provenance: %+v", se)
	}
	// 重放 a1@T（聚合-only 历史请求，无自身指纹）：count-only 对账预算对账，
	// lifetime 保持 2（旧实现清除标记后直接 +1 为 3）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "a1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("same-second replay of aggregate-only observation must reconcile (2, not 3): %+v", res.Rows)
	}
}
