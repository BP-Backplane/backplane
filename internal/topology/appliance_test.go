package topology

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestSNMPBEREncodeAndParse(t *testing.T) {
	oid := []int{1, 3, 6, 1, 2, 1, 1, 5, 0}
	encOID := encodeOID(oid)
	decOID := decodeOID(encOID)
	if !oidEqual(oid, decOID) {
		t.Fatalf("OID mismatch: got %v want %v", decOID, oid)
	}

	// Build a minimal SNMPv2c GetResponse packet carrying sysName = "Centec-SW-01"
	vb := encodeTLV(0x30, append(encodeTLV(0x06, encOID), encodeTLV(0x04, []byte("Centec-SW-01"))...))
	vbList := encodeTLV(0x30, vb)
	var pduBody []byte
	pduBody = append(pduBody, encodeTLV(0x02, encodeInt(42))...)
	pduBody = append(pduBody, 0x02, 0x01, 0x00, 0x02, 0x01, 0x00)
	pduBody = append(pduBody, vbList...)
	pdu := encodeTLV(0xA2, pduBody)
	var msgBody []byte
	msgBody = append(msgBody, 0x02, 0x01, 0x01)
	msgBody = append(msgBody, encodeTLV(0x04, []byte("public"))...)
	msgBody = append(msgBody, pdu...)
	pkt := encodeTLV(0x30, msgBody)

	val, err := ParseSNMPResponse(pkt)
	if err != nil {
		t.Fatalf("ParseSNMPResponse error: %v", err)
	}
	if val.strVal != "Centec-SW-01" {
		t.Fatalf("expected Centec-SW-01, got %q", val.strVal)
	}
}

func TestProbeRedfishMockBMC(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ := r.BasicAuth()
		if r.URL.Path != "/redfish/v1" && (user != "ro" || pass != "secret") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/redfish/v1":
			_, _ = w.Write([]byte(`{"RedfishVersion":"1.6.0","Name":"ISBMC"}`))
		case "/redfish/v1/Systems":
			_, _ = w.Write([]byte(`{"Members":[{"@odata.id":"/redfish/v1/Systems/1"}]}`))
		case "/redfish/v1/Systems/1":
			_, _ = w.Write([]byte(`{"Manufacturer":"Inspur","Model":"NF5280M5","SerialNumber":"SN123","BiosVersion":"4.1.2","PowerState":"On","Status":{"Health":"OK"},"ProcessorSummary":{"Count":2},"MemorySummary":{"TotalSystemMemoryGiB":256}}`))
		case "/redfish/v1/Managers":
			_, _ = w.Write([]byte(`{"Members":[{"@odata.id":"/redfish/v1/Managers/1"}]}`))
		case "/redfish/v1/Managers/1":
			_, _ = w.Write([]byte(`{"ManagerType":"BMC","FirmwareVersion":"3.20"}`))
		case "/redfish/v1/Chassis":
			_, _ = w.Write([]byte(`{"Members":[{"@odata.id":"/redfish/v1/Chassis/1"}]}`))
		case "/redfish/v1/Chassis/1":
			_, _ = w.Write([]byte(`{"Manufacturer":"Inspur","Model":"NF5280M5"}`))
		case "/redfish/v1/Chassis/1/Thermal":
			_, _ = w.Write([]byte(`{"Temperatures":[{"Name":"CPU0","ReadingCelsius":45}],"Fans":[{"Name":"FAN1","Reading":4200,"ReadingUnits":"RPM"}]}`))
		case "/redfish/v1/Chassis/1/Power":
			_, _ = w.Write([]byte(`{"PowerControl":[{"PowerConsumedWatts":320}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	hostPort := strings.TrimPrefix(srv.URL, "https://")
	tel, err := ProbeRedfish(context.Background(), hostPort, "ro", "secret")
	if err != nil {
		t.Fatalf("ProbeRedfish error: %v", err)
	}
	if tel.Manufacturer != "Inspur" || tel.Model != "NF5280M5" || tel.BMCFirmwareVersion != "3.20" || tel.PowerWatts != 320 || len(tel.Temperatures) != 1 || len(tel.Fans) != 1 {
		t.Fatalf("unexpected RedfishTelemetry: %+v", tel)
	}
}

func TestProbeRedfishKeepsZeroRPMFanAndRejectsPlaintextHTTP(t *testing.T) {
	// 1. Plaintext HTTP server must NOT be accepted for Redfish (prevents cleartext credential downgrade).
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"RedfishVersion":"1.6.0"}`))
	}))
	defer plain.Close()
	if _, err := ProbeRedfish(context.Background(), strings.TrimPrefix(plain.URL, "http://"), "admin", "secret"); err == nil {
		t.Fatalf("expected ProbeRedfish to refuse plaintext HTTP downgrade")
	}

	// 2. Absolute Location header must resolve cleanly without duplicating scheme/host.
	base := &url.URL{Scheme: "https", Host: "10.0.0.5"}
	if got, err := resolveRedfishURL(base, "https://10.0.0.5/redfish/v1/SessionService/Sessions/42"); err != nil || got != "https://10.0.0.5/redfish/v1/SessionService/Sessions/42" {
		t.Fatalf("unexpected resolved absolute URL: %q err=%v", got, err)
	}
	if got, err := resolveRedfishURL(base, "/redfish/v1/SessionService/Sessions/42"); err != nil || got != "https://10.0.0.5/redfish/v1/SessionService/Sessions/42" {
		t.Fatalf("unexpected resolved relative URL: %q err=%v", got, err)
	}

	// 3. 0 RPM stalled fan must be preserved; Absent fan must be skipped.
	res := &RedfishTelemetry{}
	appendLegacyThermal(res, map[string]any{
		"Temperatures": []any{
			map[string]any{"Name": "Ambient", "ReadingCelsius": float64(0)},
			map[string]any{"Name": "AbsentTemp", "ReadingCelsius": float64(25), "Status": map[string]any{"State": "Absent"}},
		},
		"Fans": []any{
			map[string]any{"Name": "FAN1_STALLED", "Reading": float64(0), "ReadingUnits": "RPM", "Status": map[string]any{"State": "Enabled"}},
			map[string]any{"Name": "FAN2_ABSENT", "Reading": float64(0), "ReadingUnits": "RPM", "Status": map[string]any{"State": "Absent"}},
		},
	}, "")
	if len(res.Temperatures) != 1 || res.Temperatures[0].Name != "Ambient" || res.Temperatures[0].Value != 0 {
		t.Fatalf("unexpected temperatures: %+v", res.Temperatures)
	}
	if len(res.Fans) != 1 || res.Fans[0].Name != "FAN1_STALLED" || res.Fans[0].Value != 0 {
		t.Fatalf("0 RPM stalled fan must be kept and Absent fan skipped, got %+v", res.Fans)
	}
}

func TestResolveSNMPIfaceSpeedMbps(t *testing.T) {
	if got := ResolveSNMPIfaceSpeedMbps(100000, 4294967295); got != 100000 {
		t.Fatalf("expected 100000 Mbps from ifHighSpeed, got %d", got)
	}
	if got := ResolveSNMPIfaceSpeedMbps(0, 4294967295); got != 0 {
		t.Fatalf("saturated 32-bit ifSpeed must not report fake 4294 Mbps, got %d", got)
	}
	if got := ResolveSNMPIfaceSpeedMbps(0, 1000000000); got != 1000 {
		t.Fatalf("expected 1000 Mbps from legacy ifSpeed, got %d", got)
	}
}

func TestPickResetTypeMapping(t *testing.T) {
	cases := []struct {
		op        string
		allowable []string
		wantType  string
	}{
		{"on", []string{"On", "ForceOff", "GracefulShutdown", "ForceRestart", "PowerCycle"}, "On"},
		{"off", []string{"On", "ForceOff", "GracefulShutdown", "ForceRestart"}, "ForceOff"},
		{"off", []string{"GracefulShutdown", "ForceOff"}, "ForceOff"},
		{"cycle", []string{"ForceRestart", "PowerCycle"}, "ForceRestart"},
		{"cycle", []string{"PowerCycle", "GracefulRestart"}, "PowerCycle"},
		{"on", nil, "On"},
		{"off", nil, "ForceOff"},
		{"cycle", nil, "ForceRestart"},
		{"off", []string{"On", "ForceOn"}, "ForceOff"},
		{"on", []string{"GracefulRestart"}, "On"},
	}
	for _, c := range cases {
		score, got := pickResetType(c.op, c.allowable)
		if got != c.wantType || score <= 0 {
			t.Fatalf("pickResetType(%q, %v) = (%d, %q), want %q", c.op, c.allowable, score, got, c.wantType)
		}
	}
	if _, err := ResetRedfishPower(context.Background(), "10.0.0.1", "u", "p", "reboot"); err == nil {
		t.Fatal("expected unsupported operation to error")
	}
}

func TestResetRedfishPowerDispatch(t *testing.T) {
	var resetBody map[string]any
	var resetHits int
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1":
			_, _ = w.Write([]byte(`{"RedfishVersion":"1.11.0"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1/Systems":
			_, _ = w.Write([]byte(`{"Members":[{"@odata.id":"/redfish/v1/Systems/1"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/redfish/v1/Systems/1":
			_, _ = w.Write([]byte(`{"Id":"1","PowerState":"On","Actions":{"#ComputerSystem.Reset":{"target":"/redfish/v1/Systems/1/Actions/ComputerSystem.Reset","ResetType@Redfish.AllowableValues":["On","ForceOff","GracefulShutdown","ForceRestart"]}}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset":
			resetHits++
			_ = json.NewDecoder(r.Body).Decode(&resetBody)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "https://")
	res, err := ResetRedfishPower(context.Background(), addr, "admin", "secret", "off")
	if err != nil {
		t.Fatalf("expected power off dispatch to succeed, got: %v", err)
	}
	if res.ResetType != "ForceOff" || res.Operation != "off" || res.SystemID != "1" {
		t.Fatalf("unexpected reset result: %+v", res)
	}
	if resetHits != 1 || resetBody["ResetType"] != "ForceOff" {
		t.Fatalf("expected one ForceOff Reset POST, got hits=%d body=%v", resetHits, resetBody)
	}

	res2, err := ResetRedfishPower(context.Background(), addr, "admin", "secret", "cycle")
	if err != nil || res2.ResetType != "ForceRestart" {
		t.Fatalf("expected ForceRestart for cycle, got %+v err=%v", res2, err)
	}
}

func TestResetRedfishPowerAuthAndMissingAction(t *testing.T) {
	t.Run("systems collection rejects with 401", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/redfish/v1":
				_, _ = w.Write([]byte(`{"RedfishVersion":"1.11.0"}`))
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		}))
		defer srv.Close()
		_, err := ResetRedfishPower(context.Background(), strings.TrimPrefix(srv.URL, "https://"), "admin", "bad", "on")
		if err == nil || !strings.Contains(err.Error(), "401") {
			t.Fatalf("expected auth-classified error, got %v", err)
		}
	})

	t.Run("system without reset action reports unsupported", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/redfish/v1":
				_, _ = w.Write([]byte(`{"RedfishVersion":"1.11.0"}`))
			case r.URL.Path == "/redfish/v1/Systems":
				_, _ = w.Write([]byte(`{"Members":[{"@odata.id":"/redfish/v1/Systems/1"}]}`))
			case r.URL.Path == "/redfish/v1/Systems/1":
				_, _ = w.Write([]byte(`{"Id":"1","PowerState":"On"}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		_, err := ResetRedfishPower(context.Background(), strings.TrimPrefix(srv.URL, "https://"), "admin", "secret", "on")
		if err == nil || !strings.Contains(err.Error(), "#ComputerSystem.Reset") {
			t.Fatalf("expected missing-reset-action error, got %v", err)
		}
	})

	t.Run("reset POST rejected surfaces HTTP status", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/redfish/v1":
				_, _ = w.Write([]byte(`{"RedfishVersion":"1.11.0"}`))
			case r.URL.Path == "/redfish/v1/Systems":
				_, _ = w.Write([]byte(`{"Members":[{"@odata.id":"/redfish/v1/Systems/1"}]}`))
			case r.URL.Path == "/redfish/v1/Systems/1":
				_, _ = w.Write([]byte(`{"Id":"1","Actions":{"#ComputerSystem.Reset":{"target":"/redfish/v1/Systems/1/Actions/ComputerSystem.Reset"}}}`))
			case r.Method == http.MethodPost:
				w.WriteHeader(http.StatusLocked)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		_, err := ResetRedfishPower(context.Background(), strings.TrimPrefix(srv.URL, "https://"), "admin", "secret", "on")
		if err == nil || !strings.Contains(err.Error(), "423") {
			t.Fatalf("expected HTTP 423 rejection error, got %v", err)
		}
	})
}
