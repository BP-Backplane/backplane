package master

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

type fakeSettingsExecutor struct {
	mu        sync.Mutex
	calls     []protocol.CommandRequest
	nodeCalls map[string]protocol.CommandRequest
}

func (f *fakeSettingsExecutor) ExecuteCommand(_ context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	if f.nodeCalls == nil {
		f.nodeCalls = make(map[string]protocol.CommandRequest)
	}
	f.nodeCalls[nodeID] = req
	return &protocol.CommandResponse{OK: true, Output: "ok: " + req.Action}, nil
}

func (f *fakeSettingsExecutor) HasSession(string) bool { return true }
func (f *fakeSettingsExecutor) ActiveCount() int       { return 1 }

func TestSettingsStoreSecretPreservationAndValidation(t *testing.T) {
	dir := t.TempDir()
	st, err := LoadOrInitSettings(dir, 5*time.Second, 15*time.Second)
	if err != nil {
		t.Fatalf("LoadOrInitSettings: %v", err)
	}

	cur := st.Get()
	cur.Updates.ReleaseToken = "gitea-tok-secret"
	cur.Database.Driver = "postgres"
	cur.Database.Host = "10.0.0.5"
	cur.Database.Password = "pg-secret"
	cur.Intervals.HeartbeatIntervalSec = 10
	cur.Intervals.HeartbeatTimeoutSec = 30
	if _, err := st.Update(cur); err != nil {
		t.Fatalf("initial update: %v", err)
	}

	view := st.View("local")
	if !view.Updates.HasReleaseToken || !view.Database.HasPassword || !view.RestartRequired {
		t.Fatalf("expected redacted flags and restart_required=true, got %+v", view)
	}

	// Blank password / token must preserve existing secret instead of erasing it.
	cur2 := st.Get()
	cur2.Updates.ReleaseToken = ""
	cur2.Database.Password = ""
	cur2.Database.Driver = "mysql"
	saved2, err := st.Update(cur2)
	if err != nil {
		t.Fatalf("second update: %v", err)
	}
	if saved2.Updates.ReleaseToken != "gitea-tok-secret" || saved2.Database.Password != "pg-secret" {
		t.Fatalf("blank secret fields overwrote existing credentials: %+v", saved2)
	}

	// Timeout <= Heartbeat must fail validation cleanly.
	bad := saved2
	bad.Intervals.HeartbeatIntervalSec = 20
	bad.Intervals.HeartbeatTimeoutSec = 20
	if _, err := st.Update(bad); err == nil {
		t.Fatalf("expected validation failure when timeout <= heartbeat")
	}
}

func TestUpdateCheckLatestAndStableChannels(t *testing.T) {
	var tsURL string
	fakeBin := []byte("backplane-fake-agent-binary")
	h := sha256.Sum256(fakeBin)
	fakeSHA := hex.EncodeToString(h[:])

	mux := http.NewServeMux()
	mux.HandleFunc("GET /sha256sums.txt", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(fakeSHA + "  bp-agent-linux-amd64\n"))
	})
	mux.HandleFunc("GET /api/v1/repos/Backplane/backplane/releases/tags/latest", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(giteaRelease{
			TagName:    "latest",
			Name:       "Backplane latest (abcd123)",
			Body:       "CI build body",
			Prerelease: true,
			Assets: []giteaReleaseAsset{
				{Name: "SHA256SUMS.txt", Size: 80, BrowserDownloadURL: tsURL + "/sha256sums.txt"},
				{Name: "bp-agent-linux-amd64", Size: int64(len(fakeBin)), BrowserDownloadURL: tsURL + "/bp-agent-linux-amd64"},
			},
		})
	})
	mux.HandleFunc("GET /api/v1/repos/Backplane/backplane/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(giteaRelease{
			TagName:    "v1.2.0",
			Name:       "Backplane v1.2.0",
			Body:       "Stable release notes",
			Prerelease: false,
			Assets: []giteaReleaseAsset{
				{Name: "SHA256SUMS.txt", Size: 80, BrowserDownloadURL: tsURL + "/sha256sums.txt"},
			},
		})
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()
	tsURL = ts.URL

	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	hub := NewHub(store, log.New(io.Discard, "", 0))
	defer hub.CloseAll()

	srv := NewServer(Config{DataDir: dir}, store, hub, log.New(io.Discard, "", 0))
	defer func() { _ = srv.Close() }()

	cfg := srv.settingsStore.Get()
	cfg.Updates.RepoBaseURL = ts.URL
	if _, err := srv.settingsStore.Update(cfg); err != nil {
		t.Fatalf("Update settings: %v", err)
	}

	resLatest, err := srv.CheckForUpdates(context.Background(), "latest")
	if err != nil {
		t.Fatalf("CheckForUpdates latest: %v", err)
	}
	if resLatest.LatestVersion != "latest-abcd123" || len(resLatest.Assets) != 2 || resLatest.Assets[1].SHA256 != fakeSHA {
		t.Fatalf("unexpected latest update check result: %+v", resLatest)
	}

	resStable, err := srv.CheckForUpdates(context.Background(), "stable")
	if err != nil {
		t.Fatalf("CheckForUpdates stable: %v", err)
	}
	if resStable.LatestVersion != "v1.2.0" || resStable.Channel != "stable" || resStable.Prerelease {
		t.Fatalf("unexpected stable update check result: %+v", resStable)
	}
}

func TestBatchUpdateAgentsAndSQLHelpers(t *testing.T) {
	dir := t.TempDir()
	agentDir := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatalf("mkdir agentDir: %v", err)
	}
	binBytes := []byte("mock-agent-linux-amd64")
	if err := os.WriteFile(filepath.Join(agentDir, "bp-agent-linux-amd64"), binBytes, 0o755); err != nil {
		t.Fatalf("write mock binary: %v", err)
	}

	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&NodeRecord{
		ID:     "n-upd",
		Secret: "sec",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "upd-host", OS: "linux", Arch: "amd64"},
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}

	hub := NewHub(store, log.New(io.Discard, "", 0))
	defer hub.CloseAll()
	exec := &fakeSettingsExecutor{}
	srv := NewServerWithExecutor(Config{DataDir: dir, AgentBinDir: agentDir}, store, hub, exec, log.New(io.Discard, "", 0))
	defer func() { _ = srv.Close() }()

	// Note: hub.HasSession returns false in unit test without live yamux session; verify graceful offline handling when targeted.
	outcomes := srv.BatchUpdateAgents(context.Background(), []string{"n-upd"}, "v1.0.0")
	if len(outcomes) != 1 || outcomes[0].OK {
		t.Fatalf("expected offline node reported cleanly without yamux session, got %+v", outcomes)
	}

	// Verify SQL dialect helpers for Postgres & MySQL
	pgRepo := &sqlRepo{driver: "postgres", prefix: sanitizeTablePrefix("my_bp")}
	if pgRepo.prefix != "my_bp_" {
		t.Fatalf("sanitizeTablePrefix = %q", pgRepo.prefix)
	}
	pgUpsert := pgRepo.upsertStmt("nodes", []string{"id", "status"}, []string{"id"})
	if got, want := pgUpsert, `INSERT INTO "my_bp_nodes" ("id", "status") VALUES ($1, $2) ON CONFLICT ("id") DO UPDATE SET "status" = EXCLUDED."status"`; got != want {
		t.Fatalf("pg upsert mismatch:\ngot:  %s\nwant: %s", got, want)
	}
	myRepo := &sqlRepo{driver: "mysql", prefix: "bp_"}
	myUpsert := myRepo.upsertStmt("nodes", []string{"id", "status"}, []string{"id"})
	if got, want := myUpsert, "INSERT INTO `bp_nodes` (`id`, `status`) VALUES (?, ?) ON DUPLICATE KEY UPDATE `status` = VALUES(`status`)"; got != want {
		t.Fatalf("mysql upsert mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}

func TestPutSettingsAutoMigrateFailureRollsBackSave(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	hub := NewHub(store, log.New(io.Discard, "", 0))
	defer hub.CloseAll()

	srv := NewServer(Config{DataDir: dir}, store, hub, log.New(io.Discard, "", 0))
	defer func() { _ = srv.Close() }()

	// Switching driver to an unreachable PostgreSQL port must trigger auto-migration and fail cleanly without saving broken DB driver.
	payload := srv.settingsStore.Get()
	payload.Database.Driver = "postgres"
	payload.Database.Host = "127.0.0.1"
	payload.Database.Port = 1
	payload.Database.Database = "nonexistent"
	payload.Database.Username = "bp"

	raw, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", io.NopCloser(bytesReader(raw)))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatalf("expected PUT /api/v1/system/settings to fail when auto-migrate to unreachable DB fails, got 200")
	}
	if cur := srv.settingsStore.Get(); cur.Database.Driver != "local" {
		t.Fatalf("expected failed auto-migrate to keep previous driver='local', got %q", cur.Database.Driver)
	}
}

func TestSQLStoreRecoverMissingSecretsFromLocal(t *testing.T) {
	dir := t.TempDir()
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := fs.SaveNode(&NodeRecord{
		ID:     "node-abc",
		Secret: "real-secret-value",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "h1"},
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	_ = fs.Close()

	// Verify GetNode preserves Secret while ListNodes strips it.
	fs2, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("reopen FileStore: %v", err)
	}
	full, ok := fs2.GetNode("node-abc")
	if !ok || full.Secret != "real-secret-value" {
		t.Fatalf("expected GetNode to preserve secret, got ok=%v secret=%q", ok, full.Secret)
	}
	listed := fs2.ListNodes()
	if len(listed) != 1 || listed[0].Secret != "" {
		t.Fatalf("expected ListNodes PublicView to strip secret, got %+v", listed)
	}

	secrets := loadLocalNodeSecrets(dir)
	if secrets["node-abc"] != "real-secret-value" {
		t.Fatalf("loadLocalNodeSecrets failed: %+v", secrets)
	}
}
