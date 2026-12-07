package topology

import "testing"

func TestParseLLDPJSONAndProcNetARP(t *testing.T) {
	lldpRaw := []byte(`{
		"lldp": {
			"interface": [
				{
					"eth0": {
						"chassis": {
							"Leaf-SW-01": {
								"id": {"type": "mac", "value": "aa:bb:cc:dd:ee:ff"},
								"mgmt-ip": "100.69.1.254"
							}
						},
						"port": {
							"id": {"type": "ifname", "value": "Eth1/0/12"},
							"descr": "To-Server-01"
						}
					}
				}
			]
		}
	}`)
	neighbors := ParseLLDPJSON(lldpRaw)
	if len(neighbors) != 1 {
		t.Fatalf("expected 1 LLDP neighbor, got %+v", neighbors)
	}
	if neighbors[0].SysName != "Leaf-SW-01" || neighbors[0].PortID != "Eth1/0/12" || neighbors[0].MgmtIP != "100.69.1.254" {
		t.Fatalf("unexpected LLDP neighbor: %+v", neighbors[0])
	}

	arpRaw := `IP address       HW type     Flags       HW address            Mask     Device
100.69.1.10      0x1         0x2         aa:bb:cc:11:22:33     *        eth0
100.69.1.250     0x1         0x0         00:00:00:00:00:00     *        eth0
100.69.1.254     0x1         0x2         de:ad:be:ef:00:01     *        eth0`
	arps := ParseProcNetARP(arpRaw)
	if len(arps) != 2 || arps[0].IP != "100.69.1.10" || arps[1].IP != "100.69.1.254" {
		t.Fatalf("unexpected ARP neighbors: %+v", arps)
	}

	routeRaw := `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
vmbr0	00000000	01004564	0003	0	0	0	00000000	0	0	0
vmbr0	00004564	00000000	0001	0	0	0	0000FFFF	0	0	0`
	gws := ParseProcNetRouteGateways(routeRaw)
	if !gws["100.69.0.1"] {
		t.Fatalf("expected gateway 100.69.0.1, got %+v", gws)
	}

	enriched := EnrichARPNeighbors([]ARPNeighbor{
		{IP: "100.69.0.1", MAC: "bc:24:11:16:6d:d1", Iface: "vmbr0"},
		{IP: "100.69.0.102", MAC: "bc:24:11:87:ed:53", Iface: "vmbr0"},
		{IP: "100.69.0.250", MAC: "00:0f:e2:aa:bb:cc", Iface: "vmbr0"},
		{IP: "100.69.0.11", MAC: "7c:83:34:a0:34:c1", Iface: "vmbr0", OpenPorts: []int{22, 80, 443, 623}},
		{IP: "100.69.0.128", MAC: "10:d2:60:bc:bf:95", Iface: "vmbr0", OpenPorts: []int{22, 80, 443}},
		{IP: "100.69.0.181", MAC: "54:c6:ff:ef:3b:32", Iface: "vmbr0", OpenPorts: []int{22, 80, 443}},
	}, gws, false)
	if enriched[0].Role != "ROUTER" || enriched[0].Manageability != "appliance" {
		t.Fatalf("expected gateway to be ROUTER/appliance, got %+v", enriched[0])
	}
	if enriched[1].Role != "VM_GUEST" || enriched[1].Manageability != "guest" {
		t.Fatalf("expected bc:24:11 to be VM_GUEST/guest, got %+v", enriched[1])
	}
	if enriched[2].Role != "SWITCH" || enriched[2].Manageability != "appliance" {
		t.Fatalf("expected H3C OUI to be SWITCH/appliance, got %+v", enriched[2])
	}
	if enriched[3].Role != "BMC" || enriched[3].Manageability != "appliance" {
		t.Fatalf("expected port 623+22 device to be BMC/appliance, got %+v", enriched[3])
	}
	if enriched[4].Role != "SWITCH" || enriched[4].Manageability != "appliance" {
		t.Fatalf("expected Centec switch to be SWITCH/appliance, got %+v", enriched[4])
	}
	if enriched[5].Role != "SWITCH" || enriched[5].Manageability != "appliance" {
		t.Fatalf("expected H3C Comware switch to be SWITCH/appliance, got %+v", enriched[5])
	}
}
