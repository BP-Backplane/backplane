package master_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

	// 3. Built-in seed does not bundle heavy GLBs; syncing from remote archive populates them.
	for _, asset := range []string{
		"components/accelerators/nvidia/tesla-v100-sxm2/model.glb",
		"components/accelerators/nvidia/tesla-v100-sxm2/heatsink.glb",
	} {
		missReq := httptest.NewRequest(http.MethodGet, "/api/v1/blueprints/item/"+asset, nil)
		missRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(missRec, missReq)
		if missRec.Code != http.StatusNotFound {
			t.Fatalf("expected unsynced %s to return 404, got %d", asset, missRec.Code)
		}
	}

	var archiveBuf bytes.Buffer
	gz := gzip.NewWriter(&archiveBuf)
	tw := tar.NewWriter(gz)
	fakeGLB := append([]byte("glTF\x02\x00\x00\x00"), make([]byte, 16)...)
	for name, data := range map[string][]byte{
		"Backplane-Blueprint-main/catalog.json":                                                []byte(`{"version":"1.2","entries":[]}`),
		"Backplane-Blueprint-main/components/accelerators/nvidia/tesla-v100-sxm2/model.glb":    fakeGLB,
		"Backplane-Blueprint-main/components/accelerators/nvidia/tesla-v100-sxm2/heatsink.glb": fakeGLB,
	} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))}); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatalf("tar write %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}

	repoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/archive/main.tar.gz" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(archiveBuf.Bytes())
	}))
	defer repoSrv.Close()

	dataDir := t.TempDir()
	syncStore, err := master.NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore sync: %v", err)
	}
	syncSrv := master.NewServerWithExecutor(master.Config{DataDir: dataDir}, syncStore, master.NewHub(syncStore, nil), nil, nil)
	syncReq := httptest.NewRequest(http.MethodPost, "/api/v1/blueprints/sync", strings.NewReader(`{"repo_url":"`+repoSrv.URL+`"}`))
	syncReq.Header.Set("Content-Type", "application/json")
	syncRec := httptest.NewRecorder()
	syncSrv.Handler().ServeHTTP(syncRec, syncReq)
	if syncRec.Code != http.StatusOK {
		t.Fatalf("sync status=%d body=%s", syncRec.Code, syncRec.Body.String())
	}

	for _, asset := range []string{
		"components/accelerators/nvidia/tesla-v100-sxm2/model.glb",
		"components/accelerators/nvidia/tesla-v100-sxm2/heatsink.glb",
	} {
		glbReq := httptest.NewRequest(http.MethodGet, "/api/v1/blueprints/item/"+asset, nil)
		glbRec := httptest.NewRecorder()
		syncSrv.Handler().ServeHTTP(glbRec, glbReq)
		if glbRec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", asset, glbRec.Code, glbRec.Body.String())
		}
		if ct := glbRec.Header().Get("Content-Type"); ct != "model/gltf-binary" {
			t.Fatalf("%s Content-Type=%q, want model/gltf-binary", asset, ct)
		}
		if src := glbRec.Header().Get("X-Blueprint-Source"); src != "synced" {
			t.Fatalf("%s X-Blueprint-Source=%q, want synced", asset, src)
		}
		if raw := glbRec.Body.Bytes(); len(raw) < 12 || string(raw[:4]) != "glTF" {
			t.Fatalf("%s invalid header: len=%d", asset, len(raw))
		}
	}
}
