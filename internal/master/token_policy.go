package master

// F-02 · PAT（个人访问令牌）策略：权限目录、令牌策略与请求级作用域。
//
// 策略语义（冻结）：
//   - policy == nil：无限制，沿用角色 RBAC 的全部能力（兼容 F-02 之前的旧令牌）；
//   - policy != nil（含空结构体）：显式受限，权限/分组/节点三个维度同时收窄，
//     任一维度为空集合即该维度全部拒绝；策略只能在角色 RBAC 能力内做收窄，绝不能扩权。

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// PAT 权限目录（初始 7 项，冻结：新增须走契约评审）。
const (
	PermNodesRead      = "nodes.read"
	PermTopologyRead   = "topology.read"
	PermMetricsRead    = "metrics.read"
	PermAIRead         = "ai.read"
	PermAlertsRead     = "alerts.read"
	PermAlertsAck      = "alerts.ack"
	PermInspectionsRun = "inspections.run"
)

var tokenPermissionCatalog = []string{
	PermNodesRead, PermTopologyRead, PermMetricsRead, PermAIRead,
	PermAlertsRead, PermAlertsAck, PermInspectionsRun,
}

const (
	tokenPolicyMaxGroups   = 64
	tokenPolicyMaxNodeIDs  = 256
	tokenPolicyMaxEntryLen = 128
)

// TokenPolicy 是 PAT 的可选策略（nil 表示无限制）。
type TokenPolicy struct {
	Permissions []string `json:"permissions"`
	Groups      []string `json:"groups"`
	NodeIDs     []string `json:"node_ids"`
}

// normalize 返回逐项 trim + 去重（保持原顺序）的副本；nil 接收者返回 nil。
func (p *TokenPolicy) normalize() *TokenPolicy {
	if p == nil {
		return nil
	}
	dedupe := func(in []string) []string {
		out := make([]string, 0, len(in))
		seen := make(map[string]bool, len(in))
		for _, v := range in {
			v = strings.TrimSpace(v)
			if v == "" || seen[v] {
				continue
			}
			seen[v] = true
			out = append(out, v)
		}
		return out
	}
	return &TokenPolicy{Permissions: dedupe(p.Permissions), Groups: dedupe(p.Groups), NodeIDs: dedupe(p.NodeIDs)}
}

// validate 校验策略：权限必须落在目录内且不重复；groups/node_ids 限制数量与单项长度。
func (p *TokenPolicy) validate() error {
	if p == nil {
		return nil
	}
	if len(p.Permissions) > len(tokenPermissionCatalog) {
		return errors.New("令牌权限数量超过上限")
	}
	seen := make(map[string]bool, len(p.Permissions))
	for _, perm := range p.Permissions {
		perm = strings.TrimSpace(perm)
		if !slices.Contains(tokenPermissionCatalog, perm) {
			return fmt.Errorf("未知权限 %q", perm)
		}
		if seen[perm] {
			return fmt.Errorf("重复权限 %q", perm)
		}
		seen[perm] = true
	}
	checkList := func(name string, list []string, max int) error {
		if len(list) > max {
			return fmt.Errorf("令牌 %s 数量超过上限（%d）", name, max)
		}
		for _, v := range list {
			if len(strings.TrimSpace(v)) > tokenPolicyMaxEntryLen {
				return fmt.Errorf("令牌 %s 单项过长", name)
			}
		}
		return nil
	}
	if err := checkList("groups", p.Groups, tokenPolicyMaxGroups); err != nil {
		return err
	}
	return checkList("node_ids", p.NodeIDs, tokenPolicyMaxNodeIDs)
}

// allowsPermission：nil 策略全放行；空集合全拒绝。
func (p *TokenPolicy) allowsPermission(perm string) bool {
	if p == nil {
		return true
	}
	return slices.Contains(p.Permissions, perm)
}

// allowsNodeID：nil 策略全放行；否则须命中 node_ids。
func (p *TokenPolicy) allowsNodeID(id string) bool {
	if p == nil {
		return true
	}
	return slices.Contains(p.NodeIDs, id)
}

// allowsGroup：nil 策略全放行；groups 为空集合表示不限分组（由 node_ids 兜底收窄）；
// 非空时须命中 groups。
func (p *TokenPolicy) allowsGroup(group string) bool {
	if p == nil {
		return true
	}
	if len(p.Groups) == 0 {
		return true
	}
	return slices.Contains(p.Groups, strings.TrimSpace(group))
}

// nodeInScope 判断节点是否落在策略作用域内（node_ids 命中或分组命中；
// 分组成员在请求时实时解析，天然支持分组成员动态变化）。
// 冻结语义：受限令牌（policy != nil）下 node_ids 与 groups 双维度都空 =
// 匹配 0 个节点（不是"不限"——与 allowsNodeID/allowsGroup 的空集合语义一致：
// 权限/节点/分组任一维度空集合即该维度全部拒绝）。前端策略预览须与此对齐。
func (p *TokenPolicy) nodeInScope(n NodeRecord) bool {
	if p == nil {
		return true
	}
	if p.allowsNodeID(n.ID) {
		return true
	}
	return len(p.Groups) > 0 && p.allowsGroup(n.Meta.Group)
}

// filterNodes 返回落在策略作用域内的节点子集（nil 策略原样返回）。
func (p *TokenPolicy) filterNodes(nodes []NodeRecord) []NodeRecord {
	if p == nil {
		return nodes
	}
	out := make([]NodeRecord, 0, len(nodes))
	for _, n := range nodes {
		if p.nodeInScope(n) {
			out = append(out, n)
		}
	}
	return out
}

// filterNodeIDs 返回落在策略作用域内的节点 ID 子集（nil 策略原样返回）。
func (p *TokenPolicy) filterNodeIDs(ids []string) []string {
	if p == nil {
		return ids
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if p.allowsNodeID(id) {
			out = append(out, id)
		}
	}
	return out
}

// tokenPolicyScope 是请求级 PAT 策略作用域（由 withConsoleAuth 注入请求上下文）。
type tokenPolicyScope struct {
	policy *TokenPolicy
}

func requestPATScope(r *http.Request) tokenPolicyScope {
	sc, _ := r.Context().Value(patScopeKey{}).(tokenPolicyScope)
	return sc
}

func (sc tokenPolicyScope) active() bool                     { return sc.policy != nil }
func (sc tokenPolicyScope) allowPermission(perm string) bool { return sc.policy.allowsPermission(perm) }
func (sc tokenPolicyScope) allowNodeID(id string) bool       { return sc.policy.allowsNodeID(id) }
func (sc tokenPolicyScope) allowGroup(group string) bool     { return sc.policy.allowsGroup(group) }
func (sc tokenPolicyScope) nodeInScope(n NodeRecord) bool    { return sc.policy.nodeInScope(n) }
func (sc tokenPolicyScope) filterNodes(nodes []NodeRecord) []NodeRecord {
	return sc.policy.filterNodes(nodes)
}
func (sc tokenPolicyScope) filterNodeIDs(ids []string) []string { return sc.policy.filterNodeIDs(ids) }

// scopeNodeAllowed 判断节点 id 是否落在策略作用域：node_ids 命中，
// 或节点实时分组命中（分组成员动态变化天然生效）。节点不存在时仅按
// node_ids 判定（不存在节点的 404 由 handler 自行处理）。
func scopeNodeAllowed(s *Server, id string, scope tokenPolicyScope) bool {
	if !scope.active() {
		return true
	}
	if scope.policy.allowsNodeID(id) {
		return true
	}
	if len(scope.policy.Groups) == 0 {
		return false
	}
	if rec, ok := s.store.GetNode(id); ok {
		return scope.policy.allowsGroup(rec.Meta.Group)
	}
	return false
}

// patRouteDenied 是 patRoutePermissions 的哨兵值：该路由对受限令牌显式不开放。
const patRouteDenied = "deny"

// patRoutePermissions 是受保护路由 → PAT 所需权限的显式映射（受限令牌的白名单），
// 穷举覆盖全部已注册受保护路由（新增路由必须同步登记，见 TestPATScopeRouteCoverage）：
//   - 值为具体权限：受限令牌须持有该权限；
//   - 值为空串：显式豁免 PAT 权限（仅由角色 RBAC / 指令级 RBAC 把关）——
//     身份类（auth/session、auth/logout）与指令通道（nodes/{id}/command，
//     动作级收敛在 withConsoleAuth 的 patCommandDenial 内另行把关）；
//   - 值为 patRouteDenied：受限令牌一律 403。
//
// 未列出的受保护路由对受限令牌（policy != nil）同样默认拒绝（403）。
var patRoutePermissions = map[string]string{
	// 身份豁免（受限令牌可用）。
	"GET /api/v1/auth/session": "",
	"POST /api/v1/auth/logout": "",
	// 指令通道（角色 + bmc_power 动作级收敛在 withConsoleAuth 的 patCommandDenial 内把关）。
	"POST /api/v1/nodes/{id}/command": "",
	// 节点与集群。
	"GET /api/v1/nodes":                PermNodesRead,
	"GET /api/v1/nodes/{id}":           PermNodesRead,
	"GET /api/v1/cluster/summary":      PermNodesRead,
	"GET /api/v1/versions/inventory":   PermNodesRead,
	"GET /api/v1/nodes/{id}/blueprint": PermNodesRead,
	"GET /api/v1/ws/events":            PermNodesRead,
	"GET /api/v1/bmc":                  PermNodesRead,
	// 拓扑。
	"GET /api/v1/topology":            PermTopologyRead,
	"GET /api/v1/nodes/{id}/topology": PermTopologyRead,
	// 指标与日志。
	"GET /api/v1/nodes/{id}/metrics/history":     PermMetricsRead,
	"GET /api/v1/nodes/{id}/kernel-logs":         PermMetricsRead,
	"GET /api/v1/nodes/{id}/webservices-targets": PermMetricsRead,
	"GET /api/v1/nodes/{id}/webservices-metrics": PermMetricsRead,
	"GET /api/v1/nodes/{id}/perf-analysis":       PermMetricsRead,
	"GET /api/v1/webservices/overview":           PermMetricsRead,
	// AI。
	"GET /api/v1/ai/overview":                 PermAIRead,
	"GET /api/v1/nodes/{id}/ai":               PermAIRead,
	"GET /api/v1/ai/endpoints":                PermAIRead,
	"GET /api/v1/ai/ip-stats":                 PermAIRead,
	"GET /api/v1/ai/history":                  PermAIRead,
	"GET /api/v1/ai/regressions":              PermAIRead,
	"/api/v1/ai/proxy/{service_id}/{path...}": PermAIRead,
	// 告警。
	"GET /api/v1/alerts/rules":             PermAlertsRead,
	"GET /api/v1/alerts/history":           PermAlertsRead,
	"GET /api/v1/alerts/silences":          PermAlertsRead,
	"POST /api/v1/alerts/history/{id}/ack": PermAlertsAck,
	// 巡检。
	"POST /api/v1/inspections": PermInspectionsRun,
	// 其余受保护路由：对受限令牌显式不开放。
	"POST /api/v1/auth/password":                               patRouteDenied,
	"GET /api/v1/auth/users":                                   patRouteDenied,
	"POST /api/v1/auth/users":                                  patRouteDenied,
	"PUT /api/v1/auth/users/{username}":                        patRouteDenied,
	"DELETE /api/v1/auth/users/{username}":                     patRouteDenied,
	"GET /api/v1/auth/tokens":                                  patRouteDenied,
	"POST /api/v1/auth/tokens":                                 patRouteDenied,
	"DELETE /api/v1/auth/tokens/{id}":                          patRouteDenied,
	"GET /api/v1/blueprints/catalog":                           patRouteDenied,
	"GET /api/v1/blueprints/item/{path...}":                    patRouteDenied,
	"POST /api/v1/blueprints/sync":                             patRouteDenied,
	"PUT /api/v1/versions/baseline":                            patRouteDenied,
	"GET /api/v1/nodes/{id}/terminal":                          patRouteDenied,
	"GET /api/v1/nodes/{id}/files/download":                    patRouteDenied,
	"POST /api/v1/nodes/{id}/files/upload":                     patRouteDenied,
	"PUT /api/v1/nodes/{id}/topology/layout":                   patRouteDenied,
	"POST /api/v1/ai/endpoints":                                patRouteDenied,
	"DELETE /api/v1/ai/endpoints/{id}":                         patRouteDenied,
	"GET /api/v1/audit":                                        patRouteDenied,
	"POST /api/v1/appliances/probe":                            patRouteDenied,
	"POST /api/v1/bmc/probe-batch":                             patRouteDenied,
	"POST /api/v1/bmc/power":                                   patRouteDenied,
	"GET /api/v1/bmc/operations/{id}":                          patRouteDenied,
	"PUT /api/v1/bmc/credentials":                              patRouteDenied,
	"POST /api/v1/tokens":                                      patRouteDenied,
	"GET /api/v1/openapi.json":                                 patRouteDenied,
	"GET /api/v1/commands/schema":                              patRouteDenied,
	"GET /api/docs":                                            patRouteDenied,
	"PUT /api/v1/nodes/{id}/webservices-targets":               patRouteDenied,
	"DELETE /api/v1/nodes/{id}/webservices-targets/{targetId}": patRouteDenied,
	"PUT /api/v1/alerts/rules":                                 patRouteDenied,
	"PUT /api/v1/alerts/rules/{id}":                            patRouteDenied,
	"GET /api/v1/alerts/webhooks":                              patRouteDenied,
	"PUT /api/v1/alerts/webhooks":                              patRouteDenied,
	"POST /api/v1/alerts/webhooks":                             patRouteDenied,
	"PUT /api/v1/alerts/webhooks/{id}":                         patRouteDenied,
	"DELETE /api/v1/alerts/webhooks/{id}":                      patRouteDenied,
	"POST /api/v1/alerts/webhooks/{id}/test":                   patRouteDenied,
	"POST /api/v1/alerts/silences":                             patRouteDenied,
	"POST /api/v1/alerts/silences/preview":                     patRouteDenied,
	"DELETE /api/v1/alerts/silences/{id}":                      patRouteDenied,
	"PUT /api/v1/nodes/{id}/meta":                              patRouteDenied,
	"DELETE /api/v1/nodes/{id}":                                patRouteDenied,
	"GET /api/v1/system/info":                                  patRouteDenied,
	"GET /api/v1/system/settings":                              patRouteDenied,
	"PUT /api/v1/system/settings":                              patRouteDenied,
	"POST /api/v1/system/intervals/broadcast":                  patRouteDenied,
	"POST /api/v1/system/restart":                              patRouteDenied,
	"GET /api/v1/system/update/check":                          patRouteDenied,
	"POST /api/v1/system/update/master":                        patRouteDenied,
	"POST /api/v1/system/update/agents":                        patRouteDenied,
	"POST /api/v1/system/db/test":                              patRouteDenied,
	"POST /api/v1/system/db/migrate":                           patRouteDenied,
}

// patRoutePermission 返回路由 pattern 映射的 PAT 权限；第二返回值 false 表示
// 该路由未显式映射（受限令牌默认拒绝）。
func patRoutePermission(pattern string) (string, bool) {
	perm, ok := patRoutePermissions[pattern]
	return perm, ok
}

// patRequiredPermission 把路由 pattern 映射到其所需的 PAT 权限
// （空串表示该路由无需 PAT 权限，仅靠角色 RBAC 把关；未映射路由同样返回空串，
// 默认拒绝语义由 patRoutePermission 的第二返回值承载）。
func patRequiredPermission(pattern string) string {
	perm, _ := patRoutePermission(pattern)
	return perm
}

// patNodeScopedPatterns 收集含 {id} 指向受管节点、需要强制节点作用域的路由 pattern。
var patNodeScopedPatterns = map[string]bool{
	"GET /api/v1/nodes/{id}":                     true,
	"GET /api/v1/nodes/{id}/topology":            true,
	"GET /api/v1/nodes/{id}/metrics/history":     true,
	"GET /api/v1/nodes/{id}/kernel-logs":         true,
	"GET /api/v1/nodes/{id}/ai":                  true,
	"GET /api/v1/nodes/{id}/webservices-targets": true,
	"GET /api/v1/nodes/{id}/webservices-metrics": true,
	"GET /api/v1/nodes/{id}/perf-analysis":       true,
	"GET /api/v1/nodes/{id}/blueprint":           true,
	"POST /api/v1/nodes/{id}/command":            true,
}

// patNodeIDFromPath 从 URL 路径中抽取节点作用域 pattern 的 {id} 段
// （取 "/nodes/" 之后到下一个 "/" 之前的片段；无则返回空串）。
func patNodeIDFromPath(path string) string {
	const marker = "/nodes/"
	idx := strings.Index(path, marker)
	if idx < 0 {
		return ""
	}
	rest := path[idx+len(marker):]
	if slash := strings.Index(rest, "/"); slash >= 0 {
		rest = rest[:slash]
	}
	if q := strings.Index(rest, "?"); q >= 0 {
		rest = rest[:q]
	}
	return rest
}

// patCommandDenial 对指令通道请求做受限令牌的收敛判定（R4-A P0-01）：
// 调用方（withConsoleAuth 与 handleNodeCommand）必须先严格解析出单个 JSON
// 对象命令（尾部数据/畸形 JSON 已由调用方以 400 拒绝），本函数只针对解析
// 结果判定，不再自行宽松重解析原始 body——杜绝 "中间件解析失败=放行、
// handler 解码首个对象成功" 的旁路。
// action=bmc_power 对受限令牌（policy != nil）一律拒绝——该动作等价
// POST /api/v1/bmc/power（专用端点对受限令牌 patRouteDenied），包括持有
// admin 角色的受限令牌（电源操作不在 7 项权限目录内，不存在显式允许路径）；
// 无限制旧令牌（policy == nil）不受影响，沿用 server.go 的收敛链路
// （confirm 门禁 + bmcVerifier + 审计）。其余动作放行（角色 RBAC 已在
// withConsoleAuth / handleNodeCommand 把关）。
func patCommandDenial(cred *apiToken, cmd protocol.CommandRequest) (bool, string) {
	if cred == nil || cred.Policy == nil {
		return false, ""
	}
	if strings.TrimSpace(cmd.Action) == "bmc_power" {
		return true, "令牌权限策略未开放 BMC 电源操作"
	}
	return false, ""
}

// patAIProxyServiceDenied 判定 AI 反向代理的 service_id 是否落在受限令牌
// 作用域：解析出的归属节点（manual endpoint 的 NodeID / 快照服务的 NodeID）
// 必须在 node_ids/分组命中；解析失败或归属节点为空（快照服务无 NodeID）
// 时无法过滤，一律拒绝（宁缺勿泄露）。无限制令牌恒放行。
func patAIProxyServiceDenied(s *Server, serviceID string, scope tokenPolicyScope) (bool, string) {
	if !scope.active() {
		return false, ""
	}
	_, _, nodeID, ok := s.resolveAIServiceEndpoint(serviceID)
	if !ok || !scopeNodeAllowed(s, nodeID, scope) {
		return true, "令牌权限策略不包含该 AI 服务所属节点"
	}
	return false, ""
}

// patAIBenchmarkEndpointDenied 判定 ai_service_benchmark 经 manual_id 引用的
// 存储端点是否落在受限令牌作用域（R4-A P0-03）。无限制令牌恒放行；受限令牌：
// 端点必须节点绑定（ownerNodeID 非空）且归属节点在 node_ids/分组命中；
// 非节点绑定端点无法归属，一律拒绝（宁缺勿泄露，与 patAIProxyServiceDenied
// 的快照服务语义对齐）。
func patAIBenchmarkEndpointDenied(s *Server, ownerNodeID string, scope tokenPolicyScope) (bool, string) {
	if !scope.active() {
		return false, ""
	}
	if strings.TrimSpace(ownerNodeID) == "" || !scopeNodeAllowed(s, ownerNodeID, scope) {
		return true, "令牌权限策略不包含该 AI 服务端点所属节点"
	}
	return false, ""
}
