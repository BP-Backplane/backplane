package topology

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// serveRedfish builds an HTTPS test server answering a minimal Redfish tree.
func serveRedfish(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	ts := httptest.NewTLSServer(handler)
	t.Cleanup(ts.Close)
	return ts
}

func TestNormalizeRedfishPowerState(t *testing.T) {
	cases := map[string]string{
		"on": RedfishPowerStateOn, "On": RedfishPowerStateOn, " OFF ": RedfishPowerStateOff,
		"whatever": RedfishPowerStateUnknown, "": RedfishPowerStateUnknown,
	}
	for in, want := range cases {
		if got := NormalizeRedfishPowerState(in); got != want {
			t.Fatalf("normalize(%q)=%q want %q", in, got, want)
		}
	}
}

// TestProbeRedfishPowerState covers the lightweight fresh PowerState read.
func TestProbeRedfishPowerState(t *testing.T) {
	ts := serveRedfish(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/redfish/v1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"RedfishVersion": "1.6.0",
				"Systems":        map[string]any{"@odata.id": "/redfish/v1/Systems"},
			})
		case "/redfish/v1/Systems":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Members": []any{map[string]any{"@odata.id": "/redfish/v1/Systems/1"}},
			})
		case "/redfish/v1/Systems/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":         "1",
				"PowerState": "On",
				"Status":     map[string]any{"Health": "OK"},
			})
		default:
			http.NotFound(w, r)
		}
	})
	res, err := ProbeRedfishPowerState(context.Background(), ts.Listener.Addr().String(), "admin", "pw", "")
	if err != nil {
		t.Fatalf("ProbeRedfishPowerState: %v", err)
	}
	if res.PowerState != RedfishPowerStateOn {
		t.Fatalf("expected On, got %q", res.PowerState)
	}
	if res.SystemID != "1" {
		t.Fatalf("expected system id 1, got %q", res.SystemID)
	}
}

// TestProbeRedfishPowerStateSystemPin covers multi-system blade servers: when
// systemID is given, the observation must bind to that System member, not the
// first reachable one.
func TestProbeRedfishPowerStateSystemPin(t *testing.T) {
	ts := serveRedfish(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/redfish/v1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"RedfishVersion": "1.6.0",
				"Systems":        map[string]any{"@odata.id": "/redfish/v1/Systems"},
			})
		case "/redfish/v1/Systems":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Members": []any{
					map[string]any{"@odata.id": "/redfish/v1/Systems/1"},
					map[string]any{"@odata.id": "/redfish/v1/Systems/2"},
				},
			})
		case "/redfish/v1/Systems/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":         "1",
				"PowerState": "On",
			})
		case "/redfish/v1/Systems/2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":         "2",
				"PowerState": "Off",
			})
		default:
			http.NotFound(w, r)
		}
	})
	res, err := ProbeRedfishPowerState(context.Background(), ts.Listener.Addr().String(), "admin", "pw", "2")
	if err != nil {
		t.Fatalf("ProbeRedfishPowerState: %v", err)
	}
	if res.SystemID != "2" || res.PowerState != RedfishPowerStateOff {
		t.Fatalf("expected pinned system 2 Off, got %+v", res)
	}
	// Unknown systemID must NOT silently fall back to another System (P1-05 strict binding).
	_, err = ProbeRedfishPowerState(context.Background(), ts.Listener.Addr().String(), "admin", "pw", "99")
	if err == nil {
		t.Fatal("expected error for unknown pinned system, got nil")
	}
	if !strings.Contains(err.Error(), "99") {
		t.Fatalf("expected error mentioning system 99, got %v", err)
	}
}

// TestProbeRedfishPowerStateAuth covers 401 surfacing as an auth error.
func TestProbeRedfishPowerStateAuth(t *testing.T) {
	ts := serveRedfish(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	_, err := ProbeRedfishPowerState(context.Background(), ts.Listener.Addr().String(), "admin", "pw", "")
	if err == nil {
		t.Fatal("expected auth error, got nil")
	}
}
