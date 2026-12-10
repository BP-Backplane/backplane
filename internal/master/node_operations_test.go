package master

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BP-Backplane/backplane/pkg/graph"
	"github.com/BP-Backplane/backplane/pkg/protocol"
)

type inspectionExecutor struct {
	calls chan string
}

func (e inspectionExecutor) HasSession(string) bool { return true }
func (e inspectionExecutor) ActiveCount() int       { return 1 }
func (e inspectionExecutor) ExecuteCommand(_ context.Context, id string, cmd protocol.CommandRequest) (*protocol.CommandResponse, error) {
	e.calls <- id + ":" + cmd.Action
	return &protocol.CommandResponse{OK: true, Output: "", Data: map[string]any{"services": []map[string]any{{"name": "web.service", "active_state": "failed"}}}}, nil
}

func TestGroupInspectionTargetsEnrolledGroupAndReportsOfflineNodes(t *testing.T) {
	server, _ := alertTestServer(t)
	executor := inspectionExecutor{calls: make(chan string, 3)}
	server.executor = executor
	for _, node := range []NodeRecord{
		{ID: "in", Status: graph.StatusOnline, Meta: NodeMeta{Group: "prod"}},
		{ID: "offline", Status: graph.StatusOffline, Meta: NodeMeta{Group: "prod"}},
		{ID: "other", Status: graph.StatusOnline, Meta: NodeMeta{Group: "dev"}},
	} {
		if err := server.store.SaveNode(&node); err != nil {
			t.Fatal(err)
		}
	}
	request := func(body string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/inspections", strings.NewReader(body)))
		return recorder
	}
	if got := request(`{"group":"prod","check":"service_control"}`); got.Code != http.StatusBadRequest {
		t.Fatalf("unexpected status for unsupported check: %d", got.Code)
	}
	result := request(`{"group":"prod","check":"services"}`)
	if result.Code != http.StatusOK || !strings.Contains(result.Header().Get("Content-Type"), "ndjson") {
		t.Fatalf("unexpected response: %d %s", result.Code, result.Body.String())
	}
	decoder := json.NewDecoder(result.Body)
	var header struct{ Total int }
	if err := decoder.Decode(&header); err != nil || header.Total != 2 {
		t.Fatalf("bad header: %+v, %v", header, err)
	}
	results := make(map[string]nodeOperationResult)
	for range header.Total {
		var row nodeOperationResult
		if err := decoder.Decode(&row); err != nil {
			t.Fatal(err)
		}
		results[row.NodeID] = row
	}
	if results["in"].Status != "success" || !strings.Contains(results["in"].Message, "web.service") || results["offline"].Status != "offline" {
		t.Fatalf("unexpected results: %+v", results)
	}
	if len(executor.calls) != 1 || <-executor.calls != "in:services_snapshot" {
		t.Fatal("unexpected agent commands")
	}
}
