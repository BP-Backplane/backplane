package master

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func hexSHA(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func masterAssetName() string { return "backplaned-" + runtime.GOOS + "-" + runtime.GOARCH }

// newFakeGiteaSrv serves release JSON + asset downloads from one httptest server.
// sums is the SHA256SUMS.txt payload served at /sums.
func newFakeGiteaSrv(t *testing.T, sums string, agent, master []byte) *httptest.Server {
	t.Helper()
	boot := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(boot.Close)
	base := "http://" + boot.Listener.Addr().String()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/repos/o/r/releases/tags/latest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(giteaRelease{
			TagName: "v9.9.9",
			Assets: []giteaReleaseAsset{
				{Name: "SHA256SUMS.txt", Size: 64, BrowserDownloadURL: base + "/sums"},
				{Name: "bp-agent-linux-amd64", Size: int64(len(agent)), BrowserDownloadURL: base + "/agent"},
				{Name: masterAssetName(), Size: int64(len(master)), BrowserDownloadURL: base + "/master"},
			},
		})
	})
	mux.HandleFunc("/sums", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, sums) })
	mux.HandleFunc("/agent", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(agent) })
	mux.HandleFunc("/master", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(master) })
	boot.Config.Handler = mux
	return boot
}

// newUpdateSvr builds a Server rooted at dir (no external side effects).
func newUpdateSvr(t *testing.T, dir string) *Server {
	t.Helper()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	hub := NewHub(store, log.New(io.Discard, "", 0))
	srv := NewServer(Config{DataDir: dir}, store, hub, log.New(io.Discard, "", 0))
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

func setFakeUpdates(t *testing.T, srv *Server, fake *httptest.Server) {
	t.Helper()
	st := srv.settingsStore.Get()
	st.Updates = UpdateSettingsConfig{Channel: "latest", RepoBaseURL: fake.URL, RepoOwner: "o", RepoName: "r"}
	if _, err := srv.settingsStore.Update(st); err != nil {
		t.Fatal(err)
	}
}

func TestApplyMasterUpdateChecksumSuccess(t *testing.T) {
	dir := t.TempDir()
	agentDir := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agentBytes := []byte("new-agent-payload")
	masterBytes := []byte("master-payload")
	sums := fmt.Sprintf("%s  bp-agent-linux-amd64\n%s  %s\n", hexSHA(agentBytes), hexSHA(masterBytes), masterAssetName())

	fake := newFakeGiteaSrv(t, sums, agentBytes, masterBytes)
	srv := newUpdateSvr(t, dir)
	setFakeUpdates(t, srv, fake)

	res, err := srv.ApplyMasterUpdate(context.Background(), "latest")
	if err != nil {
		t.Fatalf("ApplyMasterUpdate: %v", err)
	}
	if !res.OK || len(res.SyncedAgents) != 1 || res.SyncedAgents[0] != "bp-agent-linux-amd64" {
		t.Fatalf("bad result: %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(agentDir, "bp-agent-linux-amd64"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(agentBytes) {
		t.Fatalf("agent = %q, want %q", got, agentBytes)
	}
	side, err := os.ReadFile(filepath.Join(agentDir, "bp-agent-linux-amd64.sha256"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(side), hexSHA(agentBytes)+"  bp-agent-linux-amd64") {
		t.Fatalf("sidecar = %q", side)
	}
}

func TestApplyMasterUpdateCleansTempOnChecksumFailure(t *testing.T) {
	dir := t.TempDir()
	agentDir := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agent1 := []byte("agent-one-payload")
	agent2 := []byte("agent-two-payload")
	masterBytes := []byte("master-payload")
	// bp-agent-linux-amd64 downloads cleanly; bp-agent-linux-arm64's manifest entry
	// hashes agent1 so its SHA-256 check fails during the download phase.
	sums := fmt.Sprintf("%s  bp-agent-linux-amd64\n%s  bp-agent-linux-arm64\n%s  %s\n",
		hexSHA(agent1), hexSHA(agent1), hexSHA(masterBytes), masterAssetName())

	fake := newFakeGiteaSrv(t, sums, agent1, masterBytes)
	fake.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/releases/tags/latest"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(giteaRelease{TagName: "v9.9.9", Assets: []giteaReleaseAsset{
				{Name: "SHA256SUMS.txt", Size: 64, BrowserDownloadURL: fake.URL + "/sums"},
				{Name: "bp-agent-linux-amd64", Size: int64(len(agent1)), BrowserDownloadURL: fake.URL + "/agent"},
				{Name: "bp-agent-linux-arm64", Size: int64(len(agent2)), BrowserDownloadURL: fake.URL + "/agent2"},
				{Name: masterAssetName(), Size: int64(len(masterBytes)), BrowserDownloadURL: fake.URL + "/master"},
			}})
		case strings.HasSuffix(r.URL.Path, "/sums"):
			_, _ = io.WriteString(w, sums)
		case strings.HasSuffix(r.URL.Path, "/agent"):
			_, _ = w.Write(agent1)
		case strings.HasSuffix(r.URL.Path, "/agent2"):
			_, _ = w.Write(agent2)
		case strings.HasSuffix(r.URL.Path, "/master"):
			_, _ = w.Write(masterBytes)
		default:
			http.NotFound(w, r)
		}
	})
	srv := newUpdateSvr(t, dir)
	setFakeUpdates(t, srv, fake)

	_, err := srv.ApplyMasterUpdate(context.Background(), "latest")
	if err == nil {
		t.Fatal("expected checksum mismatch error")
	}
	if !strings.Contains(err.Error(), "SHA-256 校验失败") {
		t.Fatalf("err = %v", err)
	}
	ents, err := os.ReadDir(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		t.Fatalf("agent dir not empty: %+v", ents)
	}
}

func TestApplyMasterUpdateMissingManifest(t *testing.T) {
	dir := t.TempDir()
	agentDir := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agentBytes := []byte("a")
	masterBytes := []byte("m")

	fake := newFakeGiteaSrv(t, "", agentBytes, masterBytes)
	fake.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/releases/tags/latest"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(giteaRelease{TagName: "v9.9.9", Assets: []giteaReleaseAsset{
				{Name: "bp-agent-linux-amd64", Size: 1, BrowserDownloadURL: fake.URL + "/agent"},
				{Name: masterAssetName(), Size: 1, BrowserDownloadURL: fake.URL + "/master"},
			}})
		case strings.HasSuffix(r.URL.Path, "/agent"):
			_, _ = w.Write(agentBytes)
		case strings.HasSuffix(r.URL.Path, "/master"):
			_, _ = w.Write(masterBytes)
		default:
			http.NotFound(w, r)
		}
	})
	srv := newUpdateSvr(t, dir)
	setFakeUpdates(t, srv, fake)

	_, err := srv.ApplyMasterUpdate(context.Background(), "latest")
	if err == nil {
		t.Fatal("expected missing-manifest error")
	}
	if !strings.Contains(err.Error(), "校验和清单缺少资产条目") {
		t.Fatalf("err = %v", err)
	}
	ents, err := os.ReadDir(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		t.Fatalf("agent dir not empty: %+v", ents)
	}
}

func TestApplyMasterUpdateMalformedManifest(t *testing.T) {
	dir := t.TempDir()
	agentDir := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := newFakeGiteaSrv(t, "deadbeef bp-agent-linux-amd64 extra\n", []byte("a"), []byte("m"))
	srv := newUpdateSvr(t, dir)
	setFakeUpdates(t, srv, fake)

	_, err := srv.ApplyMasterUpdate(context.Background(), "latest")
	if err == nil {
		t.Fatal("expected malformed-manifest error")
	}
	if !strings.Contains(err.Error(), "校验和清单格式错误") && !strings.Contains(err.Error(), "校验和清单校验值非法") {
		t.Fatalf("err = %v", err)
	}
}

func TestApplyMasterUpdateUnreadableManifest(t *testing.T) {
	dir := t.TempDir()
	agentDir := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := newFakeGiteaSrv(t, "", []byte("a"), []byte("m"))
	fake.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/releases/tags/latest") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(giteaRelease{TagName: "v9.9.9", Assets: []giteaReleaseAsset{
				{Name: "SHA256SUMS.txt", Size: 1, BrowserDownloadURL: fake.URL + "/sums"},
				{Name: "bp-agent-linux-amd64", Size: 1, BrowserDownloadURL: fake.URL + "/agent"},
				{Name: masterAssetName(), Size: 1, BrowserDownloadURL: fake.URL + "/master"},
			}})
			return
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	srv := newUpdateSvr(t, dir)
	setFakeUpdates(t, srv, fake)

	_, err := srv.ApplyMasterUpdate(context.Background(), "latest")
	if err == nil {
		t.Fatal("expected unreadable-manifest error")
	}
	if !strings.Contains(err.Error(), "下载校验和清单失败: HTTP 500") {
		t.Fatalf("err = %v", err)
	}
}

func TestApplyMasterUpdateMismatchedChecksum(t *testing.T) {
	dir := t.TempDir()
	agentDir := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agentBytes := []byte("a")
	masterBytes := []byte("m")
	sums := fmt.Sprintf("%s  bp-agent-linux-amd64\n%s  %s\n", hexSHA([]byte("zzz")), hexSHA(masterBytes), masterAssetName())

	fake := newFakeGiteaSrv(t, sums, agentBytes, masterBytes)
	srv := newUpdateSvr(t, dir)
	setFakeUpdates(t, srv, fake)

	_, err := srv.ApplyMasterUpdate(context.Background(), "latest")
	if err == nil {
		t.Fatal("expected checksum mismatch error")
	}
	if !strings.Contains(err.Error(), "SHA-256 校验失败") {
		t.Fatalf("err = %v", err)
	}
	ents, err := os.ReadDir(agentDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		t.Fatalf("agent dir not empty: %+v", ents)
	}
}

func TestDownloadAssetVerifiedRequiresSHA(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("payload"))
	}))
	t.Cleanup(fake.Close)
	dest := filepath.Join(t.TempDir(), "out.bin")
	_, err := downloadAssetVerified(context.Background(), fake.Client(), "", fake.URL, "", dest, 0o755)
	if err == nil {
		t.Fatal("expected missing-sha error")
	}
	if _, statErr := os.Stat(dest); statErr == nil {
		t.Fatal("dest should not exist")
	}
}
