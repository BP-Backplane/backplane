package topology

import (
	"net/url"
	"testing"
)

func TestTLVRoundTrip(t *testing.T) {
	// Short form and long form (>=128 bytes) both round-trip.
	for _, n := range []int{0, 1, 127, 128, 200, 300} {
		val := make([]byte, n)
		for i := range val {
			val[i] = byte(i)
		}
		pkt := encodeTLV(0x04, val)
		tag, body, rest, err := readTLV(pkt)
		if err != nil || tag != 0x04 || len(rest) != 0 || len(body) != n {
			t.Fatalf("n=%d: readTLV err=%v tag=%#x body=%d rest=%d", n, err, tag, len(body), len(rest))
		}
		for i := range body {
			if body[i] != byte(i) {
				t.Fatalf("n=%d: byte %d mismatch", n, i)
			}
		}
	}

	// Truncated inputs must error, not panic.
	if _, _, _, err := readTLV([]byte{0x30}); err == nil {
		t.Fatalf("expected error for truncated TLV")
	}
	if _, _, _, err := readTLV([]byte{0x30, 0x80, 0x01}); err == nil {
		t.Fatalf("expected error for invalid BER length")
	}
	if _, _, _, err := readTLV([]byte{0x30, 0x05, 0x01}); err == nil {
		t.Fatalf("expected error when length exceeds packet")
	}
}

func TestOIDEncodeDecode(t *testing.T) {
	cases := [][]int{
		{1, 3, 6, 1, 2, 1, 1, 1, 0},
		{1, 3, 6, 1, 2, 1, 4, 3, 0},
		{1, 2, 840, 113549, 1, 2, 3},
		{1, 3, 6, 1, 2, 1, 31, 1, 1, 1},
		{0, 0},
	}
	for _, oid := range cases {
		enc := encodeOID(oid)
		dec := decodeOID(enc)
		if !oidEqual(oid, dec) {
			t.Fatalf("round trip mismatch: %v -> %v", oid, dec)
		}
	}
	if encodeOID([]int{1}) != nil {
		t.Fatalf("expected nil for OID shorter than 2")
	}
	if decodeOID(nil) != nil {
		t.Fatalf("expected nil for empty OID bytes")
	}
	if oidEqual([]int{1, 3}, []int{1, 3, 6}) {
		t.Fatalf("oids of different lengths must not be equal")
	}
}

func TestOIDHasPrefix(t *testing.T) {
	oid := []int{1, 3, 6, 1, 2, 1, 2, 2, 1, 0}
	prefixes := [][]int{
		{1, 3, 6, 1, 2, 1, 2, 2},
		{1},
		{},
	}
	for _, p := range prefixes {
		if !oidHasPrefix(oid, p) {
			t.Fatalf("expected prefix %v of %v", p, oid)
		}
	}
	for _, p := range [][]int{
		{1, 3, 6, 1, 2, 1, 2, 2, 1, 0, 5},
		{1, 3, 6, 1, 2, 1, 2, 3},
	} {
		if oidHasPrefix(oid, p) {
			t.Fatalf("unexpected prefix match %v of %v", p, oid)
		}
	}
}

func TestWorseRedfishHealth(t *testing.T) {
	cases := []struct{ cur, next, want string }{
		{"", "Warning", "Warning"},
		{"Warning", "Critical", "Critical"},
		{"Critical", "Ok", "Critical"},
		{"Ok", "Warning", "Warning"},
		{"", "", ""},
		{"Unknown", "", "Unknown"},
	}
	for _, tc := range cases {
		if got := worseRedfishHealth(tc.cur, tc.next); got != tc.want {
			t.Fatalf("worseRedfishHealth(%q,%q) = %q, want %q", tc.cur, tc.next, got, tc.want)
		}
	}
}

func TestResolveRedfishURL(t *testing.T) {
	base, err := url.Parse("https://bmc.example.com/redfish/v1/Systems/")
	if err != nil {
		t.Fatal(err)
	}
	got, err := resolveRedfishURL(base, "1")
	if err != nil || got != "https://bmc.example.com/redfish/v1/Systems/1" {
		t.Fatalf("unexpected resolve: %q %v", got, err)
	}
	// Links must never downgrade to plain HTTP.
	got, err = resolveRedfishURL(base, "http://bmc.example.com/elsewhere")
	if err != nil || got[:5] != "https" {
		t.Fatalf("expected https scheme forced, got %q %v", got, err)
	}
	if _, err := resolveRedfishURL(base, "  "); err == nil {
		t.Fatalf("expected error for empty ref")
	}
}

func TestODataLinkHelpers(t *testing.T) {
	if odataLink(nil, "Chassis") != "" {
		t.Fatalf("expected empty for nil doc")
	}
	doc := map[string]any{
		"Chassis": map[string]any{"@odata.id": " /redfish/v1/Chassis/1 "},
		"Bad":     "not-a-map",
	}
	if odataLink(doc, "Chassis") != "/redfish/v1/Chassis/1" {
		t.Fatalf("unexpected odata link: %q", odataLink(doc, "Chassis"))
	}
	if odataLink(doc, "Bad") != "" || odataLink(doc, "Missing") != "" {
		t.Fatalf("expected empty for non-map/missing keys")
	}

	col := map[string]any{
		"Members": []any{
			map[string]any{"@odata.id": " /a "},
			"garbage",
			map[string]any{"@odata.id": "  "},
			map[string]any{"@odata.id": "/b"},
		},
	}
	if ids := allMemberODataIDs(col, 0); len(ids) != 2 || ids[0] != "/a" || ids[1] != "/b" {
		t.Fatalf("unexpected member ids: %+v", ids)
	}
	if ids := allMemberODataIDs(col, 1); len(ids) != 1 {
		t.Fatalf("expected maxItems limit, got %+v", ids)
	}
	if ids := allMemberODataIDs(map[string]any{}, 10); ids != nil {
		t.Fatalf("expected nil for missing Members")
	}
}

func TestRedfishResetActionExtraction(t *testing.T) {
	sys := map[string]any{
		"Actions": map[string]any{
			"#ComputerSystem.Reset": map[string]any{
				"target":                            "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset",
				"ResetType@Redfish.AllowableValues": []any{"On", " ForceOff ", "", 42},
			},
		},
	}
	got := redfishResetAction(sys)
	if got != "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset" {
		t.Fatalf("unexpected reset action: %q", got)
	}
	types := redfishAllowableResetTypes(sys)
	if len(types) != 2 || types[0] != "On" || types[1] != "ForceOff" {
		t.Fatalf("unexpected allowable reset types: %+v", types)
	}
	if redfishResetAction(map[string]any{}) != "" {
		t.Fatalf("expected empty for missing Actions")
	}
	if redfishAllowableResetTypes(map[string]any{"Actions": "bad"}) != nil {
		t.Fatalf("expected nil for non-map Actions")
	}
}
