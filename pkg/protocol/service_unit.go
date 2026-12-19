package protocol

// service_unit.go — 服务单元规范化契约（P1-10）：Master 调度锁键与 Agent 平台
// 语义共享同一规范化入口。
//
// 平台语义差异：Linux systemd 单元名大小写敏感且带 .service 后缀；Windows SCM
// 服务名大小写不敏感且无后缀。锁键只允许更严格（合并等价名），绝不更宽松：
// 去后缀 + 小写化使 "Nginx.Service"、"nginx.service"、"nginx" 命中同一把锁。

import "strings"

// NormalizeServiceUnit 返回服务单元的规范化身份：去首尾空白、小写化、去掉末尾
// 的 .service 后缀。调用方（Master 锁键、跨平台比较）共享本契约。
func NormalizeServiceUnit(unit string) string {
	u := strings.ToLower(strings.TrimSpace(unit))
	return strings.TrimSuffix(u, ".service")
}
