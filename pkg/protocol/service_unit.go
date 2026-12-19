package protocol

// service_unit.go — 服务单元规范化契约（P1-10）：Master 调度锁键与 Agent 平台
// 语义共享同一规范化入口。
//
// 平台语义差异：Linux systemd 单元名大小写敏感且带 .service 后缀；Windows SCM
// 服务名大小写不敏感且无后缀（UI 追加的 .service 只是展示习惯）。锁键只允许
// 更严格（合并等价名），绝不更宽松：小写化 + 反复去掉 .service 后缀使
// "Nginx.Service"、"nginx.service"、"nginx"、"Acme.Service.service" 命中同一把锁。

import "strings"

const serviceUnitSuffix = ".service"

// NormalizeServiceUnit 返回服务单元的规范化身份：去首尾空白、小写化、反复去掉
// 末尾的 .service 后缀（大小写不敏感，直到稳定）。调用方（Master 锁键、
// 跨平台比较、Windows Agent SCM 身份）共享本契约：
// "Acme.Service" 与 "Acme.Service.service" 归一到同一身份 "acme"。
func NormalizeServiceUnit(unit string) string {
	u := strings.ToLower(strings.TrimSpace(unit))
	for strings.HasSuffix(u, serviceUnitSuffix) && len(u) > len(serviceUnitSuffix) {
		u = strings.TrimSuffix(u, serviceUnitSuffix)
	}
	return u
}

// NormalizeServiceUnitForOS 是平台感知入口：Windows（windows=true）SCM 名与
// Linux systemd 单元名共享同一规范化（Windows 无 .service 概念，后缀纯冗余；
// SCM 名大小写不敏感，小写化不影响 sc.exe 匹配）。Master 锁键与 Agent 实际
// 执行身份必须经由本函数派生，杜绝同一 SCM 服务因提交变体获取不同锁。
func NormalizeServiceUnitForOS(unit string, windows bool) string {
	return NormalizeServiceUnit(unit)
}
