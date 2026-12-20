package master

// jobs_auth.go — 任务中心授权与身份检查（规格 3.8）。
//
// 角色矩阵：service_control / hardware_snapshot / ai_snapshot 最低 operator；
// package_check 最低 admin；viewer 一律拒绝。
// 受限 PAT：service_control 与 package_check 拒绝；hardware_snapshot 需
// inspections.run+nodes.read+topology.read+metrics.read；ai_snapshot 需
// inspections.run+ai.read+nodes.read。
//
// 可见性权威策略（P0-01）：owner-only + 管理员监督。列表/详情/单节点输出/
// 取消/导出的全部入口共用 jobsResolveAccess，裁决显式绑定四要素——发起者
// （Actor）、认证方式（AuthMethod）、凭据身份（CredentialID）与管理员监督：
//   - 管理员监督仅限 Cookie 会话与无限制令牌（Policy == nil）：全部可见、可取消；
//   - 受限令牌（Policy != nil）一律 owner-only（即使角色为 admin），与已发布
//     文档「受限令牌仅本人任务」一致；
//   - PAT 创建的任务：仅同一凭据 ID 且落盘发起者与令牌创建者一致时可见/可取消；
//   - Cookie 创建的任务：仅同一账号可见/可取消。
//
// 执行期集中复核（P0-02）：jobsRevalidateCredential 在任务启动与每次节点派发前
// 复核完整当前授权契约——凭据存续/过期/撤销、令牌角色仍满足类型最低要求、受限
// 令牌实时权限集仍覆盖、Cookie 账号存续且角色未降级；jobsRevalidateTarget 复核
// 节点存在、仍在目标分组的实时成员、受限令牌实时作用域（无实时令牌时回退创建时
// 快照）仍覆盖节点。任务启动与每次派发前都执行；新加入分组的成员绝不追加进
// 既有任务（目标列表创建时固化）。

import (
	"errors"
	"fmt"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
)

var jobsHardwarePATPerms = []string{PermInspectionsRun, PermNodesRead, PermTopologyRead, PermMetricsRead}
var jobsAIPATPerms = []string{PermInspectionsRun, PermAIRead, PermNodesRead}

// jobsAccessLevel 是任务可见性权威策略的裁决结果。
type jobsAccessLevel int

const (
	jobsAccessNone  jobsAccessLevel = iota // 不可见（列表剔除、详情/节点/取消/导出 403）
	jobsAccessOwner                        // 提交者本人：可见 + 可取消
	jobsAccessAdmin                        // 管理员监督：可见 + 可取消
)

// jobsTypeMinRole 返回任务类型要求的最低控制台角色。
func jobsTypeMinRole(jobType string) consoleRole {
	if jobType == JobPackageCheck {
		return roleAdmin
	}
	return roleOperator
}

// jobsPATDenied 判断受限令牌是否被禁止创建该类型任务。
func jobsPATDenied(jobType string) bool {
	return jobType == JobServiceControl || jobType == JobPackageCheck
}

// jobsPATRequiredPerms 返回该类型任务要求的受限令牌权限全集。
func jobsPATRequiredPerms(jobType string) []string {
	switch jobType {
	case JobHardwareSnapshot:
		return jobsHardwarePATPerms
	case JobAISnapshot:
		return jobsAIPATPerms
	}
	return nil
}

// jobsAuthDeny 创建任务时的集中授权判定：角色 RBAC ∩ PAT 策略。
func jobsAuthDeny(role consoleRole, jobType string, scope tokenPolicyScope, cred *apiToken) (bool, string) {
	minRole := jobsTypeMinRole(jobType)
	if !roleAllows(role, minRole) {
		return true, fmt.Sprintf("当前角色无权创建 %s 任务（最低 %s）", jobType, minRole)
	}
	if cred == nil || cred.Policy == nil {
		return false, ""
	}
	if jobsPATDenied(jobType) {
		return true, "令牌权限策略未开放该任务类型"
	}
	for _, perm := range jobsPATRequiredPerms(jobType) {
		if !cred.Policy.allowsPermission(perm) {
			return true, "令牌权限策略不包含该任务所需权限 " + perm
		}
	}
	return false, ""
}

// jobsResolveAccess 是唯一的任务归属裁决（规格 3.8：owner 自查 + 管理员监督）。
// 取消权限与查看权限同源：可见即可取消（提交者本人或管理员）。
// PAT 归属显式校验落盘发起者与令牌创建者一致（P0-01）：同账号的不同凭据、
// 凭据 ID 相同但发起者不符的伪造元数据均判不可见。
// 管理员监督语义（P0-01，与已发布文档一致）：仅 Cookie 会话与无限制令牌
// （Policy == nil）享有跨主体监督；受限令牌（Policy != nil）一律 owner-only，
// 即使角色为 admin。
func jobsResolveAccess(auth jobAuthMeta, user consoleUser, cred *apiToken) jobsAccessLevel {
	if cred == nil {
		// Cookie 会话：管理员监督 + 发起者本人。
		if user.Role == roleAdmin {
			return jobsAccessAdmin
		}
		if auth.AuthMethod == "cookie" && auth.Actor != "" && auth.Actor == user.Username {
			// P0-01：Cookie 归属绑定稳定账号生成身份——账号删除后重建的同名
			// 账号（新 AccountID）绝不继承历史任务；任务有 AccountID 而账号记录
			// 缺失时 fail-closed：绝不回退用户名匹配（防止同名顶替他人账号的
			// 授权可见性）。
			if auth.AccountID != "" {
				if user.AccountID == "" || user.AccountID != auth.AccountID {
					return jobsAccessNone
				}
				return jobsAccessOwner
			}
			// P0-01（R6）：升级前历史任务无 AccountID——账号连续性无法独立建立，
			// 保守 fail-closed：非管理员绝不按用户名回退取得归属，仅管理员监督
			// 适用（上方 admin 分支）。
			return jobsAccessNone
		}
		return jobsAccessNone
	}
	// PAT：无限制令牌的管理员保留监督；受限令牌仅本人任务。
	if cred.Policy == nil && user.Role == roleAdmin {
		return jobsAccessAdmin
	}
	if auth.AuthMethod == "pat" && auth.CredentialID != "" && auth.CredentialID == cred.ID &&
		auth.Actor != "" && auth.Actor == cred.CreatedBy {
		return jobsAccessOwner
	}
	return jobsAccessNone
}

// jobsAuthRev 返回当前授权状态单调修订计数（P0-02/R10）：派发终界一致授权
// 决策用它线性化凭据观测——值相等的两次观测之间绝无账号/角色/密码/令牌变更。
func (s *Server) jobsAuthRev() uint64 {
	if s.cfg.ConsoleAuth == nil {
		return 0
	}
	return s.cfg.ConsoleAuth.AuthRev()
}

// jobsRevalidateCredential 在任务启动与每次节点派发前复核完整当前授权契约
// （P0-02）：PAT 未过期未撤销、令牌角色仍满足任务类型最低要求、受限令牌实时
// 权限集仍覆盖该类型；Cookie 账号仍存在且角色未降级。返回存活令牌记录
// （Cookie 路径为 nil）供目标复核复用实时作用域。
func (s *Server) jobsRevalidateCredential(auth jobAuthMeta, jobType string) (*apiToken, error) {
	if auth.CredentialID != "" {
		if s.cfg.ConsoleAuth == nil {
			return nil, nil
		}
		tok := s.cfg.ConsoleAuth.tokenByID(auth.CredentialID)
		if tok == nil {
			return nil, errors.New("创建任务的令牌已过期或被撤销")
		}
		if !roleAllows(tok.Role, jobsTypeMinRole(jobType)) {
			return nil, fmt.Errorf("创建任务的令牌角色已变更（最低 %s）", jobsTypeMinRole(jobType))
		}
		if tok.Policy != nil {
			if jobsPATDenied(jobType) {
				return nil, errors.New("令牌权限策略未开放该任务类型")
			}
			for _, perm := range jobsPATRequiredPerms(jobType) {
				if !tok.Policy.allowsPermission(perm) {
					return nil, errors.New("令牌权限策略已变更，不再包含该任务所需权限 " + perm)
				}
			}
		}
		return tok, nil
	}
	if s.cfg.ConsoleAuth == nil {
		return nil, nil
	}
	// P0-02：角色与账号生成身份在单一临界区内读取——分次锁获取会拼出
	// 「旧角色 + 新账号」的混合快照（两次读取之间的降级/删除重建）。
	role, accountID, ok := s.cfg.ConsoleAuth.userRoleAndAccountID(auth.Actor)
	if !ok {
		return nil, errors.New("创建任务的账号已不存在")
	}
	// P0-01：账号删除重建后同名新账号绝不继承历史任务的执行授权。
	if auth.AuthMethod == "cookie" && auth.AccountID == "" {
		// 升级前历史 Cookie 任务：账号生成身份缺失，连续性无法独立建立，
		// fail-closed 拒绝执行授权（与归属裁决同一契约）。
		return nil, errors.New("历史任务缺少账号生成身份，账号连续性无法建立")
	}
	if auth.AccountID != "" && accountID != auth.AccountID {
		return nil, errors.New("创建任务的账号已不存在或已被删除重建")
	}
	if !roleAllows(role, jobsTypeMinRole(jobType)) {
		return nil, errors.New("创建任务的账号角色已变更")
	}
	return nil, nil
}

// jobsRevalidateTarget 在每次节点派发前复核目标资格（规格 3.8）：
// 节点仍存在、仍在任务分组的实时成员、受限令牌作用域仍覆盖该节点。
// tok 为 jobsRevalidateCredential 返回的存活令牌（可能为 nil）：受限时优先用
// 实时策略判定作用域，无实时策略时回退创建时快照。node/nodeOK 是派发终界
// 已解析的节点记录（P0-02：终界复核不再重复阻塞的 GetNode 查找）。
// requireOnline 强制在线资格（R11-P1-01）：AI 采集回调路径置真——节点在
// 阻塞窗口内离线（心跳收割/恢复 ABA）时绝不放行；主派发路径与准入复核置假，
// 离线分类保持既有 offline 错误码（分组/作用域复核先行，离线由显式 offline
// 判定兜底）。
func (s *Server) jobsRevalidateTarget(auth jobAuthMeta, job BatchJob, target JobNodeResult, node NodeRecord, nodeOK bool, tok *apiToken, requireOnline bool) error {
	if !nodeOK {
		return fmt.Errorf("目标节点已不存在")
	}
	if requireOnline && node.Status != graph.StatusOnline {
		return fmt.Errorf("目标节点不在线")
	}
	if strings.TrimSpace(node.Meta.Group) != strings.TrimSpace(job.Group) {
		return fmt.Errorf("节点已离开目标分组 %s", job.Group)
	}
	if auth.Restricted {
		scopeNodeIDs := auth.ScopeNodeIDs
		scopeGroups := auth.ScopeGroups
		if tok != nil && tok.Policy != nil {
			scopeNodeIDs = tok.Policy.NodeIDs
			scopeGroups = tok.Policy.Groups
		}
		if !jobsScopeCoversNode(node, scopeNodeIDs, scopeGroups) {
			return fmt.Errorf("节点已不在令牌作用域内")
		}
	}
	return nil
}

// jobsScopeCoversNode 判断令牌作用域是否覆盖节点。
func jobsScopeCoversNode(node NodeRecord, scopeNodeIDs, scopeGroups []string) bool {
	for _, id := range scopeNodeIDs {
		if id == node.ID {
			return true
		}
	}
	group := strings.TrimSpace(node.Meta.Group)
	for _, g := range scopeGroups {
		if g == group {
			return true
		}
	}
	return false
}

// jobsFilterResultsByScope 按当前 PAT 作用域重过滤节点结果并重算进度。
func jobsFilterResultsByScope(job *BatchJob, scope tokenPolicyScope, s *Server) {
	if !scope.active() {
		return
	}
	kept := make([]JobNodeResult, 0, len(job.Results))
	for _, res := range job.Results {
		if scopeNodeAllowed(s, res.NodeID, scope) {
			kept = append(kept, res)
		}
	}
	job.Results = kept
	recomputeJobProgress(job)
}

// jobsAuthFromRequest 构造任务落盘的私有授权元数据（绝不存 bearer 秘密/会话 Cookie）。
func jobsAuthFromRequest(user consoleUser, cred *apiToken, scope tokenPolicyScope) jobAuthMeta {
	meta := jobAuthMeta{Actor: user.Username, AccountID: user.AccountID, Role: string(user.Role)}
	if cred != nil {
		meta.AuthMethod = "pat"
		meta.CredentialID = cred.ID
		meta.Restricted = cred.Policy != nil
		if cred.Policy != nil {
			meta.ScopeGroups = append([]string(nil), cred.Policy.Groups...)
			meta.ScopeNodeIDs = append([]string(nil), cred.Policy.NodeIDs...)
		}
	} else {
		meta.AuthMethod = "cookie"
	}
	return meta
}

// jobsGroupAllowed 判断受限令牌是否覆盖分组（与巡检同语义）。
func jobsGroupAllowed(scope tokenPolicyScope, group string) bool {
	if !scope.active() {
		return true
	}
	return scope.allowGroup(strings.TrimSpace(group))
}
