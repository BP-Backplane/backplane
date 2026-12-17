package master_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/internal/master"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestBMCCredentialsPersistenceAndMasking(t *testing.T) {
	dir := t.TempDir()
	store, err := master.NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	logger := log.New(io.Discard, "", 0)
	hub := master.NewHub(store, logger)
	srv := master.NewServer(master.Config{DataDir: dir}, store, hub, logger)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Save default credentials
	reqBody := `{"scope":"default","username":"bmcadmin","password":"TopSecretPassword!"}`
	resp, err := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/bmc/credentials", bytes.NewBufferString(reqBody))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	res, err := http.DefaultClient.Do(resp)
	if err != nil {
		t.Fatalf("PUT default credentials: %v", err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", res.StatusCode)
	}

	// Verify file exists with 0600 permissions
	info, err := os.Stat(filepath.Join(dir, "bmc_credentials.json"))
	if err != nil {
		t.Fatalf("stat bmc_credentials.json: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("expected file mode 0600, got %o", perm)
	}

	// 2. Restart server against the same DataDir and verify GET /api/v1/bmc masks password
	srv2 := master.NewServer(master.Config{DataDir: dir}, store, hub, logger)
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()

	getRes, err := http.Get(ts2.URL + "/api/v1/bmc")
	if err != nil {
		t.Fatalf("GET /api/v1/bmc: %v", err)
	}
	raw, _ := io.ReadAll(getRes.Body)
	_ = getRes.Body.Close()
	if getRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", getRes.StatusCode, string(raw))
	}
	if strings.Contains(string(raw), "TopSecretPassword!") {
		t.Fatalf("plaintext password leaked in GET /api/v1/bmc response: %s", string(raw))
	}
	var payload struct {
		DefaultAuth struct {
			Configured  bool   `json:"configured"`
			Username    string `json:"username"`
			HasPassword bool   `json:"has_password"`
		} `json:"default_auth"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !payload.DefaultAuth.Configured || payload.DefaultAuth.Username != "bmcadmin" || !payload.DefaultAuth.HasPassword {
		t.Fatalf("unexpected default_auth after reload: %+v", payload.DefaultAuth)
	}
}

// putBMCCredentials 发起 PUT /api/v1/bmc/credentials 请求并返回响应（body 由 Cleanup 关闭）。
func putBMCCredentials(t *testing.T, ts *httptest.Server, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/bmc/credentials", strings.NewReader(body))
	if err != nil {
		t.Fatalf("new PUT request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT credentials: %v", err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	return res
}

// bmcCredState 是从 GET /api/v1/bmc 提炼出的凭据内存态快照（全部为标量，可直接 == 比较）。
type bmcCredState struct {
	DefaultConfigured  bool
	DefaultUsername    string
	DefaultHasPassword bool
	HostPresent        bool
	HostSource         string
	HostUsername       string
	HostHasPassword    bool
}

// fetchBMCCredState 通过公共列表接口读取内存凭据态：default_auth 与 hostIP 对应的 per-host 凭据。
func fetchBMCCredState(t *testing.T, ts *httptest.Server, hostIP string) bmcCredState {
	t.Helper()
	res, err := http.Get(ts.URL + "/api/v1/bmc")
	if err != nil {
		t.Fatalf("GET /api/v1/bmc: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/bmc: status %d body %s", res.StatusCode, string(raw))
	}
	var payload struct {
		BMCs []struct {
			IP           string `json:"ip"`
			AuthSource   string `json:"auth_source"`
			AuthUsername string `json:"auth_username"`
			HasPassword  bool   `json:"has_password"`
		} `json:"bmcs"`
		DefaultAuth struct {
			Configured  bool   `json:"configured"`
			Username    string `json:"username"`
			HasPassword bool   `json:"has_password"`
		} `json:"default_auth"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal /api/v1/bmc: %v", err)
	}
	st := bmcCredState{
		DefaultConfigured:  payload.DefaultAuth.Configured,
		DefaultUsername:    payload.DefaultAuth.Username,
		DefaultHasPassword: payload.DefaultAuth.HasPassword,
	}
	for _, b := range payload.BMCs {
		if b.IP == hostIP {
			st.HostPresent = true
			st.HostSource = b.AuthSource
			st.HostUsername = b.AuthUsername
			st.HostHasPassword = b.HasPassword
		}
	}
	return st
}

// TestBMCCredentialsSaveFailureRollback 覆盖持久化失败时的回滚：把 bmc_credentials.json
// 替换为目录使原子 rename 恒失败，逐一验证新建/更新/清除 default 凭据与更新/清除 per-IP
// 凭据均回 500，且内存态保持操作前快照不变、失败写入不留临时文件残留。
func TestBMCCredentialsSaveFailureRollback(t *testing.T) {
	dir := t.TempDir()
	store, err := master.NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{
		ID:     "n-bmc",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "bmc-host", BMC: protocol.BMCInfo{IP: "10.10.0.9"}},
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	logger := log.New(io.Discard, "", 0)
	hub := master.NewHub(store, logger)
	srv := master.NewServer(master.Config{DataDir: dir}, store, hub, logger)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	const hostIP = "10.10.0.9"

	// 盘可写时先用成功保存铺一个非平凡的前置状态（default 两次写 + per-host 一次写）。
	for _, body := range []string{
		`{"scope":"default","username":"defUser1","password":"defPass1"}`,
		`{"scope":"default","username":"defUser2","password":"defPass2"}`,
		`{"scope":"host","target_ip":"10.10.0.9","username":"hostUser","password":"hostPass"}`,
	} {
		if res := putBMCCredentials(t, ts, body); res.StatusCode != http.StatusOK {
			t.Fatalf("seed PUT %s: status %d", body, res.StatusCode)
		}
	}
	want := fetchBMCCredState(t, ts, hostIP)
	if want.DefaultUsername != "defUser2" || !want.HostPresent || want.HostUsername != "hostUser" {
		t.Fatalf("unexpected seed state: %+v", want)
	}

	// 破坏持久化：用目录占住凭据文件路径，使后续每次原子 rename 都失败。
	credFile := filepath.Join(dir, "bmc_credentials.json")
	if err := os.Remove(credFile); err != nil {
		t.Fatalf("remove credentials file: %v", err)
	}
	if err := os.Mkdir(credFile, 0o755); err != nil {
		t.Fatalf("mkdir credentials blocker: %v", err)
	}

	failures := []struct {
		name string
		body string
	}{
		{"create default", `{"scope":"default","username":"newDef","password":"newDefPass"}`},
		{"update default", `{"scope":"default","username":"updDef","password":"updDefPass"}`},
		{"clear default", `{"scope":"default","clear":true}`},
		{"update per-IP", `{"scope":"host","target_ip":"10.10.0.9","username":"hostUser2","password":"hostPass2"}`},
		{"clear per-IP", `{"scope":"host","target_ip":"10.10.0.9","clear":true}`},
	}
	for _, f := range failures {
		t.Run(f.name, func(t *testing.T) {
			res := putBMCCredentials(t, ts, f.body)
			if res.StatusCode != http.StatusInternalServerError {
				t.Fatalf("expected 500 for %s, got %d", f.name, res.StatusCode)
			}
			raw, _ := io.ReadAll(res.Body)
			if !strings.Contains(string(raw), "保存凭证失败") {
				t.Fatalf("expected persistence error message, got %q", string(raw))
			}
			// 内存态必须回滚到操作前快照。
			got := fetchBMCCredState(t, ts, hostIP)
			if got != want {
				t.Fatalf("in-memory state diverged after failed %s:\n got %+v\nwant %+v", f.name, got, want)
			}
			// 失败的原子写不得在占位目录里留下任何残留。
			entries, err := os.ReadDir(credFile)
			if err != nil {
				t.Fatalf("read blocker dir: %v", err)
			}
			if len(entries) != 0 {
				t.Fatalf("leftover files after failed save: %d", len(entries))
			}
		})
	}
}

// TestBMCCredentialsSavedStateMatchesReload 覆盖成功保存后内存态与从磁盘重载态一致：
// 同一 DataDir 上新建 server 重新加载，断言 default/per-host 凭据与落盘 JSON 完全一致。
func TestBMCCredentialsSavedStateMatchesReload(t *testing.T) {
	dir := t.TempDir()
	store, err := master.NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{
		ID:     "n-bmc2",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "bmc-host2", BMC: protocol.BMCInfo{IP: "10.20.0.7"}},
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	logger := log.New(io.Discard, "", 0)
	hub := master.NewHub(store, logger)
	srv := master.NewServer(master.Config{DataDir: dir}, store, hub, logger)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	const hostIP = "10.20.0.7"
	if res := putBMCCredentials(t, ts, `{"scope":"default","username":"defUser","password":"defPass"}`); res.StatusCode != http.StatusOK {
		t.Fatalf("PUT default: status %d", res.StatusCode)
	}
	if res := putBMCCredentials(t, ts, `{"scope":"host","target_ip":"10.20.0.7","username":"hostUser","password":"hostPass"}`); res.StatusCode != http.StatusOK {
		t.Fatalf("PUT host: status %d", res.StatusCode)
	}

	mem := fetchBMCCredState(t, ts, hostIP)

	// 同一 DataDir 上新建 server（触发 loadBMCState 从磁盘重载），对比内存态。
	hub2 := master.NewHub(store, logger)
	srv2 := master.NewServer(master.Config{DataDir: dir}, store, hub2, logger)
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()
	reloaded := fetchBMCCredState(t, ts2, hostIP)

	if mem != reloaded {
		t.Fatalf("in-memory state != reloaded state:\n mem %+v\n reloaded %+v", mem, reloaded)
	}

	// 直接核对落盘 JSON 携带同样的凭据。
	raw, err := os.ReadFile(filepath.Join(dir, "bmc_credentials.json"))
	if err != nil {
		t.Fatalf("read credentials file: %v", err)
	}
	var persisted struct {
		DefaultAuth struct {
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"default_auth"`
		PerHostAuth map[string]struct {
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"per_host_auth"`
	}
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("unmarshal credentials file: %v", err)
	}
	if persisted.DefaultAuth.Username != "defUser" || persisted.DefaultAuth.Password != "defPass" {
		t.Fatalf("unexpected persisted default_auth: %+v", persisted.DefaultAuth)
	}
	hc, ok := persisted.PerHostAuth[hostIP]
	if !ok || hc.Username != "hostUser" || hc.Password != "hostPass" {
		t.Fatalf("unexpected persisted per_host_auth: %+v", persisted.PerHostAuth)
	}
}

// TestBMCStateOverwriteOnStartup 覆盖 bmc_credentials.json 在 server 启动/加载阶段损坏/不可读时，
// 后续的 BMC 探测（probe）保存不会把已保存的凭据文件清空。
func TestBMCStateOverwriteOnStartup(t *testing.T) {
	dir := t.TempDir()
	credFile := filepath.Join(dir, "bmc_credentials.json")
	store, err := master.NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{
		ID:     "n-bmc3",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "bmc-host3", BMC: protocol.BMCInfo{IP: "10.30.0.5"}},
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	logger := log.New(io.Discard, "", 0)
	hub := master.NewHub(store, logger)

	// 预置一个非平凡的前置状态（default + per-host 各一次保存），
	// 并记录每个文件的内容快照，用于断言探测后文件未被覆盖。
	if res := putBMCCredentials(t, httptest.NewServer(master.NewServer(master.Config{DataDir: dir}, store, hub, logger).Handler()), `{"scope":"default","username":"defUser","password":"defPass"}`); res.StatusCode != http.StatusOK {
		t.Fatalf("PUT default: status %d", res.StatusCode)
	}
	if res := putBMCCredentials(t, httptest.NewServer(master.NewServer(master.Config{DataDir: dir}, store, hub, logger).Handler()), `{"scope":"host","target_ip":"10.30.0.5","username":"hostUser","password":"hostPass"}`); res.StatusCode != http.StatusOK {
		t.Fatalf("PUT host: status %d", res.StatusCode)
	}
	rawBefore, err := os.ReadFile(credFile)
	if err != nil {
		t.Fatalf("read credentials file: %v", err)
	}

	// 模拟 bmc_credentials.json 损坏（非法 JSON）：新 server 启动时加载失败，
	// bmcLoadFailed 置位，后续探测保存必须拒绝覆盖该文件。
	corrupt := []byte(`{"default_auth": `)
	if err := os.WriteFile(credFile, corrupt, 0o600); err != nil {
		t.Fatalf("corrupt credentials file: %v", err)
	}

	// 触发一次实际的 bmc probe：bmc_state 会被 bmcStatePath 写入，断言探测后文件内容不变。
	// bmcStatePath 在每次 NewServer 时被重置，所以直接断言文件未被覆盖。
	srv := master.NewServer(master.Config{DataDir: dir}, store, hub, logger)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	res, err := http.Post(ts.URL+"/api/v1/bmc/probe-batch", "application/json", strings.NewReader(`{"ips":["10.30.0.5"]}`))
	if err != nil {
		t.Fatalf("POST probe-batch: %v", err)
	}
	raw, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", res.StatusCode, string(raw))
	}

	rawAfter, err := os.ReadFile(credFile)
	if err != nil {
		t.Fatalf("read credentials file after probe: %v", err)
	}
	if !bytes.Equal(rawAfter, corrupt) {
		t.Fatalf("bmc probe 后 bmc_credentials.json 被覆盖:\nbefore: %s\ncorrupt: %s\nafter: %s", string(rawBefore), string(corrupt), string(rawAfter))
	}
}
