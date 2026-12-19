package main

// tokens.go — bpctl tokens：个人访问令牌（PAT）管理。
//
//	tokens list            GET    /api/v1/auth/tokens
//	tokens create          POST   /api/v1/auth/tokens
//	tokens revoke <id>     DELETE /api/v1/auth/tokens/{id}
//
// 与 POST /api/v1/tokens（Agent 注册口令）是两套体系。PAT 管理端点要求
// admin 角色且对受限令牌（policy != nil）一律 403。
//
// 策略语义（与 Master token_policy.go 冻结一致）：
//   - 不携带 policy（--unrestricted）：角色 RBAC 内无限制；
//   - 显式 policy：三维度同时收窄，空集合即该维度全部拒绝；
//   - permissions 为空 = 不授予任何受保护权限；
//   - node_ids 与 groups 均空 = 匹配 0 个节点；命中关系为 OR（分组成员实时解析）。

import (
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// tokenCLIPermissionCatalog 与 Master tokenPermissionCatalog 同步（7 项冻结目录）。
var tokenCLIPermissionCatalog = []string{
	"nodes.read", "topology.read", "metrics.read", "ai.read",
	"alerts.read", "alerts.ack", "inspections.run",
}

const (
	tokenCLINameMaxBytes  = 64
	tokenCLITTLMaxDays    = 3650
	tokenCLIGroupsMax     = 64
	tokenCLINodeIDsMax    = 256
	tokenCLIPolicyEntryMB = 128
)

func (c *cli) cmdTokens(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: tokens 需要子命令 (list/create/revoke)\n")
		return 2
	}
	switch sub {
	case "list":
		return c.cmdTokensList(pos)
	case "create":
		return c.cmdTokensCreate(pos)
	case "revoke":
		return c.cmdTokensRevoke(pos)
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 tokens 子命令 %q\n", sub)
		return 2
	}
}

func (c *cli) cmdTokensList(pos []string) int {
	fs := flag.NewFlagSet("tokens list", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	if err := fs.Parse(pos); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: tokens list 不接受位置参数 %v\n", fs.Args())
		return 2
	}
	var out struct {
		Tokens []map[string]any `json:"tokens"`
	}
	if c.getJSON("/api/v1/auth/tokens", &out) != 0 {
		return 1
	}
	if out.Tokens == nil {
		out.Tokens = []map[string]any{}
	}
	return c.emit(out)
}

// splitCSVList 把逗号分隔列表拆成 trim 后非空项。
func splitCSVList(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func (c *cli) cmdTokensCreate(pos []string) int {
	fs := flag.NewFlagSet("tokens create", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	name := fs.String("name", "", "令牌名称（必填，≤64 字节）")
	role := fs.String("role", "viewer", "角色: viewer|operator|admin")
	ttlDays := fs.Int("ttl-days", 0, "有效期天数 0-3650（0 = 永不过期）")
	permissions := fs.String("permissions", "", "逗号分隔权限（nodes.read,topology.read,metrics.read,ai.read,alerts.read,alerts.ack,inspections.run）")
	groups := fs.String("groups", "", "逗号分隔分组")
	nodeIDs := fs.String("node-ids", "", "逗号分隔节点 ID")
	unrestricted := fs.Bool("unrestricted", false, "签发无限制令牌（角色 RBAC 全能力；须显式指定）")
	if err := fs.Parse(pos); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(c.stderr, "error: tokens create 不接受位置参数 %v\n", fs.Args())
		return 2
	}

	nameVal := strings.TrimSpace(*name)
	if nameVal == "" || len(nameVal) > tokenCLINameMaxBytes {
		_, _ = fmt.Fprintf(c.stderr, "error: --name 必填且长度 1-%d 字节\n", tokenCLINameMaxBytes)
		return 2
	}
	switch *role {
	case "viewer", "operator", "admin":
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: --role 必须为 viewer|operator|admin（当前 %q）\n", *role)
		return 2
	}
	if *ttlDays < 0 || *ttlDays > tokenCLITTLMaxDays {
		_, _ = fmt.Fprintf(c.stderr, "error: --ttl-days 须为 0-%d\n", tokenCLITTLMaxDays)
		return 2
	}

	perms := splitCSVList(*permissions)
	grpList := splitCSVList(*groups)
	nodeList := splitCSVList(*nodeIDs)
	for _, p := range perms {
		known := false
		for _, cat := range tokenCLIPermissionCatalog {
			if p == cat {
				known = true
				break
			}
		}
		if !known {
			_, _ = fmt.Fprintf(c.stderr, "error: 未知权限 %q（合法目录: %s）\n", p, strings.Join(tokenCLIPermissionCatalog, ","))
			return 2
		}
	}
	if len(grpList) > tokenCLIGroupsMax {
		_, _ = fmt.Fprintf(c.stderr, "error: --groups 最多 %d 项\n", tokenCLIGroupsMax)
		return 2
	}
	if len(nodeList) > tokenCLINodeIDsMax {
		_, _ = fmt.Fprintf(c.stderr, "error: --node-ids 最多 %d 项\n", tokenCLINodeIDsMax)
		return 2
	}
	for _, list := range [][]string{perms, grpList, nodeList} {
		for _, v := range list {
			if len(v) > tokenCLIPolicyEntryMB {
				_, _ = fmt.Fprintf(c.stderr, "error: 策略单项超过 %d 字节: %q\n", tokenCLIPolicyEntryMB, v)
				return 2
			}
		}
	}

	// 无限制令牌必须显式 --unrestricted；与策略 flag 互斥。
	// （此工具链的 flag.Flag 无 Changed 字段，以非空值判定显式提供。）
	hasPolicyFlags := len(perms) > 0 || len(grpList) > 0 || len(nodeList) > 0
	if *unrestricted && hasPolicyFlags {
		_, _ = fmt.Fprintf(c.stderr, "error: --unrestricted 与 --permissions/--groups/--node-ids 互斥\n")
		return 2
	}
	if !*unrestricted && !hasPolicyFlags {
		_, _ = fmt.Fprintf(c.stderr, "error: 必须指定 --permissions/--groups/--node-ids 之一（显式受限策略），或 --unrestricted（无限制）\n")
		return 2
	}

	body := map[string]any{"name": nameVal, "role": *role, "ttl_days": *ttlDays}
	if !*unrestricted {
		// 显式受限策略：三维度全部序列化（空数组 = 该维度全部拒绝），
		// 与「省略 policy = 无限制」形成关键区分。
		body["policy"] = map[string]any{
			"permissions": nonNilStrings(perms),
			"groups":      nonNilStrings(grpList),
			"node_ids":    nonNilStrings(nodeList),
		}
	}
	var out struct {
		Token  map[string]any `json:"token"`
		Secret string         `json:"secret"`
	}
	if c.postJSON("/api/v1/auth/tokens", body, &out) != 0 {
		return 1
	}
	if c.emit(map[string]any{"token": out.Token, "secret": out.Secret}) != 0 {
		return 1
	}
	if !c.jsonOut {
		_, _ = fmt.Fprintln(c.stdout, "secret 仅本次显示，未保存则不可恢复；请用 --json 捕获完整输出。")
	}
	return 0
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func (c *cli) cmdTokensRevoke(pos []string) int {
	fs := flag.NewFlagSet("tokens revoke", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	if err := fs.Parse(pos); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintf(c.stderr, "error: tokens revoke 需要令牌 ID（用法: tokens revoke <id>）\n")
		return 2
	}
	id := fs.Args()[0]
	data, status, err := c.doRequest(http.MethodDelete, "/api/v1/auth/tokens/"+url.PathEscape(id), nil)
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}
	// 撤销成功返回 204 空响应：直接归一化为 {"ok":true,"id":...}，不尝试解码空 body。
	if status == http.StatusNoContent || (status >= 200 && status < 300) {
		return c.emit(map[string]any{"ok": true, "id": id})
	}
	return c.failExit(status, data)
}
