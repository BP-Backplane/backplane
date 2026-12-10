package agent

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestEnsureEnrolledClearsMismatchedMasterCredentials(t *testing.T) {
	stateDir := t.TempDir()
	store := NewCredentialStore(stateDir)
	if err := store.Save(&Credentials{
		MasterURL:            "http://old-master.local:18080",
		NodeID:               "node-old",
		NodeSecret:           "sec-old",
		HeartbeatIntervalSec: 5,
	}); err != nil {
		t.Fatalf("seed old creds: %v", err)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/enroll" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(protocol.EnrollResponse{
			NodeID:               "node-new",
			NodeSecret:           "sec-new",
			HeartbeatIntervalSec: 5,
		})
	}))
	defer ts.Close()

	client, err := NewClient(Config{
		MasterURL:   ts.URL,
		EnrollToken: "bp_test_tok",
		StateDir:    stateDir,
		Logger:      log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	creds, err := client.ensureEnrolled(context.Background())
	if err != nil {
		t.Fatalf("ensureEnrolled: %v", err)
	}
	if creds.NodeID != "node-new" || creds.MasterURL != ts.URL {
		t.Fatalf("expected re-enrolled node-new for %s, got %+v", ts.URL, creds)
	}
}

func TestRunReenrollsAfter401RejectedCredentials(t *testing.T) {
	stateDir := t.TempDir()
	store := NewCredentialStore(stateDir)

	var srvURL string
	var enrolled atomic.Bool
	var connectAttempts atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/connect":
			connectAttempts.Add(1)
			id := r.Header.Get(protocol.HeaderNodeID)
			if id == "node-stale" {
				http.Error(w, "invalid node credentials", http.StatusUnauthorized)
				return
			}
			// Re-enrolled node ID reached /agent/connect cleanly; cancel test loop.
			cancel()
			http.Error(w, "closing test", http.StatusServiceUnavailable)
		case "/api/v1/enroll":
			enrolled.Store(true)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(protocol.EnrollResponse{
				NodeID:               "node-rebuilt",
				NodeSecret:           "sec-rebuilt",
				HeartbeatIntervalSec: 5,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	srvURL = ts.URL

	if err := store.Save(&Credentials{
		MasterURL:            srvURL,
		NodeID:               "node-stale",
		NodeSecret:           "sec-stale",
		HeartbeatIntervalSec: 5,
	}); err != nil {
		t.Fatalf("seed stale creds: %v", err)
	}

	client, err := NewClient(Config{
		MasterURL:   srvURL,
		EnrollToken: "bp_reenroll_tok",
		StateDir:    stateDir,
		Logger:      log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	go func() {
		time.Sleep(5 * time.Second)
		cancel()
	}()
	_ = client.Run(ctx)

	if !enrolled.Load() {
		t.Fatal("expected agent to re-enroll after 401 unauthorized")
	}
	got, err := store.Load()
	if err != nil || got == nil || got.NodeID != "node-rebuilt" {
		t.Fatalf("expected persisted node-rebuilt after 401 recovery, got %+v err=%v", got, err)
	}
	if connectAttempts.Load() < 2 {
		t.Fatalf("expected >= 2 connect attempts (stale 401 + new creds), got %d", connectAttempts.Load())
	}
}
