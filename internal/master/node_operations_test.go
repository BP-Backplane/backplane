package master

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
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

// multiCheckExecutor returns a distinct payload per agent action so each
// inspected action produces its own findings/severity.
type multiCheckExecutor struct {
	calls chan string
}

func (e multiCheckExecutor) HasSession(string) bool { return true }
func (e multiCheckExecutor) ActiveCount() int       { return 3 }
func (e multiCheckExecutor) ExecuteCommand(_ context.Context, id string, cmd protocol.CommandRequest) (*protocol.CommandResponse, error) {
	e.calls <- id + ":" + cmd.Action
	switch cmd.Action {
	case "services_snapshot":
		return &protocol.CommandResponse{OK: true, Data: map[string]any{"services": []map[string]any{
			{"name": "nginx", "active_state": "failed"},
			{"name": "sshd", "active_state": "active"},
		}}}, nil
	case "disk_smart":
		return &protocol.CommandResponse{OK: true, Data: map[string]any{"disk_management": map[string]any{
			"physical_disks": []map[string]any{
				{"device": "/dev/sda", "health_status": "OK"},
				{"device": "/dev/sdb", "health_status": "FAILED"},
			},
		}}}, nil
	default:
		return &protocol.CommandResponse{OK: true, Output: "BUG: soft lockup"}, nil
	}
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
	if results["offline"].Severity != "offline" {
		t.Fatalf("expected offline severity, got %+v", results["offline"])
	}
	if len(executor.calls) != 1 || <-executor.calls != "in:services_snapshot" {
		t.Fatal("unexpected agent commands")
	}
}

func TestGroupInspectionWithMultipleChecks(t *testing.T) {
	server, _ := alertTestServer(t)
	executor := multiCheckExecutor{calls: make(chan string, 8)}
	server.executor = executor
	for _, node := range []NodeRecord{
		{ID: "node1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}, Meta: NodeMeta{Group: "prod", Alias: "alias1"}},
	} {
		if err := server.store.SaveNode(&node); err != nil {
			t.Fatal(err)
		}
	}
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/inspections", strings.NewReader(`{"group":"prod","checks":["services","disks","kernel"]}`)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("unexpected status: %d %s", recorder.Code, recorder.Body.String())
	}
	decoder := json.NewDecoder(recorder.Body)
	var header struct{ Total int }
	if err := decoder.Decode(&header); err != nil || header.Total != 1 {
		t.Fatalf("bad header: %+v %v", header, err)
	}
	var row nodeOperationResult
	if err := decoder.Decode(&row); err != nil {
		t.Fatal(err)
	}
	if row.Status != "success" || row.Severity != "warning" {
		t.Fatalf("unexpected result: %+v", row)
	}
	seen := map[string]bool{}
	for _, finding := range row.Findings {
		seen[finding.Check] = true
	}
	for _, check := range []string{"services", "disks", "kernel"} {
		if !seen[check] {
			t.Fatalf("expected finding for %s in %+v", check, row.Findings)
		}
	}
	close(executor.calls)
	var actions []string
	for call := range executor.calls {
		if !strings.HasPrefix(call, "node1:") {
			t.Fatalf("unexpected call %q", call)
		}
		actions = append(actions, strings.SplitN(call, ":", 2)[1])
	}
	want := map[string]bool{"services_snapshot": true, "disk_smart": true, "dmesg_errors": true}
	for _, action := range actions {
		if !want[action] {
			t.Fatalf("unexpected action %q", action)
		}
		delete(want, action)
	}
	if len(want) != 0 {
		t.Fatalf("missing agent actions: %v", want)
	}
}

func TestGroupInspectionSeverityClassification(t *testing.T) {
	server, _ := alertTestServer(t)
	executor := classifyExecutor{calls: make(chan string, 8)}
	server.executor = executor
	for _, node := range []NodeRecord{
		{ID: "healthy", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}, Meta: NodeMeta{Group: "prod"}},
		{ID: "failedcmd", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h2"}, Meta: NodeMeta{Group: "prod"}},
		{ID: "notk", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h3"}, Meta: NodeMeta{Group: "prod"}},
		{ID: "warn", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h4"}, Meta: NodeMeta{Group: "prod"}},
		{ID: "offline", Status: graph.StatusOffline, Host: protocol.HostSummary{Hostname: "h3"}, Meta: NodeMeta{Group: "prod"}},
	} {
		if err := server.store.SaveNode(&node); err != nil {
			t.Fatal(err)
		}
	}
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/inspections", strings.NewReader(`{"group":"prod","check":"services"}`)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("unexpected status: %d %s", recorder.Code, recorder.Body.String())
	}
	decoder := json.NewDecoder(recorder.Body)
	var header struct{ Total int }
	if err := decoder.Decode(&header); err != nil || header.Total != 5 {
		t.Fatalf("bad header: %+v %v", header, err)
	}
	results := make(map[string]nodeOperationResult)
	for range header.Total {
		var row nodeOperationResult
		if err := decoder.Decode(&row); err != nil {
			t.Fatal(err)
		}
		results[row.NodeID] = row
	}
	if results["healthy"].Severity != "ok" || results["healthy"].Status != "success" {
		t.Fatalf("healthy: %+v", results["healthy"])
	}
	if results["failedcmd"].Severity != "error" || results["failedcmd"].Status != "failed" || !strings.Contains(results["failedcmd"].Message, "巡检命令执行失败") {
		t.Fatalf("failedcmd: %+v", results["failedcmd"])
	}
	if results["notk"].Severity != "error" || results["notk"].Status != "failed" {
		t.Fatalf("notk: %+v", results["notk"])
	}
	if results["warn"].Severity != "warning" || results["warn"].Status != "success" {
		t.Fatalf("warn: %+v", results["warn"])
	}
	if results["offline"].Severity != "offline" || results["offline"].Status != "offline" {
		t.Fatalf("offline: %+v", results["offline"])
	}
}

type classifyExecutor struct {
	calls chan string
}

func (e classifyExecutor) HasSession(string) bool { return true }
func (e classifyExecutor) ActiveCount() int       { return 5 }
func (e classifyExecutor) ExecuteCommand(_ context.Context, id string, cmd protocol.CommandRequest) (*protocol.CommandResponse, error) {
	e.calls <- id + ":" + cmd.Action
	switch id {
	case "failedcmd":
		return nil, errors.New("agent offline")
	case "notk":
		return nil, nil
	case "warn":
		return &protocol.CommandResponse{OK: true, Data: map[string]any{"services": []map[string]any{
			{"name": "nginx", "active_state": "failed"},
		}}}, nil
	default:
		return &protocol.CommandResponse{OK: true, Data: map[string]any{"services": []map[string]any{{"name": "ok", "active_state": "active"}}}}, nil
	}
}

func TestGroupInspectionCancelContext(t *testing.T) {
	server, _ := alertTestServer(t)
	executor := blockingExecutor{started: make(chan struct{})}
	server.executor = executor
	for _, node := range []NodeRecord{
		{ID: "node1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}, Meta: NodeMeta{Group: "prod"}},
	} {
		if err := server.store.SaveNode(&node); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/api/v1/inspections", strings.NewReader(`{"group":"prod","check":"services"}`)).WithContext(ctx)
	recorder := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		server.Handler().ServeHTTP(recorder, req)
		close(done)
	}()
	<-executor.started
	cancel()
	<-done
	decoder := json.NewDecoder(recorder.Body)
	var header struct{ Total int }
	if err := decoder.Decode(&header); err != nil || header.Total != 1 {
		t.Fatalf("bad header: %+v %v", header, err)
	}
	var row nodeOperationResult
	if err := decoder.Decode(&row); err != nil {
		t.Fatalf("expected a result item after cancellation: %v", err)
	}
	if row.Status != "failed" || !strings.Contains(row.Message, "context canceled") {
		t.Fatalf("unexpected result: %+v", row)
	}
}

type blockingExecutor struct {
	started chan struct{}
}

func (e blockingExecutor) HasSession(string) bool { return true }
func (e blockingExecutor) ActiveCount() int       { return 1 }
func (e blockingExecutor) ExecuteCommand(ctx context.Context, id string, cmd protocol.CommandRequest) (*protocol.CommandResponse, error) {
	select {
	case <-ctx.Done():
	default:
		close(e.started)
		<-ctx.Done()
	}
	return nil, ctx.Err()
}
