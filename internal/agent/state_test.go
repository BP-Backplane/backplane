package agent

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCredentialStoreMemoryMode(t *testing.T) {
	store := NewCredentialStore("")
	creds := &Credentials{MasterURL: "http://master", NodeID: "n1", NodeSecret: "s1", HeartbeatIntervalSec: 10}

	if err := store.Save(creds); err != nil {
		t.Fatal(err)
	}
	got, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, creds) {
		t.Errorf("loaded = %+v, want %+v", got, creds)
	}
	// Mutating the original must not change persisted memory copy.
	creds.NodeID = "mutated"
	got, _ = store.Load()
	if got.NodeID != "n1" {
		t.Errorf("memory store not copied: %+v", got)
	}
	if err := store.Clear(); err != nil {
		t.Fatal(err)
	}
	got, err = store.Load()
	if err != nil || got != nil {
		t.Errorf("after clear = (%+v, %v), want (nil, nil)", got, err)
	}
	// Clear on empty memory store is a no-op.
	if err := store.Clear(); err != nil {
		t.Fatal(err)
	}
}

func TestCredentialStoreFileMode(t *testing.T) {
	dir := t.TempDir()
	store := NewCredentialStore(dir)
	creds := &Credentials{MasterURL: "http://master", NodeID: "n2", NodeSecret: "s2"}

	if err := store.Save(creds); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("credentials file perm = %o, want 600", perm)
	}
	got, err := store.Load()
	if err != nil || !reflect.DeepEqual(got, creds) {
		t.Errorf("loaded = (%+v, %v), want (%+v, nil)", got, err, creds)
	}

	if err := store.Clear(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "credentials.json")); !os.IsNotExist(err) {
		t.Error("credentials file not removed by Clear")
	}
	// Clear when file already absent succeeds.
	if err := store.Clear(); err != nil {
		t.Fatal(err)
	}
	// Load of not-yet-enrolled node returns (nil, nil).
	got, err = store.Load()
	if err != nil || got != nil {
		t.Errorf("load before enroll = (%+v, %v), want (nil, nil)", got, err)
	}
}

func TestCredentialStoreLoadErrors(t *testing.T) {
	t.Run("corrupt json", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "credentials.json")
		if err := os.WriteFile(path, []byte("{not-json"), 0o600); err != nil {
			t.Fatal(err)
		}
		store := NewCredentialStore(dir)
		if _, err := store.Load(); err == nil {
			t.Fatal("expected parse error for corrupt credentials file")
		}
	})

	t.Run("incomplete credentials treated as unenrolled", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "credentials.json")
		if err := os.WriteFile(path, []byte(`{"master_url":"http://m"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		store := NewCredentialStore(dir)
		got, err := store.Load()
		if err != nil || got != nil {
			t.Errorf("load = (%+v, %v), want (nil, nil)", got, err)
		}
	})

	t.Run("save fails when state dir path is a file", func(t *testing.T) {
		dir := t.TempDir()
		blocker := filepath.Join(dir, "state")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		store := NewCredentialStore(blocker)
		err := store.Save(&Credentials{NodeID: "n", NodeSecret: "s"})
		if err == nil {
			t.Fatal("expected error saving under non-directory path")
		}
	})
}
