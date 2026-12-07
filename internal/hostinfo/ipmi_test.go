package hostinfo

import "testing"

func TestParseIPMILanPrint(t *testing.T) {
	sample := `Set in Progress         : Set Complete
Auth Type Support       : MD5 PASSWORD
IP Address Source       : Static Address
IP Address              : 100.69.0.11
Subnet Mask             : 255.255.255.0
MAC Address             : 7C:83:34:A0:34:C1
SNMP Community String   : public
Default Gateway IP      : 100.69.0.254`

	ip, mac := ParseIPMILanPrint(sample)
	if ip != "100.69.0.11" {
		t.Fatalf("expected IP 100.69.0.11, got %q", ip)
	}
	if mac != "7c:83:34:a0:34:c1" {
		t.Fatalf("expected MAC 7c:83:34:a0:34:c1, got %q", mac)
	}

	unconfigured := `IP Address Source       : Unspecified
IP Address              : 0.0.0.0
MAC Address             : 00:00:00:00:00:00`
	ip2, mac2 := ParseIPMILanPrint(unconfigured)
	if ip2 != "" || mac2 != "" {
		t.Fatalf("expected empty ip/mac for unconfigured LAN, got ip=%q mac=%q", ip2, mac2)
	}
}
