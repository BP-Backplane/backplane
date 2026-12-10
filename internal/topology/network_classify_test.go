package topology

import (
	"testing"
)

func TestClassifyARPCases(t *testing.T) {
	cases := []struct {
		name      string
		in        ARPNeighbor
		isGateway bool
		isRedfish bool
		sshBanner string
		httpSrv   string
		wantRole  string
		wantMgmt  string
		wantGW    bool
	}{
		{"gateway overrides all", ARPNeighbor{MAC: "bc:24:11:00:00:00"}, true, false, "", "", "ROUTER", "appliance", true},
		{"redfish flag", ARPNeighbor{MAC: "00:11:22:33:44:55"}, false, true, "", "", "BMC", "appliance", false},
		{"port 623 implies BMC", ARPNeighbor{MAC: "00:11:22:33:44:55", OpenPorts: []int{22, 623}}, false, false, "", "", "BMC", "appliance", false},
		{"pve host 8006 wins over ssh", ARPNeighbor{MAC: "00:11:22:33:44:55", OpenPorts: []int{22, 8006}}, false, false, "", "", "PVE_HOST", "agent_eligible", false},
		{"vm guest with oui stays guest", ARPNeighbor{MAC: "bc:24:11:aa:bb:cc"}, false, false, "", "", "VM_GUEST", "guest", false},
		{"vm guest with 8006 is pve", ARPNeighbor{MAC: "52:54:00:aa:bb:cc", OpenPorts: []int{8006}}, false, false, "", "", "PVE_HOST", "agent_eligible", false},
		{"centec banner", ARPNeighbor{MAC: "00:11:22:33:44:55", OpenPorts: []int{80}}, false, false, "", "CTChttpd/1.0", "SWITCH", "appliance", false},
		{"centec by OUI vendor preserved", ARPNeighbor{MAC: "10:d2:60:aa:bb:cc", OpenPorts: []int{80}}, false, false, "", "cnos web", "SWITCH", "appliance", false},
		{"h3c banner", ARPNeighbor{MAC: "00:11:22:33:44:55"}, false, false, "", "H3C, Comware", "SWITCH", "appliance", false},
		{"cisco banner", ARPNeighbor{MAC: "00:11:22:33:44:55"}, false, false, "", "NX-OS", "SWITCH", "appliance", false},
		{"mikrotik banner is router", ARPNeighbor{MAC: "00:11:22:33:44:55"}, false, false, "Mikrotik", "", "ROUTER", "appliance", false},
		{"ssh implies linux host", ARPNeighbor{MAC: "00:11:22:33:44:55", OpenPorts: []int{22}}, false, false, "", "", "LINUX_HOST", "agent_eligible", false},
		{"switch role kept when ssh open", ARPNeighbor{MAC: "00:00:00:00:00:00", Role: "SWITCH", OpenPorts: []int{22}}, false, false, "", "", "SWITCH", "", false},
		{"bgp port implies router", ARPNeighbor{MAC: "00:11:22:33:44:55", OpenPorts: []int{179}}, false, false, "", "", "ROUTER", "appliance", false},
		{"rdp port implies windows", ARPNeighbor{MAC: "00:11:22:33:44:55", OpenPorts: []int{3389}}, false, false, "", "", "WINDOWS_HOST", "unknown", false},
		{"http with aspeed oui is BMC", ARPNeighbor{MAC: "00:17:b6:aa:bb:cc", OpenPorts: []int{80}}, false, false, "", "", "BMC", "appliance", false},
		{"http generic is appliance", ARPNeighbor{MAC: "00:11:22:33:44:55", OpenPorts: []int{443}}, false, false, "", "", "APPLIANCE", "appliance", false},
		{"no signal is unknown", ARPNeighbor{MAC: "00:11:22:33:44:55"}, false, false, "", "", "UNKNOWN", "unknown", false},
		{"oui vendor sets manageability", ARPNeighbor{MAC: "00:50:56:11:22:33"}, false, false, "", "", "VM_GUEST", "guest", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := tc.in
			classifyARP(&n, tc.isGateway, tc.isRedfish, tc.sshBanner, tc.httpSrv)
			if n.Role != tc.wantRole {
				t.Fatalf("role: got %q, want %q (neighbor %+v)", n.Role, tc.wantRole, tc.in)
			}
			if tc.wantMgmt != "" && n.Manageability != tc.wantMgmt {
				t.Fatalf("manageability: got %q, want %q", n.Manageability, tc.wantMgmt)
			}
			if n.IsGateway != tc.wantGW {
				t.Fatalf("isGateway: got %v, want %v", n.IsGateway, tc.wantGW)
			}
		})
	}
}

func TestEnrichARPNeighborsEdgeCases(t *testing.T) {
	if got := EnrichARPNeighbors(nil, nil, false); got != nil {
		t.Fatalf("expected nil for empty neighbors, got %+v", got)
	}
	if got := EnrichARPNeighbors([]ARPNeighbor{}, nil, false); got != nil {
		t.Fatalf("expected nil for empty slice, got %+v", got)
	}
	in := []ARPNeighbor{{IP: "10.0.0.1", MAC: "52:54:00:00:00:01"}}
	out := EnrichARPNeighbors(in, map[string]bool{"10.0.0.1": true}, false)
	if len(out) != 1 || out[0].Role != "ROUTER" {
		t.Fatalf("expected gateway classification, got %+v", out)
	}
	// Input must not be mutated in place.
	if in[0].Role != "" {
		t.Fatalf("input should not be mutated: %+v", in[0])
	}
}

func TestParseProcNetARPDedup(t *testing.T) {
	raw := `IP address       HW type     Flags       HW address            Mask     Device
10.0.0.2         0x1         0x2         aa:aa:aa:aa:aa:aa     *        eth0
10.0.0.2         0x1         0x2         aa:aa:aa:aa:aa:aa     *        eth0
10.0.0.3         0x1         0x2         bb:bb:bb:bb:bb:bb     *        eth0
short line
10.0.0.4         0x1         0x2         00:00:00:00:00:00     *        eth0
`
	got := ParseProcNetARP(raw)
	if len(got) != 2 || got[0].IP != "10.0.0.2" || got[1].IP != "10.0.0.3" {
		t.Fatalf("expected deduped 10.0.0.2 + 10.0.0.3, got %+v", got)
	}
}

func TestParseLLDPJSONVariants(t *testing.T) {
	// Map-form interface + mgmt-ip list + a chassis-less entry that must be skipped.
	raw := []byte(`{"lldp":{"interface":{"eth1":{"chassis":{"SW2":{"id":{"value":"aa:bb:cc:00:00:02"},"mgmt-ip":["10.9.9.9","10.9.9.10"]}},"port":{"id":{"value":"sw2-p1"},"descr":"uplink"}},"lo0":{}}}}`)
	got := ParseLLDPJSON(raw)
	if len(got) != 1 || got[0].LocalIface != "eth1" || got[0].SysName != "SW2" || got[0].MgmtIP != "10.9.9.9" || got[0].PortDesc != "uplink" {
		t.Fatalf("unexpected lldp parse: %+v", got)
	}
	if ParseLLDPJSON([]byte(`{"lldp":{"interface":`+"not json")) != nil {
		t.Fatalf("expected nil for invalid json")
	}
	if ParseLLDPJSON(nil) != nil {
		t.Fatalf("expected nil for empty input")
	}
}

func TestParseProcNetRouteGatewaysEdgeCases(t *testing.T) {
	// Only default route with RTF_GATEWAY (0x2) and nonzero gateway counts.
	raw := `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
eth0	00000000	0102A8C0	0003	0	0	0	00000000	0	0	0
eth0	00000000	00000000	0003	0	0	0	00000000	0	0	0
eth0	00000000	0302A8C0	0001	0	0	0	00000000	0	0	0
eth0	00000000	zzzzzzzz	0003	0	0	0	00000000	0	0	0
eth0	00000000	0402A8C0	0001	0	0	0	00000000	0	0	0
`
	got := ParseProcNetRouteGateways(raw)
	if len(got) != 1 || !got["192.168.2.1"] {
		t.Fatalf("expected only 192.168.2.1 gateway, got %+v", got)
	}
	if len(ParseProcNetRouteGateways("header only\n")) != 0 {
		t.Fatalf("expected no gateways for header-only input")
	}
}

func TestContainsInt(t *testing.T) {
	if !containsInt([]int{1, 2, 3}, 2) || containsInt([]int{1, 2, 3}, 4) || containsInt(nil, 1) {
		t.Fatalf("unexpected containsInt result")
	}
}
