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
