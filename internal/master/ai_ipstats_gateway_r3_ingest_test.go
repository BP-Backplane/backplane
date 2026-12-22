package master

import (
	"fmt"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAIGatewayFingerprintV1UpgradeCompat(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	base := now.Add(-time.Hour)
	o1 := protocol.AIGatewayIPObservation{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.25}
	o2 := protocol.AIGatewayIPObservation{RequestID: "r2", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.75}
	// 以升级前实现生成旧格式指纹 fixture（纯哈希条目 = 无格式标记的旧文档）。
	fp1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", o1.FinishedAtUnix, 200)
	fp2 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r2", o2.FinishedAtUnix, 200)
	doc := fmt.Sprintf(`{"version":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":2,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d"]}`,
		base.Unix(), fp1, base.Unix(), fp2, base.Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st1 := newAIIPStatsStore(dir)
	st1.mu.Lock()
	if len(st1.gatewaySeenV1) != 2 {
		st1.mu.Unlock()
		_ = st1.Close()
		t.Fatalf("legacy fingerprints must load into V1 compat set: %+v", st1.gatewaySeenV1)
	}
	st1.mu.Unlock()
	// 重放同一批观察（V2 %g 指纹与旧格式不同）：V1 兼容去重，不得重计；
	// 历史 V1 条目命中即消费删除。
	st1.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{o1, o2}}, now)
	res := st1.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st1.Close()
		t.Fatalf("legacy fingerprints must dedup after format change: %+v", res.Rows)
	}
	st1.mu.Lock()
	v1Left := len(st1.gatewaySeenV1)
	st1.mu.Unlock()
	if v1Left != 0 {
		_ = st1.Close()
		t.Fatalf("historical V1 entries must be consumed on match: %d", v1Left)
	}
	// 亚秒区分不丢失：同 request ID 不同亚秒完成时间是两条观察。
	st1.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r3", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 2.25},
		{RequestID: "r3", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 2.75},
	}}, now)
	// R3-P1-02/R4：两条 V2 完成时间不同（T+0.10 / T+0.20，%.0f 同取整为 T）
	// 的观察必须都作为独立 V2 观察接受：新观察不写入 V1 集合，同秒取整不得
	// 误判重复。
	st1.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r4", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.10},
		{RequestID: "r4", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.20},
	}}, now)
	res = st1.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 6 {
		_ = st1.Close()
		t.Fatalf("same-second-rounded V2 observations must both be accepted: %+v", res.Rows)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 再次重启：V1 兼容集合只保留升级前的历史条目（两条 fixture 条目已命中
	// 消费，新接受观察不写入）。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	st2.mu.Lock()
	if len(st2.gatewaySeenV1) != 0 {
		st2.mu.Unlock()
		t.Fatalf("V1 compat set must only retain unconsumed historical entries: %+v", st2.gatewaySeenV1)
	}
	st2.mu.Unlock()
	// 兼容期内重放全部观察：全部经 V2 集合去重。
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{o1, o2,
		{RequestID: "r3", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 2.25},
		{RequestID: "r3", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 2.75},
		{RequestID: "r4", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.10},
		{RequestID: "r4", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.20},
	}}, now.Add(time.Minute))
	res = st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 6 {
		t.Fatalf("V1/V2 fingerprints must dedup across restart: %+v", res.Rows)
	}
	// V1 兼容集合有界：过期条目随保留期淘汰（过渡期结束后旧观察可重新接受）。
	st2.mu.Lock()
	st2.gatewaySeenV1["deadbeefdeadbeef"] = now.Unix() - aiGatewaySeenRetentionSec - 10
	st2.trimExpiredLocked(now)
	v1Len := len(st2.gatewaySeenV1)
	st2.mu.Unlock()
	if v1Len != 0 {
		t.Fatalf("V1 compat set must expire within retention: %d", v1Len)
	}
}

func TestAIGatewayFingerprintChainedLegacyRound5Round6(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	dir := t.TempDir()
	// #177 之前的真正观察：亚秒完成时间，V1（%.0f 取整）指纹 H1。
	fpV1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g1", float64(base.Unix())+0.4, 200)
	// Round-5 时代接受的另一条 V2 观察（收录秒与 fpV1 不同）。
	v2Ts := base.Unix() + 120
	fpV2 := aiGatewayFingerprint("n1", "svc", "10.0.0.7", "g2", float64(v2Ts)+0.9, 200)
	// Round-5（9215ad9）落盘文档：gw_seen_fmt=2，9215ad9 对携带的历史 V1 的实际
	// 序列化输出——同一哈希 H1 同时以无标记 H1|base 与标记 H1|base|1 出现，
	// 外加一条收录秒不同的 V2 条目。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":2,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1"]}`,
		base.Unix(), fpV1, base.Unix(), fpV2, v2Ts, fpV1, base.Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	_, v1OK := st.gatewaySeenV1[fpV1]
	_, v2OK := st.gatewaySeen[fpV2]
	st.mu.Unlock()
	if !v1OK {
		t.Fatal("genuine historical V1 carried through Round-5 (same-hash untagged twin) must survive fmt==2 upgrade")
	}
	if !v2OK {
		t.Fatal("V2 entry must survive upgrade")
	}
	// 重放 #177 之前的原观察（亚秒完成时间）：其全精度 V2 指纹与存留的 V1 哈希
	// 不同，须经 V1 兼容集合去重（命中即消费），lifetime 保持 2 而非 3。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g1", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.4},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("chained legacy V1 observation must be deduped, not re-counted: %+v", res.Rows)
	}
	st.mu.Lock()
	_, v1Consumed := st.gatewaySeenV1[fpV1]
	st.mu.Unlock()
	if v1Consumed {
		t.Fatal("historical V1 entry must be consumed on match")
	}
}

func TestAIGatewayFingerprintChainedDualWriteRewrite(t *testing.T) {
	now := time.Now()
	base := now.Add(-time.Hour)
	dir := t.TempDir()
	fpV2 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(base.Unix())+0.10, 200)   // H2
	fpV1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(base.Unix())+0.10, 200) // H1（取整到 base 秒）
	if fpV1 == fpV2 {
		t.Fatal("fixture requires distinct V1/V2 hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1"]}`,
		base.Unix(), fpV2, base.Unix(), fpV1, base.Unix(), fpV1, base.Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	_, v2OK := st.gatewaySeen[fpV2]
	_, h1TwinOK := st.gatewaySeen[fpV1]
	st.mu.Unlock()
	if v1Len != 0 {
		t.Fatalf("8c7dac1 synthetic V1 rewritten by 9215ad9 must be dropped on fmt==2 upgrade: %d", v1Len)
	}
	if !v2OK || !h1TwinOK {
		t.Fatal("H2|T and the 9215ad9-copied H1|T twin must survive upgrade")
	}
	// 重放 T+0.10（H2 去重）+ 亚秒区分的 T+0.20（H3，必须接受）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.10},
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("T+0.20 must be accepted after synthetic V1 rewrite drop: %+v", res.Rows)
	}
}

func TestAIGatewayFingerprintChainedR1GenuineRewrite(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	dir := t.TempDir()
	fpV1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g1", float64(base.Unix())+0.20, 200)
	fpV2 := aiGatewayFingerprint("n1", "svc", "10.0.0.7", "g1", float64(base.Unix())+0.20, 200)
	if fpV1 == fpV2 {
		t.Fatal("fixture requires distinct V1/V2 hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d|1"]}`,
		base.Unix(), fpV1, base.Unix(), fpV1, base.Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	_, v1OK := st.gatewaySeenV1[fpV1]
	_, twinOK := st.gatewaySeen[fpV1]
	st.mu.Unlock()
	if !v1OK || !twinOK {
		t.Fatalf("genuine 1522689 historical V1 must survive fmt==2 upgrade: v1=%v twin=%v", v1OK, twinOK)
	}
	// 重放 T+0.20 原观察：V2 全精度指纹不在 V2 集合，经 V1 兼容集合去重。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g1", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 1 {
		t.Fatalf("genuine chained historical V1 observation must be deduped: %+v", res.Rows)
	}
	st.mu.Lock()
	_, v1Left := st.gatewaySeenV1[fpV1]
	st.mu.Unlock()
	if v1Left {
		t.Fatal("historical V1 entry must be consumed on match")
	}
}

func TestAIGatewayFingerprintChainedMultiObsHistoricalBatch(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	dir := t.TempDir()
	// 1522689 时代单次轮询的两条观察：完成时间均取整到 base 秒。
	fpV1a := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g1", float64(base.Unix())+0.2, 200) // H1
	fpV1b := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g2", float64(base.Unix())+0.4, 200) // H2
	if fpV1a == fpV1b {
		t.Fatal("fixture requires distinct V1 hashes")
	}
	// 9215ad9 落盘文档（gw_seen_fmt=2）：两条真正历史 V1 各自双写。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":2,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d|1","%s|%d","%s|%d|1"]}`,
		base.Unix(), fpV1a, base.Unix(), fpV1a, base.Unix(), fpV1b, base.Unix(), fpV1b, base.Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	_, v1aOK := st.gatewaySeenV1[fpV1a]
	_, v1bOK := st.gatewaySeenV1[fpV1b]
	_, twinAOK := st.gatewaySeen[fpV1a]
	_, twinBOK := st.gatewaySeen[fpV1b]
	st.mu.Unlock()
	if !v1aOK || !v1bOK || !twinAOK || !twinBOK {
		t.Fatalf("genuine multi-observation historical batch must survive fmt==2 upgrade: v1a=%v v1b=%v twinA=%v twinB=%v", v1aOK, v1bOK, twinAOK, twinBOK)
	}
	// 重放原观察（全精度 V2 指纹与取整 V1 哈希不同）：经 V1 兼容集合逐条去重，
	// lifetime 保持 2（Round-8 实现双双丢弃后为 4）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g1", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.2},
		{RequestID: "g2", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.4},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("multi-observation genuine historical batch must dedup both (2 -> 4 forbidden): %+v", res.Rows)
	}
	st.mu.Lock()
	v1Left := len(st.gatewaySeenV1)
	st.mu.Unlock()
	if v1Left != 0 {
		t.Fatalf("both historical V1 entries must be consumed on match: %d", v1Left)
	}
}

func TestAIGatewayFingerprintFmt4RewrittenSyntheticDrop(t *testing.T) {
	now := time.Now()
	base := now.Add(-time.Hour)
	dir := t.TempDir()
	fpV2 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(base.Unix())+0.10, 200)   // H2
	fpV1 := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(base.Unix())+0.10, 200) // H1（取整到 base 秒）
	if fpV1 == fpV2 {
		t.Fatal("fixture requires distinct V1/V2 hashes")
	}
	// e897098 落盘的 format-4 文档：合成 H1|T|1 已被孪生判定保留。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":4,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1"]}`,
		base.Unix(), fpV2, base.Unix(), fpV1, base.Unix(), fpV1, base.Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	_, v2OK := st.gatewaySeen[fpV2]
	st.mu.Unlock()
	if v1Len != 0 {
		t.Fatalf("e897098-retained synthetic fmt-4 V1 entry must be dropped on load: %d", v1Len)
	}
	if !v2OK {
		t.Fatal("V2 entry of the rewritten document must survive upgrade")
	}
	// 重放 T+0.10（H2 去重）+ 亚秒区分的 T+0.20（全精度指纹 H3，必须接受）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.10},
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("T+0.20 must be accepted after fmt-4 synthetic rewrite drop: %+v", res.Rows)
	}
	// fmt==4 真正历史批次（1522689 -> 9215ad9 -> e897098：H1|T + H1|T|1，同秒
	// 无孤立 V2）：保留进兼容集合，重放去重。
	dir2 := t.TempDir()
	base2 := now.Add(-90 * time.Minute)
	fpV1b := aiGatewayFingerprintV1("n1", "svc", "10.0.0.8", "g7", float64(base2.Unix())+0.3, 200)
	doc2 := fmt.Sprintf(`{"version":2,"gw_seen_fmt":4,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.8","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d|1"]}`,
		base2.Unix(), fpV1b, base2.Unix(), fpV1b, base2.Unix())
	if err := os.WriteFile(filepath.Join(dir2, "ai-ip-stats.json"), []byte(doc2), 0o600); err != nil {
		t.Fatal(err)
	}
	st2 := newAIIPStatsStore(dir2)
	defer func() { _ = st2.Close() }()
	st2.mu.Lock()
	_, v1OK := st2.gatewaySeenV1[fpV1b]
	st2.mu.Unlock()
	if !v1OK {
		t.Fatal("genuine fmt-4 historical V1 entry must survive upgrade")
	}
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g7", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(base2.Unix()) + 0.3},
	}}, now)
	res = st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 1 {
		t.Fatalf("genuine fmt-4 historical V1 observation must be deduped: %+v", res.Rows)
	}
}

func TestAIGatewayFingerprintPartialConsumptionOrphanSecondDrop(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour) // 在 24h V1 保留期内
	u := base.Unix() + 3600         // 更晚消费秒 U > T。
	dir := t.TempDir()
	fpV1a := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g1", float64(base.Unix())+0.2, 200) // H_A
	fpV1b := aiGatewayFingerprintV1("n1", "svc", "10.0.0.7", "g2", float64(base.Unix())+0.4, 200) // H_B
	fpV2a := aiGatewayFingerprint("n1", "svc", "10.0.0.7", "g1", float64(base.Unix())+0.2, 200)   // V2_A
	if fpV1a == fpV1b || fpV1a == fpV2a || fpV1b == fpV2a {
		t.Fatal("fixture requires distinct hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":4,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":2,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1","%s|%d"]}`,
		base.Unix(), fpV1a, base.Unix(), fpV1b, base.Unix(), fpV1b, base.Unix(), fpV2a, u)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Left := len(st.gatewaySeenV1)
	_, haTwinOK := st.gatewaySeen[fpV1a]
	_, v2aOK := st.gatewaySeen[fpV2a]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.7"}]
	st.mu.Unlock()
	if v1Left != 0 {
		_ = st.Close()
		t.Fatalf("orphan-second ambiguous H_B|T|1 must be dropped on load: %d", v1Left)
	}
	if !haTwinOK || !v2aOK {
		_ = st.Close()
		t.Fatal("untagged H_A and consumed V2_A must survive upgrade")
	}
	if se == nil || !se.Approximate {
		_ = st.Close()
		t.Fatalf("irrecoverable provenance ambiguity must mark series approximate: %+v", se)
	}
	// 重放观察 B（全精度 V2 指纹与取整 H_B 不同）：V1 兼容保护已丢失，正常接受。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g2", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.4},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("orphan-second drop loses V1 compat protection: B must be accepted (2 -> 3): %+v", res.Rows)
	}
	// fmt=2 变体（9215ad9 部分消费，e897098 未运行）：同规则。
	dir2 := t.TempDir()
	doc2 := fmt.Sprintf(`{"version":2,"gw_seen_fmt":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.7","requests":2,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1","%s|%d"]}`,
		base.Unix(), fpV1a, base.Unix(), fpV1b, base.Unix(), fpV1b, base.Unix(), fpV2a, u)
	if err := os.WriteFile(filepath.Join(dir2, "ai-ip-stats.json"), []byte(doc2), 0o600); err != nil {
		t.Fatal(err)
	}
	st2 := newAIIPStatsStore(dir2)
	defer func() { _ = st2.Close() }()
	st2.mu.Lock()
	v1Left2 := len(st2.gatewaySeenV1)
	se2 := st2.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.7"}]
	st2.mu.Unlock()
	if v1Left2 != 0 {
		t.Fatal("fmt=2 orphan-second ambiguous H_B|T|1 must be dropped")
	}
	if se2 == nil || !se2.Approximate {
		t.Fatalf("fmt=2 irrecoverable provenance ambiguity must mark series approximate: %+v", se2)
	}
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "g2", ClientIP: "10.0.0.7", Status: 200, FinishedAtUnix: float64(base.Unix()) + 0.4},
	}}, now)
	res = st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 3 {
		t.Fatalf("fmt=2 orphan-second drop: B must be accepted (2 -> 3): %+v", res.Rows)
	}
}

func TestAIGatewayFingerprintUnrelatedLaterV2DoesNotPreserveSynthetic(t *testing.T) {
	now := time.Now()
	base := now.Add(-time.Hour)
	tSec := base.Unix()
	u := tSec + 3600
	dir := t.TempDir()
	fpV2a := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200)   // V2_A（H2）
	fpV1a := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200) // H_A（取整到 T）
	fpV2x := aiGatewayFingerprint("n2", "other", "10.9.9.9", "x1", float64(u)+0.5, 200)     // V2_X（无关节点/服务/IP）
	if fpV1a == fpV2a || fpV1a == fpV2x {
		t.Fatal("fixture requires distinct hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":4,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1","%s|%d"]}`,
		tSec, fpV2a, tSec, fpV1a, tSec, fpV1a, tSec, fpV2x, u)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	_, v2aOK := st.gatewaySeen[fpV2a]
	_, v2xOK := st.gatewaySeen[fpV2x]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if v1Len != 0 {
		t.Fatalf("unrelated later V2 must not preserve synthetic H_A|T|1: %d", v1Len)
	}
	if !v2aOK || !v2xOK {
		t.Fatal("V2_A and unrelated V2_X must survive upgrade")
	}
	if se == nil || !se.Approximate {
		t.Fatalf("orphan-second ambiguity must mark series approximate: %+v", se)
	}
	// 重放 A（T+0.10，V2_A 去重）+ 亚秒区分的 B（T+0.20，取整指纹仍 H_A，
	// 兼容条目已丢弃，必须接受）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.10},
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("unrelated V2_X|U must not suppress B via synthetic twin (lifetime 2, not 1): %+v", res.Rows)
	}
}

func TestAIGatewayFingerprintMixedSyntheticGenuineOrphanSecondDrop(t *testing.T) {
	now := time.Now()
	base := now.Add(-2 * time.Hour)
	tSec := base.Unix()
	u := tSec + 3600
	dir := t.TempDir()
	fpV2a := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200)
	fpV1a := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200)
	fpV1c := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "g3", float64(tSec)+0.3, 200)
	fpV2c := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "g3", float64(tSec)+0.3, 200)
	fpV2x := aiGatewayFingerprint("n2", "other", "10.9.9.9", "x1", float64(u)+0.5, 200)
	if fpV1a == fpV1c || fpV1c == fpV2c || fpV2a == fpV2c {
		t.Fatal("fixture requires distinct hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":2,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":2,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1","%s|%d","%s|%d|1","%s|%d"]}`,
		tSec, fpV2a, tSec, fpV1a, tSec, fpV1a, tSec, fpV1c, tSec, fpV1c, tSec, fpV2x, u)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Left := len(st.gatewaySeenV1)
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if v1Left != 0 {
		_ = st.Close()
		t.Fatalf("orphan second T must drop all |1 candidates (synthetic + genuine): %d", v1Left)
	}
	if se == nil || !se.Approximate {
		_ = st.Close()
		t.Fatalf("mixed-doc ambiguity must mark series approximate: %+v", se)
	}
	// 重放 A（V2_A 去重）+ C（V1 兼容保护已丢失，正常接受）。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.10},
		{RequestID: "g3", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.3},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("mixed orphan-second doc: A dedups, C accepted (2 -> 3): %+v", res.Rows)
	}
}

func TestAIGatewayFingerprintFmt5IntermediateRewriteIrrecoverable(t *testing.T) {
	now := time.Now()
	base := now.Add(-time.Hour)
	tSec := base.Unix()
	dir := t.TempDir()
	fpV2a := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200)
	fpV1a := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200)
	if fpV1a == fpV2a {
		t.Fatal("fixture requires distinct V1/V2 hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":5,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d"]}`,
		tSec, fpV2a, tSec, fpV1a, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	_, twinOK := st.gatewaySeen[fpV1a]
	st.mu.Unlock()
	if v1Len != 0 || !twinOK {
		t.Fatalf("fmt=5 intermediate rewrite: untagged twin retained, no V1 entries: v1=%d twin=%v", v1Len, twinOK)
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.10},
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("fmt=5 rewritten doc: A dedups via V2_A, B accepted (2): %+v", res.Rows)
	}
}

func TestAIGatewayRecentOnlyThenAggregateAfterRestart(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	tHist := now.Unix() - 600
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":3,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":100,"approximate":true,"last_seen_unix":%d}]}`, tHist)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	st.mu.Lock()
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if se == nil || !se.GwBaselineLost {
		_ = st.Close()
		t.Fatalf("pre-upgrade aggregate series must be marked baseline-lost: %+v", se)
	}
	// 轮询 1：10 条重叠 recent 观察（<= T）；ClientIPs 省略 10.0.0.1（仅含无关 IP）。
	var rr []protocol.AIGatewayRequestSample
	for i := 0; i < 10; i++ {
		rr = append(rr, protocol.AIGatewayRequestSample{
			RequestID: fmt.Sprintf("rr%d", i), ClientIP: "10.0.0.1", Status: 200,
			PromptTokens: 5, CompletionTokens: 3, FinishedAtUnix: float64(tHist - 10 + int64(i)),
		})
	}
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: rr,
		ClientIPs:      []protocol.AIGatewayClientIPStat{{IP: "10.0.0.9", Requests: 50}},
	}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st.Close()
		t.Fatalf("recent-only IP overlapping historical aggregate must reconcile (100, not 101): %+v", res.Rows)
	}
	st.mu.Lock()
	bl, blOK := st.gwEvictedBaseline["n1|svc|gw|10.0.0.1"]
	st.mu.Unlock()
	if !blOK || bl.Counts.Requests != 100 {
		_ = st.Close()
		t.Fatalf("recent-only IP must seed the evicted baseline with the aggregate total: %+v", bl)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 重启：同一 IP 以未变化聚合（100）返回 ClientIPs：播种基线为 prev，增量 0。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 100}},
	}, now.Add(time.Minute))
	res = st2.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 100 {
		_ = st2.Close()
		t.Fatalf("unchanged aggregate after recent-only reconciliation must keep 100 (200 forbidden): %+v", res.Rows)
	}
	st2.mu.Lock()
	var bCount uint64
	for _, b := range st2.gwAggBoundary["n1|svc|gw|10.0.0.1"] {
		bCount += b.Count
	}
	st2.mu.Unlock()
	if bCount != 90 {
		_ = st2.Close()
		t.Fatalf("remaining reconcile budget must survive restart (90 left, got %d)", bCount)
	}
}

func TestAIGatewayFingerprintFmt5RetainedSyntheticFrom5815697(t *testing.T) {
	now := time.Now()
	base := now.Add(-time.Hour)
	tSec := base.Unix()
	u := tSec + 3600
	dir := t.TempDir()
	fpV2a := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200)   // V2_A
	fpV1a := aiGatewayFingerprintV1("n1", "svc", "10.0.0.1", "r1", float64(tSec)+0.10, 200) // H_A（取整到 T）
	fpV2x := aiGatewayFingerprint("n2", "other", "10.9.9.9", "x1", float64(u)+0.5, 200)     // V2_X（无关节点/服务/IP）
	if fpV1a == fpV2a || fpV1a == fpV2x {
		t.Fatal("fixture requires distinct hashes")
	}
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":5,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1","%s|%d"]}`,
		tSec, fpV2a, tSec, fpV1a, tSec, fpV1a, tSec, fpV2x, u)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	_, v2aOK := st.gatewaySeen[fpV2a]
	_, v2xOK := st.gatewaySeen[fpV2x]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if v1Len != 0 {
		_ = st.Close()
		t.Fatalf("5815697-retained synthetic H_A|T|1 must be dropped on fmt=5 upgrade: %d", v1Len)
	}
	if !v2aOK || !v2xOK {
		_ = st.Close()
		t.Fatal("V2_A and unrelated V2_X must survive upgrade")
	}
	if se == nil || !se.Approximate {
		_ = st.Close()
		t.Fatalf("irrecoverable fmt=5 ambiguity must mark series approximate: %+v", se)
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
		t.Fatalf("fmt=5 retained synthetic must not suppress B (lifetime 2, not 1): %+v", res.Rows)
	}
}

func TestAIGatewayFingerprintFmt5RefreshedV2Synthetic(t *testing.T) {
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
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":5,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d","%s|%d|1","%s|%d"]}`,
		tSec, fpV2a, v, fpV1a, tSec, fpV1a, tSec, fpV2x, u)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	v1Len := len(st.gatewaySeenV1)
	v2aTS := st.gatewaySeen[fpV2a]
	_, v2xOK := st.gatewaySeen[fpV2x]
	se := st.data[aiIPSeriesKey{NodeID: "n1", ServiceID: "svc", Source: protocol.AIIPSourceGateway, IP: "10.0.0.1"}]
	st.mu.Unlock()
	if v1Len != 0 {
		t.Fatalf("refreshed V2 must not defeat fmt=5 synthetic candidate drop: %d", v1Len)
	}
	if v2aTS != v || !v2xOK {
		t.Fatal("refreshed V2_A and unrelated V2_X must survive upgrade")
	}
	if se == nil || !se.Approximate {
		t.Fatalf("irrecoverable fmt=5 provenance ambiguity must mark series approximate: %+v", se)
	}
	// 重放 A（T+0.10，V2_A 去重）+ 亚秒区分的 B（T+0.20，取整指纹仍 H_A，兼容
	// 条目已丢弃，必须接受）：lifetime 2。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.10},
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec) + 0.20},
	}}, now)
	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 2 {
		t.Fatalf("refreshed V2 fingerprint must not suppress B (lifetime 2, not 1): %+v", res.Rows)
	}
}

func TestAIGatewayRecentOnlyTwoObsThenAggregate(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	// 轮询 1：X（10.0.0.8）两条 recent-only 请求（a1、a2）；ClientIPs 省略 X。
	st := newAIIPStatsStore(dir)
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "a1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(now.Unix() - 6)},
			{RequestID: "a2", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(now.Unix() - 5)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.9", Requests: 7}},
	}, now)
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 2 {
		_ = st.Close()
		t.Fatalf("recent-only first poll lifetime: %+v", res.Rows)
	}
	st.mu.Lock()
	bl, blOK := st.gwEvictedBaseline["n1|svc|gw|10.0.0.8"]
	st.mu.Unlock()
	if !blOK || bl.Counts.Requests != 2 {
		_ = st.Close()
		t.Fatalf("fallback baseline must advance for every accepted recent-only observation (2, not 1): %+v", bl)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 轮询 2（重启）：X 以聚合 3 重进 Top-32；a1/a2 去重、a3 新接受。
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "a1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(now.Unix() - 6)},
			{RequestID: "a2", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(now.Unix() - 5)},
			{RequestID: "a3", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(now.Unix() - 4)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.8", Requests: 3},
			{IP: "10.0.0.9", Requests: 7},
		},
	}, now.Add(time.Minute))
	res = st2.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		t.Fatalf("two recent-only observations before aggregate entry must yield lifetime 3 (not 4): %+v", res.Rows)
	}
}

func TestAIGatewayStaleHighWaterUpgradeReentry(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	tSec := now.Unix() - 30
	fpA := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "a1", float64(tSec), 200)
	fpB := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "a2", float64(tSec+1), 200)
	// 7aa4fa3 落盘的 fmt=7 文档：轮询 1 聚合 X=1（HW=1，更新时间 T），轮询 2 recent-only
	// 接受 a2（HW 停在 1，序列 lifetime=2，LastSeen=T+1 严格晚于 HW 更新时间）。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.8","requests":2,"approximate":true,"last_seen_unix":%d}],"gateway_seen":["%s|%d","%s|%d"],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.8","r":1,"u":%d}]}`,
		tSec+1, fpA, tSec, fpB, tSec+1, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	hw := st.gwHighWater["n1|svc|gw|10.0.0.8"]
	st.mu.Unlock()
	if hw.Counts.Requests != 2 {
		_ = st.Close()
		t.Fatalf("stale high-water mark must be reconciled to series lifetime on load (2, not 1): %+v", hw)
	}
	// 轮询 3：X 以聚合 3 重进 Top-32；a1/a2 去重、a3 新接受。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "a1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec)},
			{RequestID: "a2", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec + 1)},
			{RequestID: "a3", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec + 2)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.8", Requests: 3},
			{IP: "10.0.0.9", Requests: 4},
		},
	}, now.Add(2*time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("stale high-water re-entry after upgrade must yield lifetime 3 (not 4): %+v", res.Rows)
	}
}

func TestAIGatewayStaleHighWaterUpgradeReentrySameSecond(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	tSec := now.Unix() - 30
	mk := minuteKey(tSec)
	fpA := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "a1", float64(tSec)+0.05, 200)
	fpB := aiGatewayFingerprint("n1", "svc", "10.0.0.8", "a2", float64(tSec)+0.75, 200)
	if fpA == fpB {
		t.Fatal("fixture requires distinct hashes")
	}
	// 7aa4fa3 落盘的 fmt=7 文档：轮询 1 聚合 X=1（HW=1，更新时间 T），轮询 2
	// recent-only 接受 a2（HW 停在 T，序列 lifetime=2，LastSeen=T，分钟桶 T 内 2 条）。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.8","requests":2,"approximate":true,"last_seen_unix":%d,"min":{"%d":{"r":2}}}],"gateway_seen":["%s|%d","%s|%d"],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.8","r":1,"u":%d}]}`,
		tSec, mk, fpA, tSec, fpB, tSec, tSec)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	hw := st.gwHighWater["n1|svc|gw|10.0.0.8"]
	st.mu.Unlock()
	if hw.Counts.Requests != 2 {
		_ = st.Close()
		t.Fatalf("same-second stale high-water must be reconciled to series lifetime (2, not 1): %+v", hw)
	}
	// 轮询 3：X 以聚合 3 重进 Top-32；a1/a2 去重、a3 新接受。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "a1", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec) + 0.05},
			{RequestID: "a2", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec) + 0.75},
			{RequestID: "a3", ClientIP: "10.0.0.8", Status: 200, FinishedAtUnix: float64(tSec) + 2},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.8", Requests: 3},
		},
	}, now.Add(2*time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.8", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("same-second stale high-water re-entry after upgrade must yield lifetime 3 (not 4): %+v", res.Rows)
	}
}

func TestAIGatewayStaleHighWaterUpgradeReentryPreMinuteBucket(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	m := minuteKey(now.Unix() - 120)
	tA1 := m - 5  // 聚合 a1（上一分钟）
	tA2 := m + 20 // recent-only a2（hw.UpdatedAt 所在分钟，晚于 hw.UpdatedAt）
	tA3 := m + 35 // 重进聚合的新观察
	fpA1 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "a1", float64(tA1), 200)
	fpA2 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "a2", float64(tA2), 200)
	if fpA1 == fpA2 {
		t.Fatal("fixture requires distinct hashes")
	}
	// 7aa4fa3 落盘的 fmt=7 文档：轮询 1 聚合 1（HW=1，更新于 m+5），轮询 2
	// recent-only 接受 a2（HW 停在 m+5，序列 lifetime=2，LastSeen=m+20）。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":2,"approximate":true,"last_seen_unix":%d,"min":{"%d":{"r":1},"%d":{"r":1}}}],"gateway_seen":["%s|%d","%s|%d"],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.1","r":1,"u":%d}]}`,
		tA2, minuteKey(tA1), m, fpA1, tA1, fpA2, tA2, m+5)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	hw := st.gwHighWater["n1|svc|gw|10.0.0.1"]
	st.mu.Unlock()
	if hw.Counts.Requests != 2 {
		_ = st.Close()
		t.Fatalf("stale high-water with pre-hwMin bucket must absorb the hwMin minute bucket when LastSeen > UpdatedAt (2, not 1): %+v", hw)
	}
	// 轮询 3：X 以聚合 3 重进 Top-32；a2 去重、a3 新接受。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "a2", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tA2)},
			{RequestID: "a3", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tA3)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.1", Requests: 3},
		},
	}, now.Add(2*time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("stale high-water re-entry with pre-hwMin bucket must yield lifetime 3 (not 4): %+v", res.Rows)
	}
}

func TestAIGatewayStaleHighWaterUpgradeReentrySameSecondPreMinuteBucket(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	m := minuteKey(now.Unix() - 120)
	tA1 := m - 5     // 聚合 a1（上一分钟）
	tHW := m + 5     // hw 最后一次聚合更新 == 序列 LastSeen（a2 完成于 M+5.75，截断同秒）
	tA2 := m + 5     // a2 完成秒（int64 截断）
	tA3 := m + 35    // 重进聚合的新观察
	tA2Reg := m + 20 // a2 recent-only 接受（登记收录秒）
	fpA1 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "a1", float64(tA1), 200)
	fpA2 := aiGatewayFingerprint("n1", "svc", "10.0.0.1", "a2", float64(tA2)+0.75, 200)
	if fpA1 == fpA2 {
		t.Fatal("fixture requires distinct hashes")
	}
	// 7aa4fa3 落盘的 fmt=7 文档：轮询 1（M+5）聚合 1（HW=1，更新于 M+5）；轮询 2
	// （M+20）recent-only 接受 a2（HW 停在 M+5，LastSeen=M+5，分钟桶 M-60 与 M 各 1 条）。
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":2,"approximate":true,"last_seen_unix":%d,"min":{"%d":{"r":1},"%d":{"r":1}}}],"gateway_seen":["%s|%d","%s|%d"],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.1","r":1,"u":%d}]}`,
		tHW, minuteKey(tA1), m, fpA1, tHW, fpA2, tA2Reg, tHW)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	hw := st.gwHighWater["n1|svc|gw|10.0.0.1"]
	st.mu.Unlock()
	if hw.Counts.Requests != 2 {
		_ = st.Close()
		t.Fatalf("stale high-water with pre-hwMin bucket and equal LastSeen must absorb the hwMin minute bucket when pre <= HW (2, not 1): %+v", hw)
	}
	// 轮询 3（M+35）：X 以聚合 3 重进 Top-32；a2 去重、a3 新接受。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		RecentRequests: []protocol.AIGatewayRequestSample{
			{RequestID: "a2", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tA2) + 0.75},
			{RequestID: "a3", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tA3)},
		},
		ClientIPs: []protocol.AIGatewayClientIPStat{
			{IP: "10.0.0.1", Requests: 3},
		},
	}, now.Add(2*time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 3 {
		_ = st.Close()
		t.Fatalf("stale high-water re-entry with equal LastSeen and pre-hwMin bucket must yield lifetime 3 (not 4): %+v", res.Rows)
	}
}

func TestAIGatewayStaleHighWaterUnrelatedSeriesFingerprintNoOverAdvance(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	m := minuteKey(now.Unix() - 120)
	fpB := aiGatewayFingerprint("n1", "svc", "10.0.0.2", "b1", float64(m+18), 200)
	doc := fmt.Sprintf(`{"version":2,"gw_seen_fmt":7,"series":[`+
		`{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.1","requests":20,"approximate":true,"last_seen_unix":%d,"min":{"%d":{"r":10},"%d":{"r":10}}},`+
		`{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.2","requests":1,"approximate":true,"last_seen_unix":%d,"min":{"%d":{"r":1}}}`+
		`],"gateway_seen":["%s|%d"],"gw_high_water":[{"k":"n1|svc|gw|10.0.0.1","r":10,"u":%d}]}`,
		m+15, m-60, m, m+20, m, fpB, m+20, m+15)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	hw := st.gwHighWater["n1|svc|gw|10.0.0.1"]
	st.mu.Unlock()
	if hw.Counts.Requests != 10 {
		_ = st.Close()
		t.Fatalf("unrelated series fingerprint must not absorb this series' curMin (10, not 20): %+v", hw)
	}
	// M+30 重置后聚合增长到 20：增量 10。
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		ClientIPs: []protocol.AIGatewayClientIPStat{{IP: "10.0.0.1", Requests: 20}},
	}, now.Add(time.Minute))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 30 {
		_ = st.Close()
		t.Fatalf("unrelated series fingerprint must not swallow the post-reset delta (30, not 20): %+v", res.Rows)
	}
}

func TestAIGatewayFingerprintStatusChangeStableRequestIDDedup(t *testing.T) {
	now := time.Now()
	tSec := now.Unix() - 60
	dir := t.TempDir()
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 0, FinishedAtUnix: float64(tSec)},
	}}, now)
	st.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now.Add(30*time.Second))
	res := st.query(nil, aiIPQueryFilter{IP: "10.0.0.1", Window: "all"}, 0)
	if res.TotalReqs != 1 {
		_ = st.Close()
		t.Fatalf("status change with stable request ID must deduplicate (1, not 2): %+v", res.Rows)
	}
	// fmt=8 旧格式指纹兼容：盘上为含状态码的旧 V2 哈希，重放同观察去重。
	dir2 := t.TempDir()
	fpOld := aiGatewayFingerprintPreStatus("n1", "svc", "10.0.0.9", "r9", float64(tSec), 200)
	doc2 := fmt.Sprintf(`{"version":2,"gw_seen_fmt":8,"series":[{"node_id":"n1","service_id":"svc","source":"gateway","ip":"10.0.0.9","requests":1,"last_seen_unix":%d}],"gateway_seen":["%s|%d"]}`,
		tSec, fpOld, tSec)
	if err := os.WriteFile(filepath.Join(dir2, "ai-ip-stats.json"), []byte(doc2), 0o600); err != nil {
		t.Fatal(err)
	}
	st2 := newAIIPStatsStore(dir2)
	defer func() { _ = st2.Close() }()
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: []protocol.AIGatewayIPObservation{
		{RequestID: "r9", ClientIP: "10.0.0.9", Status: 200, FinishedAtUnix: float64(tSec)},
	}}, now)
	res2 := st2.query(nil, aiIPQueryFilter{IP: "10.0.0.9", Window: "all"}, 0)
	if res2.TotalReqs != 1 {
		_ = st2.Close()
		t.Fatalf("pre-status legacy fingerprint replay must deduplicate via compat set (1, not 2): %+v", res2.Rows)
	}
}
