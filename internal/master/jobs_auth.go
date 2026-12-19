package master

// jobs_auth.go — 任务中心授权与身份检查（规格 3.8）。
//
// 角色矩阵：service_control / hardware_snapshot / ai_snapshot 最低 operator；
// package_check 最低 admin；viewer 一律拒绝。
// 受限 PAT：service_control 与 package_check 拒绝；hardware_snapshot 需
// inspections.run+nodes.read+topology.read+metrics.read；ai_snapshot 需
// inspections.run+ai.read+nodes.read。
//
// 派发前复核：PAT 未过期未撤销、Cookie 用户仍存在且角色未变。
// 读可见性：管理员/无限制令牌看全部；受限 PAT 只看自己创建的任务，且结果
// 按当前作用域重新过滤、进度重算。取消：提交者本人或管理员。

import (
	"errors"
	"fmt"
	"strings"
)

var jobsHardwarePATPerms = []string{PermInspectionsRun, PermNodesRead, PermTopologyRead, PermMetricsRead}
var jobsAIPATPerms = []string{PermInspectionsRun, PermAIRead, PermNodesRead}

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

// jobsRevalidateAuth 在派发前复核任务归属凭据仍然有效（规格 3.8）。
func (s *Server) jobsRevalidateAuth(auth jobAuthMeta, jobType string) error {
	if auth.CredentialID != "" {
		if s.cfg.ConsoleAuth == nil || !s.cfg.ConsoleAuth.tokenByIDValid(auth.CredentialID) {
			return errors.New("创建任务的令牌已过期或被撤销")
		}
		return nil
	}
	if s.cfg.ConsoleAuth == nil {
		return nil
	}
	role, ok := s.cfg.ConsoleAuth.userRole(auth.Actor)
	if !ok {
		return errors.New("创建任务的账号已不存在")
	}
	if !roleAllows(role, jobsTypeMinRole(jobType)) {
		return errors.New("创建任务的账号角色已变更")
	}
	return nil
}

// jobsCanViewJob 判断请求者能否看到该任务（管理员/无限制令牌全部；受限 PAT 仅
// 凭据匹配的自己任务；Cookie 用户按账号匹配）。
func jobsCanViewJob(auth jobAuthMeta, user consoleUser, cred *apiToken) bool {
	if cred == nil || cred.Policy == nil || user.Role == roleAdmin {
		return true
	}
	if auth.AuthMethod == "pat" {
		return auth.CredentialID == cred.ID
	}
	return auth.Actor == user.Username
}

// jobsCanCancelJob 取消权限：提交者本人（PAT 按凭据、Cookie 按账号）或管理员。
func jobsCanCancelJob(auth jobAuthMeta, user consoleUser, cred *apiToken) bool {
	if user.Role == roleAdmin {
		return true
	}
	if cred != nil {
		return auth.AuthMethod == "pat" && auth.CredentialID == cred.ID
	}
	return auth.AuthMethod == "cookie" && auth.Actor == user.Username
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
	meta := jobAuthMeta{Actor: user.Username, Role: string(user.Role)}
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
