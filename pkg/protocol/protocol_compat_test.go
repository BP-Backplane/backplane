package protocol

// Master ↔ Agent 新旧版本互操作测试（协议兼容性红线）：
//   - 老 Master（按历史字段集解析）收到新 Agent 报文：新增字段必须被安全忽略，不得解析失败；
//   - 新 Master 收到老 Agent 报文：缺失字段回落零值，omitempty 新增字段不出现；
//   - 报文封装（Frame 信封）对新旧类型、未来类型保持稳定。

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

// ---------- 历史版本报文结构（模拟老版本代码，字段集冻结，勿"补新"） ----------

// legacyHeartbeatV1 为最早版本 Agent 上报的心跳载荷字段集。
type legacyHeartbeatV1 struct {
	NodeID        string  `json:"node_id"`
	TimestampUnix int64   `json:"timestamp_unix"`
	UptimeSec     uint64  `json:"uptime_sec"`
	MemUsedBytes  uint64  `json:"mem_used_bytes"`
	Load1         float64 `json:"load1"`
	Load5         float64 `json:"load5"`
	Load15        float64 `json:"load15"`
}

// legacyHeartbeatV2 为中间版本：新增存储与网卡指标，但尚无 disk/net_interfaces/latency。
type legacyHeartbeatV2 struct {
	NodeID            string             `json:"node_id"`
	AgentVersion      string             `json:"agent_version,omitempty"`
	TimestampUnix     int64              `json:"timestamp_unix"`
	UptimeSec         uint64             `json:"uptime_sec"`
	MemUsedBytes      uint64             `json:"mem_used_bytes"`
	CPUUsagePct       float64            `json:"cpu_usage_pct,omitempty"`
	StorageTotalBytes uint64             `json:"storage_total_bytes,omitempty"`
	StorageUsedBytes  uint64             `json:"storage_used_bytes,omitempty"`
	StoragePartitions []StoragePartition `json:"storage_partitions,omitempty"`
	NetRxBps          float64            `json:"net_rx_bps,omitempty"`
	NetTxBps          float64            `json:"net_tx_bps,omitempty"`
	Load1             float64            `json:"load1"`
	Load5             float64            `json:"load5"`
	Load15            float64            `json:"load15"`
}

// legacyHostSummaryV1 为最早版本主机摘要：无 DMI / 虚拟化 / BMC / IP 列表。
type legacyHostSummaryV1 struct {
	Hostname      string `json:"hostname"`
	OS            string `json:"os"`
	Kernel        string `json:"kernel"`
	Arch          string `json:"arch"`
	CPUCores      int    `json:"cpu_cores"`
	CPUModel      string `json:"cpu_model,omitempty"`
	MemTotalBytes uint64 `json:"mem_total_bytes"`
	MemUsedBytes  uint64 `json:"mem_used_bytes"`
	UptimeSec     uint64 `json:"uptime_sec"`
}

// ---------- 1. 新 Agent → 老 Master ----------

func TestCompatNewAgentHeartbeatToOldMaster(t *testing.T) {
	// 新版 Agent 报文包含全部新增字段（disk/net_interfaces/latency_ms 等）。
	newer := HeartbeatPayload{
		NodeID:            "node-new",
		AgentVersion:      "9.9.9",
		TimestampUnix:     1733550000,
		UptimeSec:         7200,
		MemUsedBytes:      4096,
		CPUUsagePct:       12.5,
		StorageTotalBytes: 1 << 40,
		StorageUsedBytes:  1 << 30,
		StoragePartitions: []StoragePartition{{Device: "/dev/sda1", MountPoint: "/", TotalBytes: 1 << 40}},
		NetRxBps:          100, NetTxBps: 200,
		DiskReadBps:   1024,
		DiskWriteBps:  2048,
		DiskIOPS:      33.5,
		NetInterfaces: []InterfaceThroughput{{Name: "eth0", IPs: []string{"10.0.0.2"}, RxBps: 1, TxBps: 2}},
		LatencyMs:     4.25,
		Load1:         0.5, Load5: 0.6, Load15: 0.7,
	}
	raw, err := json.Marshal(newer)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	// 老 Master（v1 字段集）必须能解析，且老字段值正确，新增字段被忽略。
	var v1 legacyHeartbeatV1
	if err := json.Unmarshal(raw, &v1); err != nil {
		t.Fatalf("老 Master 解析新 Agent 心跳失败: %v", err)
	}
	if v1.NodeID != "node-new" || v1.UptimeSec != 7200 || v1.Load1 != 0.5 {
		t.Fatalf("老字段解析错误: %+v", v1)
	}

	// 老 Master（v2 字段集）同样必须成功，且看不到更新版本字段。
	var v2 legacyHeartbeatV2
	if err := json.Unmarshal(raw, &v2); err != nil {
		t.Fatalf("老 Master 解析新 Agent 心跳(v2)失败: %v", err)
	}
	if v2.AgentVersion != "9.9.9" || len(v2.StoragePartitions) != 1 {
		t.Fatalf("老字段(v2)解析错误: %+v", v2)
	}
	m := mustJSON(t, newer)
	for _, k := range []string{"disk_read_bps", "net_interfaces", "latency_ms", "disk_iops"} {
		if _, ok := m[k]; !ok {
			t.Errorf("新 Agent 报文缺少字段 %q", k)
		}
	}
}

func TestCompatOldAgentHeartbeatToNewMaster(t *testing.T) {
	// 老 Agent（v1）发出的最小心跳 JSON。
	oldJSON := `{"node_id":"node-old","timestamp_unix":1700000000,"uptime_sec":10,"mem_used_bytes":20,"load1":0.1,"load5":0.2,"load15":0.3}`
	var got HeartbeatPayload
	if err := json.Unmarshal([]byte(oldJSON), &got); err != nil {
		t.Fatalf("新 Master 解析老 Agent 心跳失败: %v", err)
	}
	if got.NodeID != "node-old" || got.TimestampUnix != 1700000000 || got.Load15 != 0.3 {
		t.Fatalf("老字段解析错误: %+v", got)
	}
	// 新字段回落零值，绝不能被臆造。
	if got.AgentVersion != "" || got.LatencyMs != 0 || got.DiskReadBps != 0 ||
		len(got.NetInterfaces) != 0 || len(got.StoragePartitions) != 0 {
		t.Fatalf("新增字段未回落零值: %+v", got)
	}
	// 新 Master 原样转发/回存时，omitempty 新增字段不得凭空出现。
	m := mustJSON(t, got)
	for _, k := range []string{"agent_version", "latency_ms", "net_interfaces", "disk_read_bps"} {
		if _, ok := m[k]; ok {
			t.Errorf("omitempty 新增字段 %q 不应出现在零值 JSON 中", k)
		}
	}
}

func TestCompatOldHostSummaryToNewMaster(t *testing.T) {
	oldJSON := `{"hostname":"old-host","os":"linux","kernel":"5.10.0","arch":"amd64","cpu_cores":4,"mem_total_bytes":8,"mem_used_bytes":4,"uptime_sec":100}`
	var got HostSummary
	if err := json.Unmarshal([]byte(oldJSON), &got); err != nil {
		t.Fatalf("新 Master 解析老 HostSummary 失败: %v", err)
	}
	if got.Hostname != "old-host" || got.CPUCores != 4 {
		t.Fatalf("老字段解析错误: %+v", got)
	}
	if got.DMI != (DMIInfo{}) || got.Virtualization != (VirtPlatformInfo{}) || got.BMC != (BMCInfo{}) {
		t.Fatalf("新增结构体字段未回落零值: %+v", got)
	}
	if len(got.PrimaryIPs) != 0 || got.StorageTotalBytes != 0 {
		t.Fatalf("新增字段未回落零值: %+v", got)
	}
}

func TestCompatNewHostSummaryToOldMaster(t *testing.T) {
	newer := HostSummary{
		Hostname: "new-host", OS: "linux", Kernel: "6.6.0", Arch: "amd64",
		CPUCores: 8, MemTotalBytes: 16, MemUsedBytes: 8, UptimeSec: 5,
		DMI:               DMIInfo{SysVendor: "Dell Inc."},
		Virtualization:    VirtPlatformInfo{Platform: "kvm"},
		BMC:               BMCInfo{IP: "10.9.9.9", Channel: 1},
		PrimaryIPs:        []string{"10.0.0.5"},
		StoragePartitions: []StoragePartition{{Device: "nvme0n1", MountPoint: "/"}},
	}
	raw, err := json.Marshal(newer)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var old legacyHostSummaryV1
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatalf("老 Master 解析新 HostSummary 失败: %v", err)
	}
	if old.Hostname != "new-host" || old.CPUCores != 8 {
		t.Fatalf("老字段解析错误: %+v", old)
	}
}

// ---------- 2. Frame 信封兼容性 ----------

func TestCompatFrameEnvelopeStable(t *testing.T) {
	// 老 Master 解析新 Agent 构造的 command_resp 帧：未知 payload 内部键被忽略。
	payload, err := json.Marshal(CommandResponse{OK: true, Output: "ok", Data: map[string]any{"brand_new_key": 1}})
	if err != nil {
		t.Fatal(err)
	}
	oldResp := struct {
		OK     bool   `json:"ok"`
		Output string `json:"output"`
	}{}
	if err := json.Unmarshal(payload, &oldResp); err != nil {
		t.Fatalf("老 Master 解析新 command_resp 失败: %v", err)
	}
	if !oldResp.OK || oldResp.Output != "ok" {
		t.Fatalf("老字段解析错误: %+v", oldResp)
	}

	// 未来版本的新 FrameType 字符串：新 Master 必须能解码信封不报错（按未知类型处理由上层决定）。
	var f Frame
	if err := json.Unmarshal([]byte(`{"type":"future_frame","seq":9,"payload":{"x":1}}`), &f); err != nil {
		t.Fatalf("未知 FrameType 解码失败: %v", err)
	}
	if f.Type != "future_frame" || f.Seq != 9 {
		t.Fatalf("信封解析错误: %+v", f)
	}
}

func TestCompatFrameRoundTripAcrossVersions(t *testing.T) {
	// 模拟完整链路：新 Agent 组帧 → 老 Master 解帧并解析老字段。
	frame, err := NewFrame(FrameHostUpdate, 42, legacyHostSummaryV1{Hostname: "h", OS: "linux", Kernel: "k", Arch: "amd64", CPUCores: 2})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := WriteFrame(&buf, frame); err != nil {
		t.Fatal(err)
	}
	got, err := ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if got.Type != FrameHostUpdate || got.Seq != 42 {
		t.Fatalf("帧头错误: %+v", got)
	}
	var hs legacyHostSummaryV1
	if err := json.Unmarshal(got.Payload, &hs); err != nil {
		t.Fatal(err)
	}
	if hs.Hostname != "h" || hs.CPUCores != 2 {
		t.Fatalf("payload 解析错误: %+v", hs)
	}
}

func TestCompatEnrollRequestResponseStable(t *testing.T) {
	// 老 Agent  Enrollment 报文（只有 token/agent_version/host 核心键）→ 新 Master。
	oldReq := `{"token":"t","agent_version":"1.0.0","host":{"hostname":"h","os":"linux","kernel":"k","arch":"amd64","cpu_cores":1,"mem_total_bytes":1,"mem_used_bytes":1,"uptime_sec":1}}`
	var req EnrollRequest
	if err := json.Unmarshal([]byte(oldReq), &req); err != nil {
		t.Fatalf("新 Master 解析老 EnrollRequest 失败: %v", err)
	}
	if req.Token != "t" || req.Host.Hostname != "h" {
		t.Fatalf("老字段解析错误: %+v", req)
	}

	// 新 Master 响应老 Agent：老 Agent 只认三个核心字段。
	resp := EnrollResponse{NodeID: "n", NodeSecret: "s", HeartbeatIntervalSec: 30}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	oldResp := struct {
		NodeID               string `json:"node_id"`
		NodeSecret           string `json:"node_secret"`
		HeartbeatIntervalSec int    `json:"heartbeat_interval_sec"`
	}{}
	if err := json.Unmarshal(raw, &oldResp); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(oldResp, struct {
		NodeID               string `json:"node_id"`
		NodeSecret           string `json:"node_secret"`
		HeartbeatIntervalSec int    `json:"heartbeat_interval_sec"`
	}{"n", "s", 30}) {
		t.Fatalf("老 Agent 视角响应错误: %+v", oldResp)
	}
}

// ---------- 3. omitempty 冻结：新增可选字段缺失时零值稳定 ----------

func TestCompatOmittedOptionalFieldsStayZero(t *testing.T) {
	// 显式构造缺失全部 omitempty 字段的 JSON，验证反序列化后全部为零值。
	jsons := map[string]any{
		`{"host":"h","mode":"tcp","port":80}`:        NetProbeRequest{Host: "h", Mode: "tcp", Port: 80},
		`{"target_ip":"10.0.0.1","operation":"off"}`: BmcPowerRequest{TargetIP: "10.0.0.1", Operation: "off"},
		`{"ips":[]}`: BmcBatchProbeRequest{IPs: []string{}},
		`{"engine":"docker","container":"c","tail":10}`:            RuntimeLogsRequest{Engine: "docker", Container: "c", Tail: 10},
		`{"engine":"docker","op":"restart","instance":"i"}`:        RuntimeControlRequest{Engine: "docker", Op: "restart", Instance: "i"},
		`{"download_url":"http://x"}`:                              AgentSelfUpdateRequest{DownloadURL: "http://x"},
		`{"heartbeat_interval_sec":30,"topology_interval_sec":60}`: AgentIntervalsConfig{HeartbeatIntervalSec: 30, TopologyIntervalSec: 60},
	}
	for raw, want := range jsons {
		v := reflect.New(reflect.TypeOf(want))
		if err := json.Unmarshal([]byte(raw), v.Interface()); err != nil {
			t.Errorf("解析 %q: %v", raw, err)
			continue
		}
		got := reflect.DeepEqual(v.Elem().Interface(), want)
		if !got {
			t.Errorf("字段缺失时未回落零值: %s -> %+v", raw, v.Elem().Interface())
		}
	}
}
