// Package graph defines the universal topology graph model shared by Master and Agent.
package graph

import (
	"errors"
	"fmt"
	"strings"
)

// NodeKind identifies the role of a vertex in the unified topology graph.
type NodeKind string

const (
	KindSite              NodeKind = "SITE"
	KindRack              NodeKind = "RACK"
	KindRouter            NodeKind = "ROUTER"
	KindSwitch            NodeKind = "SWITCH"
	KindVirtualHub        NodeKind = "VIRTUAL_HUB"
	KindHost              NodeKind = "HOST"
	KindHypervisor        NodeKind = "HYPERVISOR"
	KindVM                NodeKind = "VM"
	KindLXC               NodeKind = "LXC"
	KindCPUSocket         NodeKind = "CPU_SOCKET"
	KindPCIeSwitch        NodeKind = "PCIE_SWITCH"
	KindNVSwitch          NodeKind = "NVSWITCH"
	KindPCIeSlot          NodeKind = "PCIE_SLOT"
	KindGPU               NodeKind = "GPU"
	KindNIC               NodeKind = "NIC"
	KindStorageController NodeKind = "STORAGE_CONTROLLER"
	KindDrive             NodeKind = "DRIVE"
	KindDIMMSlot          NodeKind = "DIMM_SLOT"
)

// NormalizeBDF converts PCI bus-device-function strings (e.g. "00000000:1C:00.0")
// into canonical lowercase "dddd:bb:dd.f" form ("0000:1c:00.0"), preserving >4-hex domains such as Intel VMD.
func NormalizeBDF(bdf string) string {
	s := strings.ToLower(strings.TrimSpace(bdf))
	if s == "" {
		return ""
	}
	parts := strings.Split(s, ":")
	if len(parts) == 3 {
		dom := strings.TrimLeft(parts[0], "0")
		if len(dom) < 4 {
			dom = strings.Repeat("0", 4-len(dom)) + dom
		}
		parts[0] = dom
		return strings.Join(parts, ":")
	}
	if len(parts) == 2 {
		return "0000:" + s
	}
	return s
}

// EdgeRelation describes the physical or logical relationship between two nodes.
type EdgeRelation string

const (
	RelContains   EdgeRelation = "CONTAINS"
	RelMountedOn  EdgeRelation = "MOUNTED_ON"
	RelConnectsTo EdgeRelation = "CONNECTS_TO"
	RelPeerLink   EdgeRelation = "PEER_LINK"
)

// NodeStatus represents the live reachability or health state of a node.
type NodeStatus string

const (
	StatusOnline      NodeStatus = "online"
	StatusOffline     NodeStatus = "offline"
	StatusUnreachable NodeStatus = "unreachable"
	StatusUnknown     NodeStatus = "unknown"
)

// Node represents a single physical, virtual, or hardware element in the topology.
type Node struct {
	ID       string         `json:"id"`
	Kind     NodeKind       `json:"kind"`
	Name     string         `json:"name"`
	Status   NodeStatus     `json:"status"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// Edge represents a directed or peer connection between two topology nodes.
type Edge struct {
	ID       string         `json:"id"`
	From     string         `json:"from"`
	To       string         `json:"to"`
	Relation EdgeRelation   `json:"relation"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// TopologyGraph is a self-contained slice or full view of the unified graph.
type TopologyGraph struct {
	Nodes []Node `json:"nodes"`
	Edges []Edge `json:"edges"`
}

// Validate checks structural integrity of nodes and edges in the graph.
func (g *TopologyGraph) Validate() error {
	if g == nil {
		return errors.New("topology graph is nil")
	}

	seenNodes := make(map[string]struct{}, len(g.Nodes))
	for _, n := range g.Nodes {
		if n.ID == "" {
			return errors.New("node id cannot be empty")
		}
		if n.Kind == "" {
			return fmt.Errorf("node %q kind cannot be empty", n.ID)
		}
		if _, dup := seenNodes[n.ID]; dup {
			return fmt.Errorf("duplicate node id %q", n.ID)
		}
		seenNodes[n.ID] = struct{}{}
	}

	seenEdges := make(map[string]struct{}, len(g.Edges))
	for _, e := range g.Edges {
		if e.ID == "" {
			return errors.New("edge id cannot be empty")
		}
		if _, dup := seenEdges[e.ID]; dup {
			return fmt.Errorf("duplicate edge id %q", e.ID)
		}
		seenEdges[e.ID] = struct{}{}
		if e.Relation == "" {
			return fmt.Errorf("edge %q relation cannot be empty", e.ID)
		}
		if _, ok := seenNodes[e.From]; !ok {
			return fmt.Errorf("edge %q references missing source node %q", e.ID, e.From)
		}
		if _, ok := seenNodes[e.To]; !ok {
			return fmt.Errorf("edge %q references missing target node %q", e.ID, e.To)
		}
	}

	return nil
}
