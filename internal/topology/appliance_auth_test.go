package topology

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProbeRedfishSessionAuthAnd401(t *testing.T) {
	t.Run("session auth succeeds and cleans up session", func(t *testing.T) {
		var sessionDeleted bool
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1":
				_, _ = w.Write([]byte(`{"RedfishVersion":"1.11.0"}`))
			case r.Method == http.MethodPost && r.URL.Path == "/redfish/v1/SessionService/Sessions":
				w.Header().Set("X-Auth-Token", "tok-session-1")
				w.Header().Set("Location", "/redfish/v1/SessionService/Sessions/1")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"Id":"1"}`))
			case r.Method == http.MethodDelete && r.URL.Path == "/redfish/v1/SessionService/Sessions/1":
				if r.Header.Get("X-Auth-Token") == "tok-session-1" {
					sessionDeleted = true
				}
				w.WriteHeader(http.StatusNoContent)
			case r.URL.Path == "/redfish/v1/Systems":
				if r.Header.Get("X-Auth-Token") != "tok-session-1" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = w.Write([]byte(`{"Members":[{"@odata.id":"/redfish/v1/Systems/1"}]}`))
			case r.URL.Path == "/redfish/v1/Systems/1":
				if r.Header.Get("X-Auth-Token") != "tok-session-1" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = w.Write([]byte(`{"Manufacturer":"Inspur","Model":"NF5280M6","SerialNumber":"SN123456","PowerState":"On","BiosVersion":"5.2.1","ProcessorSummary":{"Count":2,"Model":"Xeon"},"MemorySummary":{"TotalSystemMemoryGiB":512}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		addr := strings.TrimPrefix(srv.URL, "https://")
		tel, err := ProbeRedfish(context.Background(), addr, "admin", "secret")
		if err != nil {
			t.Fatalf("expected session auth probe to succeed, got error: %v", err)
		}
		if tel.Model != "NF5280M6" || tel.SerialNumber != "SN123456" || tel.PowerState != "On" || tel.BiosVersion != "5.2.1" {
			t.Fatalf("unexpected telemetry: %+v", tel)
		}
		if !sessionDeleted {
			t.Fatalf("expected Redfish session to be deleted on cleanup")
		}
	})

	t.Run("unauthenticated 401 on Systems returns error", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/redfish/v1":
				_, _ = w.Write([]byte(`{"RedfishVersion":"1.6.0"}`))
			case "/redfish/v1/Systems", "/redfish/v1/SessionService/Sessions":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"Invalid Authentication"}}`))
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		}))
		defer srv.Close()

		addr := strings.TrimPrefix(srv.URL, "https://")
		if _, err := ProbeRedfish(context.Background(), addr, "", ""); err == nil {
			t.Fatalf("expected 401 on /redfish/v1/Systems to return an error, got nil")
		}
	})
}
