package master_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"git.itouc.cn/Backplane/backplane/internal/master"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestBlueprintCatalogAndNodeMatching(t *testing.T) {
	store, err := master.NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	for _, node := range []*master.NodeRecord{
		{
			ID:     "node-r730",
			Status: graph.StatusOnline,
			Host: protocol.HostSummary{
				Hostname: "host1",
				DMI:      protocol.DMIInfo{SysVendor: "Dell Inc.", ProductName: "PowerEdge R730", BoardName: "0WCJNT"},
			},
		},
		{
			ID:     "node-at3500",
			Status: graph.StatusOnline,
			Host: protocol.HostSummary{
				Hostname: "ubuntu",
				DMI:      protocol.DMIInfo{SysVendor: "HUAKUN", ProductName: "HuaKun AT3500 G3", BoardName: "IT21SK4E"},
			},
		},
		{
			ID:     "node-nf5468",
			Status: graph.StatusOnline,
			Host: protocol.HostSummary{
				Hostname: "c500",
				DMI:      protocol.DMIInfo{SysVendor: "Inspur", ProductName: "NF5468M6", BoardName: "NF5468M6"},
			},
		},
		{
			ID:     "node-unknown",
			Status: graph.StatusOnline,
			Host: protocol.HostSummary{
				Hostname: "win-vm",
			},
		},
	} {
		if err := store.SaveNode(node); err != nil {
			t.Fatalf("SaveNode(%s): %v", node.ID, err)
		}
	}

	hub := master.NewHub(store, nil)
	srv := master.NewServerWithExecutor(master.Config{}, store, hub, nil, nil)

	// 1. Catalog should list all 6 seed models.
	cReq := httptest.NewRequest(http.MethodGet, "/api/v1/blueprints/catalog", nil)
	cRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(cRec, cReq)
	if cRec.Code != http.StatusOK {
		t.Fatalf("catalog status=%d body=%s", cRec.Code, cRec.Body.String())
	}
	var catResp struct {
		Source  string                         `json:"source"`
		Entries []master.BlueprintCatalogEntry `json:"entries"`
	}
	if err := json.Unmarshal(cRec.Body.Bytes(), &catResp); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	if catResp.Source != "builtin" || len(catResp.Entries) != 8 {
		t.Fatalf("unexpected catalog resp: source=%s count=%d", catResp.Source, len(catResp.Entries))
	}

	// 2. Match known models and verify unknown returns matched=false gracefully.
	for _, tc := range []struct {
		nodeID    string
		wantMatch bool
		wantID    string
	}{
		{nodeID: "node-r730", wantMatch: true, wantID: "servers/dell/poweredge-r730"},
		{nodeID: "node-at3500", wantMatch: true, wantID: "servers/huakun/at3500-g3"},
		{nodeID: "node-nf5468", wantMatch: true, wantID: "servers/inspur/nf5468m6"},
		{nodeID: "node-unknown", wantMatch: false, wantID: ""},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/nodes/"+tc.nodeID+"/blueprint", nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("match %s status=%d body=%s", tc.nodeID, rec.Code, rec.Body.String())
		}
		var resp master.BlueprintMatchResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode match %s: %v", tc.nodeID, err)
		}
		if resp.Matched != tc.wantMatch {
			t.Fatalf("match %s got matched=%v, want %v", tc.nodeID, resp.Matched, tc.wantMatch)
		}
		if tc.wantMatch && (resp.Entry == nil || resp.Entry.ID != tc.wantID || len(resp.Blueprint) == 0) {
			t.Fatalf("match %s unexpected entry=%+v bpLen=%d", tc.nodeID, resp.Entry, len(resp.Blueprint))
		}
	}

	// 3. Built-in shared non-PCIe SXM2 accelerator & heatsink GLBs should be served with glTF binary MIME type.
	for _, asset := range []string{
		"components/accelerators/nvidia/tesla-v100-sxm2/model.glb",
		"components/accelerators/nvidia/tesla-v100-sxm2/heatsink.glb",
	} {
		glbReq := httptest.NewRequest(http.MethodGet, "/api/v1/blueprints/item/"+asset, nil)
		glbRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(glbRec, glbReq)
		if glbRec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", asset, glbRec.Code, glbRec.Body.String())
		}
		if ct := glbRec.Header().Get("Content-Type"); ct != "model/gltf-binary" {
			t.Fatalf("%s Content-Type=%q, want model/gltf-binary", asset, ct)
		}
		if raw := glbRec.Body.Bytes(); len(raw) < 12 || string(raw[:4]) != "glTF" {
			t.Fatalf("%s invalid header: len=%d", asset, len(raw))
		}
	}
}
