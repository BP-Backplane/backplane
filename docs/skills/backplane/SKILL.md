---
name: backplane
description: Operate a Backplane cluster (master + bp-agent nodes) with the bpctl CLI: health/summary checks, node inspection, alerts, silences, remote commands, files, PAT tokens, BMC power with verification polling, AI regressions/history, audit. Use when asked to check, diagnose, or control Backplane nodes or the Backplane master.
---

# Backplane 操作技能（bpctl）

`bpctl` 是 Backplane 控制面 CLI：零第三方依赖，`--json` 模式仅向 stdout 输出紧凑 JSON（每命令一个文档），错误与进度走 stderr。适合 AI 编码代理直接驱动。

## 连接配置

```bash
export BPCTL_URL=http://<master-host>:8080   # Master HTTP 地址，默认 http://127.0.0.1:8080
export BPCTL_TOKEN=<token>                   # 可选；bpctl 以 Authorization: Bearer <token> 发送
```

所有命令均可用 `--url` / `--token` 覆盖。构建：`make build-bpctl`（产出 `bin/bpctl`）。

## 退出码约定（全部命令族）

| 码 | 含义 |
|---|---|
| 0 | 请求成功 / 操作完全验证通过 |
| 1 | HTTP、网络、解析或服务端执行错误 |
| 2 | CLI 参数无效（缺子命令、非法 flag、客户端校验失败） |
| 3 | 操作完成但结果未通过验证（BMC 终态未验证、`--fail-on` 命中） |
| 4 | 客户端等待超时（`bmc power --wait` 预算耗尽或 Ctrl+C 取消） |

巡检（inspect）保留其专属退出码语义（见下文）。

## 只读诊断（首选先跑这些）

```bash
bpctl --json health          # status / online_nodes / total_nodes / active_sessions
bpctl --json summary         # 集群容量：CPU 核数、内存、存储、网络吞吐
bpctl --json nodes list      # 全部节点：id、hostname、status、group、agent_version
bpctl --json nodes get <id>  # 单节点详情（PublicView）
bpctl --json nodes topo <id>         # 硬件拓扑（可选 ?history=24h）
bpctl --json nodes metrics <id> [--since-ts <unix>]   # 指标历史，since_ts 透传到 master
bpctl --json nodes dmesg <id>        # 内核日志（可选 --since-idx / --level error）
```

性能深度诊断（bpctl 无子命令，直接调 HTTP）：

```
GET /api/v1/nodes/{id}/perf-analysis[?refresh=1]
```

规则引擎 findings 含 `cpu/io/memory/network/web_service/ai` 类别；`ai` 类别为 AI 网关 5 分钟窗口错误率骤升 × 同节点加速卡显存（≥90%）/温度（≥85°C）时间关联（仅时间关联，非因果）。受限 PAT：需 `metrics.read`；`ai` findings 额外需 `ai.read`；告警事件佐证行需 `alerts.read`；过滤后重算 `overall_severity`。

## 巡检

```bash
bpctl --json inspect --group <group> [--check services,disks,kernel,raid,smart,network,firmware,pressure] [--fail-on warning|error|critical] [--strict] [--allow-partial] [--stream]
```

响应为 NDJSON 流：首行 `{"total":N}`，随后每节点一行 `nodeOperationResult`（`node_id`、`name`、`status`、`message`、`severity`、`findings`、可选 `health`）。bpctl 直接流式消费 HTTP 响应体：`--stream` 下每条通过校验的节点结果到达即写 stdout（含首行 total 信封），不等流结束；默认模式 `--json` 聚合为 `{"total":N,"results":[...]}`，且在退出码 3/4/1 时同样输出（stdout 始终保留机器可读 findings）。校验空流、缺失/负数 `total`、畸形行、重复 `node_id`、截断/中断流，均退出非零。离线节点 severity=offline。

opt-in 健康类别（默认 `services,disks,kernel` 不变）：`raid`（拓扑 RAID 阵列）、`smart`（disk_smart SMART 实采，与 `disks` 同选时只执行一次）、`network`（拓扑 NIC 链路状态）、`firmware`（BIOS/BMC/GPU 驱动版本与基线漂移）、`pressure`（perf 诊断缓存 PSI，需先跑过 perf 诊断/Webservices 指标采集）。复用 Master 已有观测，每节点输出 `health[]` coverage：`healthy` / `degraded` / `unavailable`（观测源缺失或节点离线）/ `unsupported`（节点无该能力）。degraded/unavailable 产生 warning finding 并将节点 severity 抬至 warning。

退出码优先级（首个命中者生效，阶段 1 严格先于阶段 4，零例外）：`2` CLI 参数无效 → `1` 传输/契约失败 → `4` `--strict` 下存在离线/不可用节点（仅当 `--allow-partial` 放行阶段 1 后）→ `3` `--fail-on` 严重度策略命中 → `0` 全部干净。

## 任务中心

分组批量异步任务（持久化，Master 重启后运行中任务标 `interrupted`，不自动重放；变更类任务失败绝不自动重放，重跑需显式新建）：

```bash
# 创建 → 202 {"job":{...}}（type: service_control|hardware_snapshot|ai_snapshot|package_check）
curl -X POST /api/v1/jobs -d '{"type":"service_control","group":"<分组>","params":{"unit":"vllm.service","operation":"restart"},"confirm":true,"concurrency":6,"timeout_sec":60}'
# stop/restart 必须显式 confirm=true；concurrency 1-16（默认 6）；timeout_sec 5-300（默认 60）
# 可选 Idempotency-Key 头：同键同体重试返回既有任务，同键不同体 409

curl /api/v1/jobs                      # {"jobs":[...],"count":N} 任务摘要列表（跨主体监督仅限 Cookie 管理员与无限制 admin PAT；受限 PAT 一律 owner-only，仅见同凭据任务）
curl /api/v1/jobs/<id>                 # 详情：progress{total,pending,running,succeeded,failed,completed} + 逐节点结果
curl /api/v1/jobs/<id>/nodes/<node_id> # 单节点输出（≤64KiB 含省略号标记，超出 truncated=true）
curl -X POST /api/v1/jobs/<id>/cancel  # → 202 {"job":{...}}（提交者本人，或 Cookie 管理员/无限制 admin PAT；pending 节点不再启动）
curl /api/v1/jobs/<id>/export?format=json|csv  # 导出（CSV 经公式前缀中和）
```

任务授权（与实现一致）：

- 创建：最低角色 service_control/hardware_snapshot/ai_snapshot=operator、package_check=admin（viewer 一律 403）。受限 PAT（policy 显式）拒绝 service_control 与 package_check；hardware_snapshot 需 `inspections.run`+`nodes.read`+`topology.read`+`metrics.read`；ai_snapshot 需 `inspections.run`+`ai.read`+`nodes.read`；分组/节点另受令牌 groups/node_ids 作用域约束（分组不覆盖 403，目标按作用域过滤）。
- 可见性/取消/导出：Cookie 会话管理员与无限制 admin PAT 跨主体可见全部任务；受限 admin PAT（即使 admin 角色）一律 owner-only，仅见同一凭据创建的任务；无限制 PAT 非管理员仅见同凭据任务；Cookie 非管理员仅见本账号任务。受限 PAT 的节点结果按令牌 node/group 实时作用域过滤。

节点状态：`pending/running/succeeded/failed/timed_out/offline/unsupported/cancelled/interrupted`；任务状态：`queued/running/succeeded/partial/failed/cancelling/cancelled/interrupted`。package_check 走 Agent `pkg_check_updates` 只读检查（apt/dnf/pacman/apk/zypper/brew；DNF 退出码 100=有更新；老 Agent/不支持平台 per-node `unsupported`）。保留策略：终态任务 30 天 / 500 条。

## 告警

```bash
bpctl --json alerts list [--status firing|resolved|acked]   # events + firing_count
bpctl --json alerts rules                                # 已配置告警规则 rules[]
bpctl --json alerts ack <event-id>                          # {ok:true, event:{...}}
```

### 维护静默（silence）

```bash
bpctl --json alerts silence list
bpctl --json alerts silence preview --name maintenance --reason "GPU driver upgrade" \
  --groups inference --starts-at 1760000000 --ends-at 1760003600
bpctl --json alerts silence create --name maintenance --reason "GPU driver upgrade" \
  --groups inference --rule-types ai_error_rate_high,ai_regression \
  --starts-at 1760000000 --ends-at 1760003600
bpctl --json alerts silence delete <silence-id>
```

- 时间参数接受 Unix 秒或 RFC3339，统一转为服务端 Unix 秒。
- 客户端先行镜像服务端校验（非法请求不发往服务器，退出 2）：`--name`/`--reason` 必填；`--node-ids`/`--groups`/`--rule-types` 至少一个；`starts_at > 0` 且 `ends_at > starts_at`。
- 维度 AND 匹配（未配置维度通配）。**先 `preview` 再 `create`**：preview 返回 `{ok,nodes,rule_types,events,counts}`，确认命中范围后再创建。
- 列表/预览/创建/删除的服务端信封原样返回：`{silences:[...]}`、`{ok,nodes,rule_types,events,counts}`、`{ok,silence}`、`{ok:true}`。
- 权限：list 需 viewer + `alerts.read`（受限 PAT）；preview/create/delete 需 operator，受限 PAT 一律 403。

每周重复（weekly）示例——按 `--recur-timezone` 时区本地日历展开（DST 安全），显式 `0` 的小时/分钟原样保留：

```bash
bpctl --json alerts silence create --name weekly-maint --reason "每周例行维护" \
  --groups inference --recur weekly --recur-weekday mon \
  --recur-hour 2 --recur-minute 30 --recur-timezone Asia/Shanghai \
  --starts-at 1760000000 --ends-at 1760003600
```

## PAT（个人访问令牌）管理

与 Agent 注册口令（`POST /api/v1/tokens`）是两套体系。PAT 管理端点要求 admin 角色，受限 PAT 一律 403。

```bash
bpctl --json tokens list
bpctl --json tokens create --name ai-monitor --role viewer --ttl-days 30 \
  --permissions nodes.read,ai.read --groups inference
bpctl --json tokens revoke <token-id>     # 204 → 归一化 {"ok":true,"id":"..."}
```

七项权限目录（冻结）：`nodes.read`、`topology.read`、`metrics.read`、`ai.read`、`alerts.read`、`alerts.ack`、`inspections.run`。

策略语义（关键区分）：

- **省略 policy（`--unrestricted`）= 角色 RBAC 内无限制**。无限制令牌必须显式 `--unrestricted`，与 `--permissions/--groups/--node-ids` 互斥。
- **显式 policy（任一策略 flag）= 受限**：三维度同时收窄。
- `permissions` 空列表 = 不授予任何受保护权限。
- `node_ids` 与 `groups` 命中为 **OR**（分组成员实时解析）；双维度均空 = 匹配 0 个节点。
- 上限：name ≤64 字节；ttl_days 0–3650（0=永不过期）；groups ≤64、node_ids ≤256；单项 ≤128 字节。

```bash
# 无限制 admin 令牌（显式）：
bpctl --json tokens create --name ci-admin --role admin --ttl-days 365 --unrestricted
# 只读节点+AI 的受限令牌：
bpctl --json tokens create --name ai-monitor --role viewer --permissions nodes.read,ai.read --node-ids n1
```

**secret 处理**：创建响应 `{token,secret}` 中的 `secret`（`bp_pat_...`）只在本次返回，Master 仅存哈希。用 `--json` 捕获完整输出并立即存入密钥管理（如 `bpctl --json tokens create ... | jq -r .secret`）；丢失只能 revoke 重建。secret 永不进日志/stderr。

## 远程指令（经 master 代理到节点 agent）

```bash
bpctl --json cmd schema                       # 可用动作清单（master 无 /api/v1/commands/schema 时回退本地静态清单，输出带 fallback:true）
bpctl --json cmd run <node-id> <action> [--param k=v ...] [--params-json '<json>']
# 示例：
bpctl --json cmd run <node-id> service_control --param unit=nginx --param operation=restart
bpctl --json cmd run <node-id> dmesg_logs --params-json '{"tail":200}'
bpctl --json cmd run <node-id> disk_smart
bpctl --json cmd run <node-id> net_probe --param host=1.1.1.1 --param port=443
```

`--params-json` 接收一个 JSON 对象，值保持原始 JSON 类型，与 `--param k=v` 合并（同名以 `--params-json` 为准）。畸形 JSON、非对象、尾随内容或空值发送前退出 2。`cmd run` 响应即使 HTTP 200，若 `ok:false` 也退出 1。

## 文件操作

```bash
bpctl --json files ls <node-id> /etc/nginx
bpctl --json files cat <node-id> /etc/nginx/nginx.conf
bpctl --json files mkdir <node-id> /opt/backplane/logs
```

分别映射 agent 的 `fs_list` / `fs_read` / `fs_mkdir` 指令。

## AI 服务、回归与历史

```bash
bpctl --json ai overview      # AI 服务总览
bpctl --json ai endpoints     # 手工 AI 端点清单（脱敏）
bpctl --json ai node <id>     # 节点级 AI 服务详情（GET /api/v1/nodes/{id}/ai）
bpctl --json ai regressions --node-id n1 --service-id docker:vllm --window 1h --baseline previous
bpctl --json ai history --node-id n1 --service-id manual:gw1 --range 24h --step 300
```

- `ai regressions`：`--window 30m|1h|6h|24h|7d`（默认 1h）、`--baseline` 仅 `previous`。响应保留 `insufficient_data`、`message`、severity 与 coverage 字段。**insufficient_data 是信息性成功（退出 0）**，不产生伪结论；CI 可用 `--fail-on warn|critical` 在命中时退出 3。
- coverage 解读：`current_coverage_pct`/`baseline_coverage_pct` 低于阈值（<30% 或有效样本 <5）时只报 telemetry info，不作回归/健康结论；`gap` 点代表遥测缺口。
- `ai history`：`--range 30m|1h|6h|24h|7d|30d`、`--step` 正整数秒。响应回显服务端**生效的 `step_sec`**（Master 为限制最大 2016 点可能上调请求步长）；`points[]` 保留 gap 与可选指标字段。
- 权限：两者需 viewer + `ai.read`（受限 PAT），并按节点作用域过滤。

AI 客户端 IP 归因（bpctl 无子命令，直接调 HTTP）：

```
GET /api/v1/ai/ip-stats?node_id=&service_id=&ip=&source=proxy|gateway&window=30m|1h|24h|7d|all&group_by=ip|ip_source&limit=<=10000
```

`source=proxy` 为 Master 反向代理观察，`gateway` 为网关上报（按请求 ID+完成时间去重）。窗口默认 `all`（lifetime）；分钟桶保留 24h、小时桶保留 7d、去重指纹保留 24h。旧版 Agent 网关数据为近似高水位估算（行内 `approximate=true`），导入旧版持久化文件的窗口结果 `partial=true`。受限 PAT 需 `ai.read` 并按节点作用域过滤；合并计数为观察数。

## BMC 电源与验证

```bash
bpctl --json bmc list
bpctl --json bmc power --target-ip 10.0.0.50 --operation on
bpctl --json bmc power --target-ip 10.0.0.50 --operation cycle --confirm --wait --timeout 180s --interval 5s
bpctl --json bmc operation <operation-id>   # 中断后续查，不重发指令
```

- 目标 IP 经 `net/netip` 校验；operation 仅 `on/off/cycle`；`off/cycle` 必须 `--confirm`（客户端拦截，退出 2）。
- 默认使用 Master 已存凭据；显式凭据用 `--username` + `--password-stdin`（密码走 stdin，不进命令行）。
- POST `/api/v1/bmc/power` **恰好一次**；409 = 同目标已有验证中操作（退出 1）；失败派发响应中的 `operation_id` 保留在错误信息里，用 `bmc operation <id>` 续查。
- `--wait` 轮询 `GET /api/v1/bmc/operations/{id}` 直至终态；单次轮询请求超时被剩余 `--timeout` 预算截断（总等待不超预算）；Ctrl+C/截止取消退出 4 并输出最后已知状态；瞬时 GET 失败（网络错误、408/429/5xx）仅在预算内重试，其余 4xx 及 401/403/404 立即停止（退出 1）。

验证状态机：

| verification_status | agent_recovery（仅 cycle） | 结果 |
|---|---|---|
| requested / dispatched / verifying | 任意 | 继续轮询 |
| verified（on/off） | N/A | 成功，退出 0 |
| verified（cycle） | waiting | 继续轮询 |
| verified（cycle） | recovered | 成功，退出 0 |
| verified（cycle） | unavailable | 终态部分验证，退出 3 |
| verified（cycle） | 缺失（旧服务器） | 退出 0，仅报告物理验证，不声称 Agent 恢复 |
| verified（cycle） | 未知值 | 协议错误，退出 1 |
| waiting_agent / timed_out / indeterminate | 任意 | 终态未验证，退出 3 |
| dispatch_status=failed | 任意 | 退出 1 |
| 未知状态 | 任意 | 协议错误，退出 1 |

**禁止自动重复派发模糊的电源操作**：`--wait` 中断、超时（退出 4）或终态未验证（退出 3）时，先用 `bpctl --json bmc operation <operation-id>` 查真实状态再决策；绝不未确认就再次 `bmc power`。客户端超时绝不转化为新的电源指令。

权限：bmc power / operation 需 admin，受限 PAT 一律 403。

## 审计、版本

```bash
bpctl --json audit list [--node-id <id>] [--category <cat>] [--status success|failed] [--limit 50] [--offset 0] [--q <kw>]
bpctl --json versions inventory          # 固件/驱动版本清单 observations[]
bpctl --json versions drift [--group <g>] # 版本基线漂移统计（matched/mismatched/unknown/unconfigured）
```

## 错误处理约定

- 非 2xx：stderr 输出 `error: <服务端错误> (HTTP <code>)`，退出码 1。
- 401/403：检查 `BPCTL_TOKEN` 与 Master 控制台会话/角色；受限 PAT 还需对应权限（见 OpenAPI `x-pat-permissions`）；404 节点/资源不存在。
- `--json` 模式 stdout 只有 JSON（含末尾换行）；管道消费时直接 `json.loads` 即可。轮询类命令（`bmc power --wait`）期间 stdout 保持静默，仅最终输出一个文档。

## 典型工作流

1. `health` → 若 online<total，`nodes list` 找出离线节点。
2. `alerts list --status firing` → 对 critical 事件 `alerts ack` 前先用 `nodes get` / `nodes topo` / `dmesg` 定位根因。
3. 维护前 `alerts silence preview` 确认范围 → `alerts silence create`。
4. 需要修复时 `cmd run` 执行动作；写动作会进审计（`audit list` 可查）。
5. BMC 重启：`bmc power --operation cycle --confirm --wait`，按状态机判读；中断用 `bmc operation <id>` 续查。
6. 变更后复跑 `health` / `summary` / `ai regressions --fail-on warn` 验证。