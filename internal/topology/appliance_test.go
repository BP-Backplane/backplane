package topology

import (
	"context"
	"net/http"
	"net/http/httptest"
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
	if tel.Manufacturer != "Inspur" || tel.Model != "NF5280M5" || tel.PowerWatts != 320 || len(tel.Temperatures) != 1 || len(tel.Fans) != 1 {
		t.Fatalf("unexpected RedfishTelemetry: %+v", tel)
	}
}
