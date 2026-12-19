# Backplane 开发路线图（Roadmap）

> **当前基线版本**：`v0.2.2`  
> 本文档规划 Backplane 在**短期（1–4 周）**、**中期（1–3 个月）**与**长期（3–6+ 个月）**三个阶段的演进方向，用于指导后续分支开发与版本发布节奏。

---

## 0. 当前基线（`v0.2.2` 已落地能力）

- **跨平台控制面与探针**：Linux Master（`backplaned`）、Linux / Windows / macOS 探针（`bp-agent`）与零第三方依赖控制面 CLI（`bpctl`），基于 WebSocket + Yamux 反向隧道通信。
- **硬件数字孪生与拓扑**：Three.js PBR 3D 机箱蓝图（支持远端同步与离线种子）、2D PCB 视图、PCIe/NUMA 拓扑、全厂商卡间互联矩阵（HCCS / NVLink / MetaX / xGMI）、RAID/S.M.A.R.T. 硬盘健康、网络与外部设备发现、BMC/Redfish 管理与电源操作状态闭环验证。
- **AI 推理与训练监控**：支持 vLLM、SGLang、Ollama、llama.cpp、Xinference、ComfyUI、Triton 与 `vllm-pjh`（`vllm-ascend-deploy`），提供三层历史归档（30m / 24h / 30d）、确定性回归检测、2–6 节点横向对比、AI 反向代理与客户端 IP 归因。
- **运维、安全与自动化**：三角色 RBAC、Scoped PAT（`bp_pat_` + 权限/节点/分组作用域策略）、OpenAPI 3.1 + `/docs` + `/llms.txt` + `SKILL.md`、告警规则与维护静默窗口、持久化 Webhook Outbox + 邮件/企业微信通知、分组多维巡检、跨平台 Web 终端与文件管理、JSON 与 PostgreSQL/MySQL 存储及在线迁移。

---

## 1. 短期开发期（1–4 周 · `v0.2.3` – `v0.3.0`）

**核心目标**：打通现有观测、告警与 CLI 之间的“最后一公里”，让单点能力形成自动化闭环。

### S1 · AI 回归接入告警引擎 & `vllm-pjh` 深化
- **背景**：AI 性能回归（TTFT/TPOT/吞吐退化）当前仅支持主动查询；`vllm-pjh` 已采集 `requests_total`、`error_rate_pct` 与 `Gateway.RecentRequests`，但尚未进入长期历史与阈值告警。
- **规划工作**：
  - 将 AI 性能回归状态与网关错误率（`error_rate_pct`）接入 `alert_evaluator`，支持触发 Webhook / 邮件告警通知。
  - 前端 `AIServiceCard` 增强：支持从 `vllm-pjh` 网关监控区点击来源 IP 直接联动 `ip-stats` 过滤视图；补充最近失败请求的 `error_code` 与耗时摘要展示。

### S2 · AI 客户端 IP 统计持久化与来源区分
- **背景**：Master 侧 `aiIPStats` 与 `vllm-pjh` 上报 `client_ips` 合并目前偏向内存快照，缺少来源标签与按时间窗口统计。
- **规划工作**：
  - 为 `AIIPStat` 增加来源标识（`proxy` / `gateway`），区分反向代理采集与网关 `/monitor/requests` 上报。
  - 补充轻量持久化与时间窗口统计，避免服务重启或网关内存队列滚动后历史 Top IP 丢失。

### S3 · 分组批量任务中心（Job Center）
- **背景**：分组巡检与批量 Agent 自更新目前偏单次请求生命周期，缺少统一的异步批量操作编排与结果留痕。
- **规划工作**：
  - 引入轻量持久化异步批处理任务中心（创建、分节点并发执行、超时与错误隔离、按节点查看输出、结果导出）。
  - 优先覆盖：分组服务 `start / stop / restart`、批量硬件/AI 健康快照采集、批量软件包更新检查。

### S4 · `bpctl` CLI 与 OpenAPI / `SKILL.md` 契约补全
- **背景**：近期新增的 Scoped PAT 策略、告警静默窗口、BMC 电源验证轮询与 AI 回归接口尚未全部接入 `bpctl`。
- **规划工作**：
  - 新增 `bpctl tokens`、`bpctl alerts silence`、`bpctl bmc power --wait`（轮询 `/api/v1/bmc/operations/{id}` 直至终态）、`bpctl ai regressions` / `bpctl ai history`。
  - 同步更新 `/api/v1/openapi.json` 与 `docs/skills/backplane/SKILL.md`，保持 CLI 与 AI Agent 技能文档一致。

### S5 · 观测细节与前端测试补齐
- 为 `AIServicesView` / `AIServiceCard` 补充 `vllm-pjh` 网关监控渲染的 Vitest 单元测试。
- 在诊断规则（`diagnose_rules.go`）中关联近期 AI 网关错误率骤升与本机 GPU/NPU 显存、温度告警，减少跨页面人工排查。

---

## 2. 中期开发期（1–3 个月 · `v0.4.x`）

**核心目标**：深化硬件数字孪生、系统配置漂移治理与控制面高可用能力。

### M1 · 3D 硬件蓝图与网络拓扑增强
- **蓝图库扩展**：持续补充更多 OEM 服务器、交换机与存储阵列机型蓝图及 `.glb` 精模资源。
- **状态叠加可视化**：在 Three.js 3D 机箱与 2D 互联矩阵上叠加实时热力与告警高亮（NPU/GPU 温度、HCCS/NVLink 链路降速或误码、故障盘位闪烁定位）。
- **网络发现深化**：增强基于 LLDP / SNMP 的交换机端口与主机物理网口精确连线映射。

### M2 · 控制面高可用与纯 SQL 存储演进
- **SQL 原生读写优化**：降低大集群下对 JSON 快照全量重写的依赖，优化指标历史、AI 历史、审计日志与告警事件的数据库读写吞吐。
- **Master 主备与备份恢复**：支持基于外置 PostgreSQL / MySQL 的高可用部署与只读副本，提供配置与凭据的一键导出/恢复工具。

### M3 · 环境与配置漂移检测（Drift Detection）
- 基于现有「固件与驱动版本基线」，扩展至集群级环境一致性基线：
  - 自动比对同分组节点的内核版本、关键 `sysctl` 参数、GPU/NPU 驱动及 CANN/CUDA 版本、关键 systemd unit 配置与软件源基线，标记漂移节点。

### M4 · 轻量 KVM / 串口控制台扩展
- 以独立可选扩展模块形式接入 **IPMI SOL（Serial-over-LAN）** 与轻量 Redfish / VNC 控制台代理，统一复用现有的 RBAC、Scoped PAT 拦截与审计日志体系。

---

## 3. 长期开发期（3–6+ 个月 · `v0.5.x` – `v1.0`）

**核心目标**：支撑数百至上千节点规模、企业级合规安全以及智能化故障自愈。

### L1 · 大规模集群分层汇聚与多机房中继（Relay / Federation）
- **跨网段 Relay**：引入轻量无状态中继服务（Relay），解决多机房、跨 VPC 或隔离内网环境下探针直连单一 Master 的网络与连接压力。
- **增量同步与压缩**：Agent 端支持心跳/拓扑差量上报与传输压缩，降低中心 Master 内存与 SQL 写入开销。

### L2 · 企业级认证与合规治理
- **外部身份集成**：支持 OIDC / OAuth2 / LDAP 登录及外部用户组到 Backplane 角色、节点作用域的映射。
- **高危操作双人复核**：对生产分组的批量 BMC 下电、服务停止、Agent 卸载与在线批量升级引入审批确认流。
- **审计外发与归档**：支持审计日志实时转发至 Syslog / Webhook / S3 兼容对象存储。

### L3 · AIOps 根因关联与 Runbook 自愈编排
- **跨层根因关联**：自动关联「底层硬件异常（MCE / PCIe AER / HCCS 降速 / SMART 坏道）→ 节点系统异常 → 上层 AI 推理退化（TTFT 飙升 / 错误率上升 / 进程 OOM）」。
- **可审计 Runbook**：支持管理员配置标准处置剧本（例如推理错误率持续异常或加速卡掉卡时，自动添加维护静默标记、发送通知并生成摘流或重启建议）。

### L4 · 插件化采集生态
- 为 `bp-agent` 与 Master 提供受控的声明式扩展接口（自定义采集脚本 / 本地 HTTP Exporter 适配 / 自定义告警动作回调），无需修改核心源码即可接入机房动环、专用加速卡或内部 CMDB。

---

## 4. 建议推进节奏

| 阶段 | 目标版本 | 优先级与焦点 |
| --- | --- | --- |
| **近期第 1 批** | `v0.2.3` | **S1 + S2 + S5**（打通 AI 告警闭环与 `vllm-pjh` 深化） |
| **近期第 2 批** | `v0.3.0` | **S3 + S4**（补齐批量任务中心与 `bpctl` 全能力对齐） |
| **中期演进** | `v0.4.x` | **M2 → M3 → M1 / M4**（夯实 SQL/高可用与漂移基线，再扩展 3D 状态叠加与 KVM） |
| **长期演进** | `v0.5.x–v1.0` | **L1 → L2 → L3 / L4**（按集群规模与合规需求逐步落地中继、SSO 与自愈编排） |
