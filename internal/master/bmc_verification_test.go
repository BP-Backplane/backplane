package master_test

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/master"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// bmcVerifyFakeExecutor is a configurable executor for bmc_verification tests.
// probeState is returned for bmc_power_state probes; powerReset drives bmc_power.
type bmcVerifyFakeExecutor struct {
	mu         sync.Mutex
	calls      []bmcPowerCall
	probeState string         // power_state for bmc_power_state probes
	probeErr   string         // transport-ish error for bmc_power_state probes
	probeData  map[string]any // full bmc_power_state data override
}

func (f *bmcVerifyFakeExecutor) ExecuteCommand(ctx context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, bmcPowerCall{NodeID: nodeID, Action: req.Action, Params: req.Params})
	if req.Action == "bmc_power_state" {
		if f.probeErr != "" {
			return nil, &errString{f.probeErr}
		}
		data := f.probeData
		if data == nil {
			data = map[string]any{"bmc_power_state": map[string]any{
				"target_ip":        "10.0.0.9",
				"power_state":      f.probeState,
				"observed_at_unix": time.Now().Unix(),
				"verified":         true,
			}}
		}
		return &protocol.CommandResponse{OK: true, Data: data}, nil
	}
	return &protocol.CommandResponse{OK: true, Output: "dispatched", Data: map[string]any{
		"bmc_power": map[string]any{"reset_type": "ForceOff", "operation": "off"},
	}}, nil
}

func (f *bmcVerifyFakeExecutor) HasSession(nodeID string) bool { return true }
func (f *bmcVerifyFakeExecutor) ActiveCount() int              { return 1 }

func (f *bmcVerifyFakeExecutor) powerCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.Action == "bmc_power" {
			n++
		}
	}
	return n
}

type errString struct{ s string }

func (e *errString) Error() string { return e.s }

func newBmcVerifyServer(t *testing.T, exec master.CommandExecutor) *httptest.Server {
	t.Helper()
	store, err := master.NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{
		ID:     "n1",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "h1", PrimaryIPs: []string{"10.0.0.5"}},
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	hub := master.NewHub(store, log.New(io.Discard, "", 0))
	srv := master.NewServerWithExecutor(master.Config{}, store, hub, exec, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func decodeOp(t *testing.T, resp *http.Response) protocol.BmcOperationInspect {
	t.Helper()
	raw, _ := io.ReadAll(resp.Body)
	var out protocol.BmcOperationInspect
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode op %q: %v", string(raw), err)
	}
	return out
}

// TestBMCPowerOperationTracking asserts the POST /api/v1/bmc/power response carries
// operation_id, dispatch_status=dispatched, verification_status=verifying.
func TestBMCPowerOperationTracking(t *testing.T) {
	fake := &bmcVerifyFakeExecutor{}
	ts := newBmcVerifyServer(t, fake)
	resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json",
		byStr(`{"target_ip":"10.0.0.9","operation":"on"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out["operation_id"] == "" {
		t.Fatalf("expected operation_id, got %+v", out)
	}
	if out["dispatch_status"] != "dispatched" {
		t.Fatalf("expected dispatch_status=dispatched, got %v", out["dispatch_status"])
	}
	if out["verification_status"] != "verifying" {
		t.Fatalf("expected verification_status=verifying, got %v", out["verification_status"])
	}
}

func byStr(s string) *strings.Reader { return strings.NewReader(s) }

// TestBMCPowerOperationVerifiedOn polls the operation until verified when the fresh
// probe reports On for an "on" operation.
func TestBMCPowerOperationVerifiedOn(t *testing.T) {
	fake := &bmcVerifyFakeExecutor{probeState: "On"}
	ts := newBmcVerifyServer(t, fake)
	resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json", byStr(`{"target_ip":"10.0.0.9","operation":"on"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	opID := decodeOp(t, resp).OperationID
	resp.Body.Close()

	deadline := time.Now().Add(15 * time.Second)
	var got protocol.BmcOperationInspect
	for time.Now().Before(deadline) {
		gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
		if err != nil {
			t.Fatalf("get op: %v", err)
		}
		got = decodeOp(t, gresp)
		gresp.Body.Close()
		if got.VerificationStatus == "verified" {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if got.VerificationStatus != "verified" {
		t.Fatalf("expected verified, got %+v", got)
	}
}

// TestBMCPowerOperationIndeterminateOnUnknownCommand covers old Agents that do not
// support bmc_power_state: verification falls back to indeterminate.
func TestBMCPowerOperationIndeterminateOnUnknownCommand(t *testing.T) {
	fake := &bmcVerifyFakeExecutor{probeErr: "unknown command: bmc_power_state"}
	ts := newBmcVerifyServer(t, fake)
	resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json", byStr(`{"target_ip":"10.0.0.9","operation":"on"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	opID := decodeOp(t, resp).OperationID
	resp.Body.Close()

	deadline := time.Now().Add(15 * time.Second)
	var got protocol.BmcOperationInspect
	for time.Now().Before(deadline) {
		gresp, err := http.Get(ts.URL + "/api/v1/bmc/operations/" + opID)
		if err != nil {
			t.Fatalf("get op: %v", err)
		}
		got = decodeOp(t, gresp)
		gresp.Body.Close()
		if got.VerificationStatus == "indeterminate" {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if got.VerificationStatus != "indeterminate" {
		t.Fatalf("expected indeterminate, got %+v", got)
	}
}

// TestBMCPowerOperationLockConflict: while an operation is verifying, a second
// dispatch against the same BMC IP is rejected with 409.
func TestBMCPowerOperationLockConflict(t *testing.T) {
	// probeState Off for an "on" op => evaluateVerification never satisfied => stays verifying.
	fake := &bmcVerifyFakeExecutor{probeState: "Off"}
	ts := newBmcVerifyServer(t, fake)
	resp, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json", byStr(`{"target_ip":"10.0.0.9","operation":"on"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	opID := decodeOp(t, resp).OperationID
	resp.Body.Close()

	resp2, err := http.Post(ts.URL+"/api/v1/bmc/power", "application/json", byStr(`{"target_ip":"10.0.0.9","operation":"off","confirm":true}`))
	if err != nil {
		t.Fatalf("post2: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for conflicting op, got %d", resp2.StatusCode)
	}
	// The first op's dispatch count must remain 1 (never replayed).
	if n := fake.powerCalls(); n != 1 {
		t.Fatalf("expected 1 bmc_power dispatch, got %d", n)
	}
	_ = opID
}

// TestBMCPowerOperationGetNotFound covers GET operations/{id} for unknown id -> 404.
func TestBMCPowerOperationGetNotFound(t *testing.T) {
	fake := &bmcVerifyFakeExecutor{}
	ts := newBmcVerifyServer(t, fake)
	resp, err := http.Get(ts.URL + "/api/v1/bmc/operations/bm_doesnotexist")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", resp.StatusCode)
	}
}
