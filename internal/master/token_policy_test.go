package master

import (
	"slices"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestTokenPolicyValidateAndNormalize(t *testing.T) {
	// nil 策略合法。
	if err := (*TokenPolicy)(nil).validate(); err != nil {
		t.Fatalf("nil policy: %v", err)
	}
	// 空结构体（显式受限）合法。
	empty := &TokenPolicy{}
	if err := empty.validate(); err != nil {
		t.Fatalf("empty policy: %v", err)
	}
	// 未知权限拒绝。
	if err := (&TokenPolicy{Permissions: []string{"nodes.write"}}).validate(); err == nil {
		t.Fatal("expected unknown permission error")
	}
	// 重复权限拒绝。
	if err := (&TokenPolicy{Permissions: []string{PermNodesRead, PermNodesRead}}).validate(); err == nil {
		t.Fatal("expected duplicate permission error")
	}
	// 超过目录数量拒绝。
	many := make([]string, 0, len(tokenPermissionCatalog)+1)
	many = append(many, tokenPermissionCatalog...)
	many = append(many, PermNodesRead)
	if err := (&TokenPolicy{Permissions: many}).validate(); err == nil {
		t.Fatal("expected too-many-permissions error")
	}
	// groups/node_ids 数量上限。
	bigGroups := make([]string, tokenPolicyMaxGroups+1)
	for i := range bigGroups {
		bigGroups[i] = "g"
	}
	if err := (&TokenPolicy{Groups: bigGroups}).validate(); err == nil {
		t.Fatal("expected too-many-groups error")
	}
	bigNodes := make([]string, tokenPolicyMaxNodeIDs+1)
	for i := range bigNodes {
		bigNodes[i] = "n"
	}
	if err := (&TokenPolicy{NodeIDs: bigNodes}).validate(); err == nil {
		t.Fatal("expected too-many-node_ids error")
	}
	// normalize：trim + 去重 + 保序。
	n := (&TokenPolicy{
		Permissions: []string{" nodes.read ", PermNodesRead, PermAIRead},
		Groups:      []string{" lab ", "lab", "prod"},
		NodeIDs:     []string{" node-1 ", "node-1"},
	}).normalize()
	if !slices.Equal(n.Permissions, []string{PermNodesRead, PermAIRead}) {
		t.Fatalf("normalize permissions: %+v", n.Permissions)
	}
	if !slices.Equal(n.Groups, []string{"lab", "prod"}) {
		t.Fatalf("normalize groups: %+v", n.Groups)
	}
	if !slices.Equal(n.NodeIDs, []string{"node-1"}) {
		t.Fatalf("normalize node_ids: %+v", n.NodeIDs)
	}
	if (*TokenPolicy)(nil).normalize() != nil {
		t.Fatal("nil normalize should be nil")
	}
}

func TestTokenPolicyAllows(t *testing.T) {
	// nil 策略全放行。
	var nilPolicy *TokenPolicy
	if !nilPolicy.allowsPermission(PermNodesRead) || !nilPolicy.allowsNodeID("x") || !nilPolicy.allowsGroup("g") {
		t.Fatal("nil policy should allow everything")
	}
	// 空策略全拒绝（权限/节点/分组）。
	empty := &TokenPolicy{}
	if empty.allowsPermission(PermNodesRead) || empty.allowsNodeID("x") {
		t.Fatal("empty policy should deny permissions and nodes")
	}
	// groups 为空集合时不限分组。
	if !empty.allowsGroup("anything") {
		t.Fatal("empty groups should not restrict group")
	}
	// 显式权限/节点/分组。
	p := &TokenPolicy{Permissions: []string{PermNodesRead}, Groups: []string{"lab"}, NodeIDs: []string{"node-1"}}
	if !p.allowsPermission(PermNodesRead) || p.allowsPermission(PermAIRead) {
		t.Fatal("permission set mismatch")
	}
	if !p.allowsNodeID("node-1") || p.allowsNodeID("node-2") {
		t.Fatal("node set mismatch")
	}
	if !p.allowsGroup("lab") || p.allowsGroup("prod") {
		t.Fatal("group set mismatch")
	}
	// nodeInScope：node_ids 命中或分组命中。
	if !p.nodeInScope(NodeRecord{ID: "node-1"}) || !p.nodeInScope(NodeRecord{ID: "node-2", Meta: NodeMeta{Group: "lab"}}) {
		t.Fatal("nodeInScope mismatch")
	}
	if p.nodeInScope(NodeRecord{ID: "node-2", Meta: NodeMeta{Group: "prod"}}) {
		t.Fatal("node outside scope should be false")
	}
	// filterNodes / filterNodeIDs。
	nodes := []NodeRecord{
		{ID: "node-1"},
		{ID: "node-2", Meta: NodeMeta{Group: "lab"}},
		{ID: "node-3", Meta: NodeMeta{Group: "prod"}},
	}
	filtered := p.filterNodes(nodes)
	if len(filtered) != 2 || filtered[0].ID != "node-1" || filtered[1].ID != "node-2" {
		t.Fatalf("filterNodes: %+v", filtered)
	}
	if got := p.filterNodeIDs([]string{"node-1", "node-3"}); !slices.Equal(got, []string{"node-1"}) {
		t.Fatalf("filterNodeIDs: %+v", got)
	}
	// nil 策略 filter 原样返回。
	if got := nilPolicy.filterNodes(nodes); len(got) != 3 {
		t.Fatalf("nil filterNodes: %+v", got)
	}
}

func TestTokenPolicyRequiredPermission(t *testing.T) {
	cases := map[string]string{
		"GET /api/v1/nodes":                      PermNodesRead,
		"GET /api/v1/nodes/{id}":                 PermNodesRead,
		"GET /api/v1/versions/inventory":         PermNodesRead,
		"GET /api/v1/cluster/summary":            PermNodesRead,
		"GET /api/v1/topology":                   PermTopologyRead,
		"GET /api/v1/nodes/{id}/topology":        PermTopologyRead,
		"GET /api/v1/nodes/{id}/metrics/history": PermMetricsRead,
		"GET /api/v1/nodes/{id}/kernel-logs":     PermMetricsRead,
		"GET /api/v1/ai/overview":                PermAIRead,
		"GET /api/v1/nodes/{id}/ai":              PermAIRead,
		"GET /api/v1/alerts/rules":               PermAlertsRead,
		"GET /api/v1/alerts/history":             PermAlertsRead,
		"POST /api/v1/alerts/history/{id}/ack":   PermAlertsAck,
		"POST /api/v1/inspections":               PermInspectionsRun,
		"POST /api/v1/nodes/{id}/command":        "",
		"GET /api/v1/auth/session":               "",
	}
	for pattern, want := range cases {
		if got := patRequiredPermission(pattern); got != want {
			t.Fatalf("patRequiredPermission(%q) = %q, want %q", pattern, got, want)
		}
	}
}

func TestTokenPolicyNodeIDFromPath(t *testing.T) {
	cases := map[string]string{
		"/api/v1/nodes/node-1":                 "node-1",
		"/api/v1/nodes/node-1/topology":        "node-1",
		"/api/v1/nodes/node-1/metrics/history": "node-1",
		"/api/v1/nodes/node-1/command":         "node-1",
		"/api/v1/nodes":                        "",
		"/api/v1/cluster/summary":              "",
		"/api/v1/nodes/node-1?x=1":             "node-1",
	}
	for path, want := range cases {
		if got := patNodeIDFromPath(path); got != want {
			t.Fatalf("patNodeIDFromPath(%q) = %q, want %q", path, got, want)
		}
	}
}

// TestTokenPolicyPatCommandDenial 验证 R4-A P0-01：patCommandDenial 只针对
// 严格解析后的命令判定——bmc_power 对受限令牌一律拒绝，其余动作放行；
// Cookie 会话（cred nil）与无限制旧令牌（policy nil）不受影响。
func TestTokenPolicyPatCommandDenial(t *testing.T) {
	bmc := protocol.CommandRequest{Action: "bmc_power", Params: map[string]any{"confirm": true}}
	other := protocol.CommandRequest{Action: "service_control"}

	// Cookie 会话（cred nil）不受影响。
	if denied, _ := patCommandDenial(nil, bmc); denied {
		t.Fatal("cookie session should not be denied")
	}
	// 无限制旧令牌（policy nil）不受影响。
	if denied, _ := patCommandDenial(&apiToken{}, bmc); denied {
		t.Fatal("unrestricted token should not be denied")
	}
	// 受限令牌（含空策略与显式权限）：bmc_power 一律拒绝，其余动作放行。
	for _, p := range []*TokenPolicy{{}, {Permissions: []string{PermNodesRead}, NodeIDs: []string{"n1"}}} {
		cred := &apiToken{Role: roleAdmin, Policy: p}
		if denied, reason := patCommandDenial(cred, bmc); !denied || reason == "" {
			t.Fatalf("restricted token bmc_power should be denied: policy=%+v", p)
		}
		if denied, _ := patCommandDenial(cred, other); denied {
			t.Fatalf("restricted token other actions should pass: policy=%+v", p)
		}
	}
}
