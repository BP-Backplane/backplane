package master

// 拓扑聚合补充单测：mergeBoundRedfishSensors 各分支（纯函数 + 缓存注入）、
// handleTopology 两种模式（include=children / 集群视图）、handleSaveNodeLayout 错误路径。

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestMergeBoundRedfishSensors(t *testing.T) {
	newSrv := func(cached map[string]any) *Server {
		s := &Server{applianceCache: map[string]map[string]any{}}
		if cached != nil {
			s.applianceCache["10.0.0.1"] = map[string]any{"redfish": cached}
		}
		return s
	}
	node := &NodeRecord{Host: protocol.HostSummary{BMC: protocol.BMCInfo{IP: "10.0.0.1"}}}
	noBMC := &NodeRecord{}

	// nil 入参与无 BMC IP：直接返回。
	rep := &protocol.NodeTopologyReport{}
	s := newSrv(map[string]any{"fans": []any{}})
	s.mergeBoundRedfishSensors(nil, rep)
	s.mergeBoundRedfishSensors(node, nil)
	s.mergeBoundRedfishSensors(noBMC, rep)
	if len(rep.Sensors) != 0 {
		t.Fatalf("nil/no-BMC inputs must be no-ops: %+v", rep.Sensors)
	}

	// 无缓存 / 缓存无 redfish 键：无副作用。
	s2 := newSrv(nil)
	s2.mergeBoundRedfishSensors(node, rep)
	s3 := newSrv2(map[string]any{"other": 1})
	s3.mergeBoundRedfishSensors(node, rep)
	if len(rep.Sensors) != 0 {
		t.Fatalf("missing cache must be no-op: %+v", rep.Sensors)
	}

	// 风扇合并：默认单位 RPM；缺 name/value 的条目跳过；非 map 条目跳过。
	s4 := newSrv(map[string]any{"fans": []any{
		map[string]any{"name": "FAN1", "value": 5000.0},
		map[string]any{"name": "", "value": 1.0},
		map[string]any{"value": 2.0},
		"not-a-map",
		map[string]any{"name": "FAN2", "value": 6000.0, "unit": "RPM"},
	}})
	rep2 := &protocol.NodeTopologyReport{}
	s4.mergeBoundRedfishSensors(node, rep2)
	if len(rep2.Sensors) != 2 || rep2.Sensors[0].Unit != "RPM" || rep2.Sensors[0].Source != "redfish" {
		t.Fatalf("fan merge failed: %+v", rep2.Sensors)
	}

	// 已有 fan 读数时不重复合并风扇，但功耗仍合并。
	rep3 := &protocol.NodeTopologyReport{Sensors: []protocol.SensorReading{{Name: "existing", Kind: "fan", Value: 1}}}
	s4.mergeBoundRedfishSensors(node, rep3)
	if len(rep3.Sensors) != 1 {
		t.Fatalf("existing fans must block merge: %+v", rep3.Sensors)
	}

	// 功耗合并：watts>0 才追加。
	rep4 := &protocol.NodeTopologyReport{}
	s5 := newSrv(map[string]any{"power_watts": 350.0})
	s5.mergeBoundRedfishSensors(node, rep4)
	if len(rep4.Sensors) != 1 || rep4.Sensors[0].Kind != "power" || rep4.Sensors[0].Value != 350 {
		t.Fatalf("power merge failed: %+v", rep4.Sensors)
	}
	rep5 := &protocol.NodeTopologyReport{}
	s6 := newSrv(map[string]any{"power_watts": 0.0})
	s6.mergeBoundRedfishSensors(node, rep5)
	if len(rep5.Sensors) != 0 {
		t.Fatalf("zero watts must not merge: %+v", rep5.Sensors)
	}

	// redfish 值经 JSON 二次编解码（非 map[string]any 形态）也能解析。
	s7 := &Server{applianceCache: map[string]map[string]any{}}
	s7.applianceCache["10.0.0.1"] = map[string]any{"redfish": json.RawMessage(`{"power_watts": 120}`)}
	rep6 := &protocol.NodeTopologyReport{}
	s7.mergeBoundRedfishSensors(node, rep6)
	if len(rep6.Sensors) != 1 || rep6.Sensors[0].Value != 120 {
		t.Fatalf("raw JSON redfish merge failed: %+v", rep6.Sensors)
	}
}

func newSrv2(cached map[string]any) *Server {
	s := &Server{applianceCache: map[string]map[string]any{"10.0.0.1": cached}}
	return s
}

func TestHandleTopologyAggregation(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	host := NodeRecord{
		ID:     "h1",
		Status: graph.StatusOnline,
		Host: protocol.HostSummary{
			Hostname:     "hypervisor",
			PrimaryIPs:   []string{"192.168.1.10"},
			PrimaryCIDRs: []string{"192.168.1.0/24"},
		},
	}
	if err := store.SaveNode(&host); err != nil {
		t.Fatal(err)
	}
	// 拓扑报告：SWITCH + VM 子节点 + ARP 邻居。
	report := protocol.NodeTopologyReport{
		Graph: graph.TopologyGraph{
			Nodes: []graph.Node{
				{ID: "h1", Kind: graph.KindHost, Name: "hypervisor"},
				{ID: "sw1", Kind: graph.KindSwitch, Name: "switch"},
				{ID: "vm1", Kind: graph.KindVM, Name: "vm1", Metadata: map[string]any{"macs": []string{"AA:BB:CC:DD:EE:01"}}},
			},
			Edges: []graph.Edge{{ID: "e1", From: "h1", To: "sw1", Relation: graph.RelConnectsTo}},
		},
	}
	if err := store.SaveTopologyReport("h1", report); err != nil {
		t.Fatal(err)
	}

	logger := log.New(io.Discard, "", 0)
	hub := NewHub(store, logger)
	t.Cleanup(hub.CloseAll)
	srv := NewServer(Config{DataDir: dir}, store, hub, logger)
	t.Cleanup(func() { _ = srv.Close() })

	// 集群视图：包含主机与交换机/VM 子节点及边。
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/topology", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("topology status = %d", rec.Code)
	}
	var topo graph.TopologyGraph
	if err := json.Unmarshal(rec.Body.Bytes(), &topo); err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, n := range topo.Nodes {
		ids[n.ID] = true
	}
	for _, want := range []string{"h1", "sw1", "vm1"} {
		if !ids[want] {
			t.Errorf("topology missing node %s: %+v", want, topo.Nodes)
		}
	}
	if len(topo.Edges) == 0 {
		t.Error("topology missing edges")
	}

	// include=children 模式。
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/topology?include=children", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("children topology status = %d", rec.Code)
	}
	var topo2 graph.TopologyGraph
	if err := json.Unmarshal(rec.Body.Bytes(), &topo2); err != nil {
		t.Fatal(err)
	}
	if len(topo2.Nodes) == 0 {
		t.Error("children topology empty")
	}
}

func TestHandleSaveNodeLayoutErrors(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	logger := log.New(io.Discard, "", 0)
	hub := NewHub(store, logger)
	t.Cleanup(hub.CloseAll)
	srv := NewServer(Config{DataDir: dir}, store, hub, logger)
	t.Cleanup(func() { _ = srv.Close() })

	// 未找到节点。
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/nodes/missing/topology/layout", strings.NewReader(`{}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing node expected 404, got %d", rec.Code)
	}

	// 非法 JSON。
	if err := store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h"}}); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/nodes/n1/topology/layout", strings.NewReader("{bad")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid layout expected 400, got %d", rec.Code)
	}
}
