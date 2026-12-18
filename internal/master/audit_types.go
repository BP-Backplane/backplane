// 审计日志（Audit Log）共享契约类型。
// 与 pkg/protocol/netprobe.go 的关系：net_firewall_status 是只读诊断 action，
// 约定不记审计日志；net_probe 会记审计（category=net_probe）。
// TS 对应类型见 web/src/types/backplane.ts 的 Audit* / Net* 分节。
package master

// AuditCategory 审计事件分类（字符串字面量即常量值，冻结：新增分类须走契约评审）。
type AuditCategory string

// 审计分类常量。
const (
	AuditCategoryService     AuditCategory = "service"
	AuditCategorySources     AuditCategory = "sources"
	AuditCategoryAIEndpoints AuditCategory = "ai_endpoints"
	AuditCategoryWebservices AuditCategory = "webservices"
	AuditCategoryAlerts      AuditCategory = "alerts"
	AuditCategoryBMCPower    AuditCategory = "bmc_power"
	AuditCategoryNodeMeta    AuditCategory = "node_meta"
	AuditCategoryTokens      AuditCategory = "tokens"
	AuditCategoryNetProbe    AuditCategory = "net_probe"
	AuditCategoryRuntime     AuditCategory = "runtime"
	AuditCategoryOperations  AuditCategory = "operations"
)

// AuditStatus 审计事件结果状态。
type AuditStatus string

// 审计状态常量。
const (
	AuditStatusSuccess AuditStatus = "success"
	AuditStatusFailed  AuditStatus = "failed"
)

// AuditEvent 一条审计记录。Detail 承载结构化上下文（已经 SanitizeAuditDetail 脱敏后写入）。
type AuditEvent struct {
	ID            string            `json:"id"`
	TimestampUnix int64             `json:"timestamp_unix"`
	Category      AuditCategory     `json:"category"`
	Action        string            `json:"action"`
	NodeID        string            `json:"node_id,omitempty"`
	Hostname      string            `json:"hostname,omitempty"`
	Target        string            `json:"target,omitempty"`
	Status        AuditStatus       `json:"status"`
	Summary       string            `json:"summary"`
	Detail        map[string]string `json:"detail,omitempty"`
	ClientIP      string            `json:"client_ip,omitempty"`
	Actor         string            `json:"actor,omitempty"`
	// AuthMethod 标识凭据类型（cookie / pat）；CredentialID 为 PAT 的非秘密 id
	//（cookie 会话留空）。绝不存原始令牌、哈希或 Authorization 头。
	AuthMethod   string `json:"auth_method,omitempty"`
	CredentialID string `json:"credential_id,omitempty"`
}

// AuditQueryFilter 审计查询过滤条件（非 wire 类型，仅 Store.Query 入参）。
// 各字段为空串表示不过滤该维度；q 对 Summary/Target/Action/Detail 键值做大小写不敏感子串匹配。
type AuditQueryFilter struct {
	Category     string // 精确匹配 AuditCategory
	NodeID       string // 精确匹配 NodeID
	Status       string // 精确匹配 AuditStatus
	Q            string // 模糊搜索（大小写不敏感子串）
	Actor        string // 精确匹配 Actor（用户名）
	CredentialID string // 精确匹配 CredentialID（PAT id）
	SinceTS      int64  // timestamp_unix >= 该值（0 表示不限下界）
	UntilTS      int64  // timestamp_unix <= 该值（0 表示不限上界）
	Limit        int    // 默认 100，clamp 1..500
	Offset       int    // >=0，超出总数返回空 events 但 total 正确
}

// AuditListResponse 审计查询响应（HTTP wire 类型）。
type AuditListResponse struct {
	Events []AuditEvent `json:"events"`
	Total  int          `json:"total"`
}

// auditValidCategory 校验分类是否受支持。
func auditValidCategory(c AuditCategory) bool {
	switch c {
	case AuditCategoryService, AuditCategorySources, AuditCategoryAIEndpoints,
		AuditCategoryWebservices, AuditCategoryAlerts, AuditCategoryBMCPower,
		AuditCategoryNodeMeta, AuditCategoryTokens, AuditCategoryNetProbe,
		AuditCategoryRuntime, AuditCategoryOperations:
		return true
	}
	return false
}

// auditValidStatus 校验状态是否为 success/failed 之一。
func auditValidStatus(s AuditStatus) bool {
	return s == AuditStatusSuccess || s == AuditStatusFailed
}
