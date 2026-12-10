package protocol

// 协议类型 JSON 契约测试：全类型序列化/反序列化往返、omitempty 行为、必填字段存在性。
// 使用反射自动填充所有字段，保证新增字段只要被本表收录即可自动获得往返覆盖。

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// fillAll 递归填充 v 指向的值：字符串置 "x"、数值置非零、指针/切片/映射置单元素。
func fillAll(v reflect.Value, depth int) {
	if depth > 4 || !v.CanSet() {
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(3)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(3)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1.5)
	case reflect.Ptr:
		v.Set(reflect.New(v.Type().Elem()))
		fillAll(v.Elem(), depth+1)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillAll(v.Index(0), depth+1)
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		k := reflect.New(v.Type().Key()).Elem()
		fillAll(k, depth+1)
		val := reflect.New(v.Type().Elem()).Elem()
		fillAll(val, depth+1)
		m.SetMapIndex(k, val)
		v.Set(m)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			fillAll(v.Field(i), depth+1)
		}
	}
}

// protocolTypeSamples 收录 pkg/protocol 全部纯数据协议类型（零值即可，字段由反射填充）。
var protocolTypeSamples = []any{
	// protocol.go
	DMIInfo{}, VirtPlatformInfo{}, BMCInfo{}, StoragePartition{}, HostSummary{},
	SensorReading{}, PortBinding{}, HCCSLinkMetric{}, HCCSCardStatus{},
	GPUInterconnectStatus{}, GPUDynamicMetric{}, RAIDMember{}, RAIDArray{},
	DmesgEntry{}, BmcPowerRequest{}, BmcBatchProbeRequest{}, BmcBatchProbeItem{},
	BmcBatchProbeResponse{}, NodeTopologyReport{}, EnrollRequest{}, EnrollResponse{},
	InterfaceThroughput{}, HeartbeatPayload{}, CommandRequest{}, CommandResponse{},
	// settings.go
	AgentIntervalsConfig{}, AgentSelfUpdateRequest{},
	// ai.go
	AIGPUProcess{}, AIModelInfo{}, AIMetricsSnapshot{}, AIServiceCapabilities{},
	AIServiceRecord{}, ManualAIEndpoint{}, AIServicesSnapshot{}, AIBenchmarkResult{},
	AITrendPoint{},
	// terminal_files.go
	ExecTarget{}, TerminalOpenRequest{}, FileEntry{}, FileListResult{},
	FileReadResult{}, FileStreamRequest{}, FileStreamMeta{},
	WindowsFileAttributes{}, WindowsACE{}, WindowsFileSecurity{},
	// webservices.go
	WebSvcDiscovery{}, WebSvcTargetConfig{}, WebSvcTargetView{}, WebSvcMetric{},
	DiagFinding{}, PerfAnalysisReport{},
	// runtime.go
	RuntimeEngineInfo{}, RuntimeInstance{}, RuntimeListResult{},
	RuntimeLogsRequest{}, RuntimeLogsResult{}, RuntimeControlRequest{}, RuntimeControlResult{},
	// netprobe.go
	NetProbeRequest{},
}

// TestProtocolTypesRoundTrip 全填充后 marshal→unmarshal，要求与原值完全一致。
func TestProtocolTypesRoundTrip(t *testing.T) {
	for _, sample := range protocolTypeSamples {
		name := reflect.TypeOf(sample).String()
		t.Run(name, func(t *testing.T) {
			v := reflect.New(reflect.TypeOf(sample)).Elem()
			fillAll(v, 0)
			original := reflect.New(v.Type()).Elem()
			original.Set(v)

			b, err := json.Marshal(v.Interface())
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			decoded := reflect.New(v.Type()).Elem()
			if err := json.Unmarshal(b, decoded.Addr().Interface()); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if !reflect.DeepEqual(original.Interface(), decoded.Interface()) {
				t.Fatalf("roundtrip mismatch:\n original=%+v\n decoded =%+v", original.Interface(), decoded.Interface())
			}
		})
	}
}

// TestProtocolTypesOmitEmpty 零值序列化时：带 omitempty 的字段不得出现在 JSON 中，
// 不带 omitempty 的字段必须出现（防止误加 omitempty 破坏老 Master 解析）。
func TestProtocolTypesOmitEmpty(t *testing.T) {
	for _, sample := range protocolTypeSamples {
		name := reflect.TypeOf(sample).String()
		t.Run(name, func(t *testing.T) {
			v := reflect.New(reflect.TypeOf(sample)).Elem()
			b, err := json.Marshal(v.Interface())
			if err != nil {
				t.Fatalf("marshal zero value: %v", err)
			}
			var m map[string]any
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatalf("unmarshal into map: %v", err)
			}
			st := reflect.TypeOf(sample)
			for i := 0; i < st.NumField(); i++ {
				field := st.Field(i)
				key := strings.Split(field.Tag.Get("json"), ",")[0]
				if key == "" || key == "-" {
					continue
				}
				_, present := m[key]
				omitempty := strings.Contains(field.Tag.Get("json"), "omitempty")
				// encoding/json 的 omitempty 对 struct 类型不生效（零值 struct 仍会序列化）。
				isStruct := field.Type.Kind() == reflect.Struct
				if omitempty && present && !isStruct {
					t.Errorf("零值字段 %s 带 omitempty 却出现在 JSON 中", field.Name)
				}
				if !omitempty && !present {
					t.Errorf("必填字段 %s（无 omitempty）缺失于 JSON", field.Name)
				}
			}
		})
	}
}

// TestProtocolConstantValues 冻结跨版本契约的常量值（改动即为破坏性变更）。
func TestProtocolConstantValues(t *testing.T) {
	cases := map[string]string{
		"heartbeat":       string(FrameHeartbeat),
		"host_update":     string(FrameHostUpdate),
		"topology_report": string(FrameTopologyReport),
		"command_req":     string(FrameCommandReq),
		"command_resp":    string(FrameCommandResp),
		"terminal_open":   string(FrameTerminalOpen),
		"file_download":   string(FrameFileDownload),
		"file_upload":     string(FrameFileUpload),
		"ack":             string(FrameAck),
		"error":           string(FrameError),
	}
	for want, got := range cases {
		if got != want {
			t.Errorf("FrameType 常量 %q != %q", got, want)
		}
	}
	if HeaderNodeID != "X-Backplane-Node-ID" || HeaderNodeSecret != "X-Backplane-Node-Secret" {
		t.Errorf("WebSocket 认证头常量被改动: %q %q", HeaderNodeID, HeaderNodeSecret)
	}
	if MaxFrameSize != 32<<20 {
		t.Errorf("MaxFrameSize = %d，跨版本冻结为 32MiB", MaxFrameSize)
	}
	if StreamChunkSize != 256*1024 {
		t.Errorf("StreamChunkSize = %d，冻结为 256KiB", StreamChunkSize)
	}
}
