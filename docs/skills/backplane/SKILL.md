---
name: backplane
description: Operate a Backplane cluster (master + bp-agent nodes) with the bpctl CLI: health/summary checks, node inspection, alerts, remote commands, files, BMC, audit. Use when asked to check, diagnose, or control Backplane nodes or the Backplane master.
---

# Backplane 操作技能（bpctl）

`bpctl` 是 Backplane 控制面 CLI：零第三方依赖，`--json` 模式仅向 stdout 输出紧凑 JSON，错误走 stderr 且非零退出码。适合 AI 编码代理直接驱动。

## 连接配置

```bash
export BPCTL_URL=http://<master-host>:8080   # Master HTTP 地址，默认 http://127.0.0.1:8080
export BPCTL_TOKEN=<token>                   # 可选；bpctl 以 Authorization: Bearer <token> 发送
```

所有命令均可用 `--url` / `--token` 覆盖。构建：`make build-bpctl`（产出 `bin/bpctl`）。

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

## 巡检

```bash
bpctl --json inspect --group <group> [--check services,disks,kernel,raid,smart,network,firmware,pressure] [--fail-on warning|error|critical] [--strict] [--allow-partial] [--stream]
```

响应为 NDJSON 流：首行 `{"total":N}`，随后每节点一行 `nodeOperationResult`（`node_id`、`name`、`status`、`message`、`severity`、`findings`、可选 `health`）。bpctl 直接流式消费 HTTP 响应体：`--stream` 下每条通过校验的节点结果到达即写 stdout（含首行 total 信封），不等流结束；默认模式 `--json` 聚合为 `{"total":N,"results":[...]}`，且在退出码 3/4/1 时同样输出（stdout 始终保留机器可读 findings）。校验空流、缺失/负数 `total`、畸形行、重复 `node_id`、截断/中断流，均退出非零。离线节点 severity=offline。

opt-in 健康类别（默认 `services,disks,kernel` 不变）：`raid`（拓扑 RAID 阵列）、`smart`（disk_smart SMART 实采，与 `disks` 同选时只执行一次）、`network`（拓扑 NIC 链路状态）、`firmware`（BIOS/BMC/GPU 驱动版本与基线漂移）、`pressure`（perf 诊断缓存 PSI，需先跑过 perf 诊断/Webservices 指标采集）。复用 Master 已有观测，每节点输出 `health[]` coverage：`healthy` / `degraded` / `unavailable`（观测源缺失或节点离线）/ `unsupported`（节点无该能力）。degraded/unavailable 产生 warning finding 并将节点 severity 抬至 warning。

退出码优先级（首个命中者生效，阶段 1 严格先于阶段 4，零例外）：`2` CLI 参数无效（缺 --group、非法 flag/巡检项/fail-on、未知 flag、空 `--params-json`、`--params-json` 尾随内容）→ `1` 传输/契约失败（非 2xx、空流、缺 total、畸形/重复行、截断流，及无 `--allow-partial` 时的节点执行失败/离线节点；截断流即使 `--strict` 也恒为 1）→ `4` `--strict` 下存在离线/不可用节点（仅当 `--allow-partial` 放行阶段 1 后）→ `3` `--fail-on` 严重度策略命中 → `0` 全部干净。

## 告警

```bash
bpctl --json alerts list [--status firing|resolved|acked]   # events + firing_count
bpctl --json alerts rules                                # 已配置告警规则 rules[]
bpctl --json alerts ack <event-id>                          # {ok:true, event:{...}}
```

## 远程指令（经 master 代理到节点 agent）

```bash
bpctl --json cmd schema                       # 可用动作清单（master 无 /api/v1/commands/schema 时回退本地静态清单，输出带 fallback:true）
bpctl --json cmd run <node-id> <action> [--param k=v ...] [--params-json '<json>']
# 示例：
bpctl --json cmd run <node-id> service_control --param unit=nginx --param operation=restart
bpctl --json cmd run <node-id> dmesg_logs --params-json '{"tail":200}'
bpctl --json cmd run <node-id> dmesg_logs
bpctl --json cmd run <node-id> disk_smart
bpctl --json cmd run <node-id> net_probe --param host=1.1.1.1 --param port=443
bpctl --json cmd run <node-id> bmc_power --param target_ip=10.0.0.50 --param operation=off --param confirm=true
```

`--params-json` 接收一个 JSON 对象，值保持原始 JSON 类型（数字/布尔/数组不强制转字符串），与 `--param k=v` 合并（同名以 `--params-json` 为准）。畸形 JSON、非对象 JSON、含尾随内容（含多余闭合符如 `{"a":1}}`）或空 `--params-json` 在发送前即退出码 2；未知 flag 与多余位置参数同样退出码 2。`cmd run` 响应即使 HTTP 200，若 `ok:false` 也退出码 1。

常用节点动作：`services_snapshot`、`service_control`、`service_logs`、`apt_update`、`pkg_update`、`dmesg_logs`、`dmesg_errors`、`runtime_list`、`runtime_logs`、`runtime_control`、`ai_services_list`、`ai_service_control`、`ai_service_logs`、`webservices_discover`、`webservices_metrics`、`perf_deep_snapshot`、`net_firewall_status`、`config_update`、`self_refresh`、`probe_redfish`、`probe_snmp`、`chassis_identify`、`disk_smart`、`bmc_power`。

## 文件操作

```bash
bpctl --json files ls <node-id> /etc/nginx
bpctl --json files cat <node-id> /etc/nginx/nginx.conf
bpctl --json files mkdir <node-id> /opt/backplane/logs
```

分别映射 agent 的 `fs_list` / `fs_read` / `fs_mkdir` 指令。

## AI 服务与 BMC、审计

```bash
bpctl --json ai overview      # AI 服务总览
bpctl --json ai endpoints     # 手工 AI 端点清单（脱敏）
bpctl --json ai node <id>     # 节点级 AI 服务详情（GET /api/v1/nodes/{id}/ai）
```

AI 客户端 IP 归因（bpctl 无子命令，直接调 HTTP）：

```
GET /api/v1/ai/ip-stats?node_id=&service_id=&ip=&source=proxy|gateway&window=30m|1h|24h|7d|all&group_by=ip|ip_source&limit=<=10000
```

`source=proxy` 为 Master 反向代理观察，`gateway` 为网关上报（按请求 ID+完成时间去重）。窗口默认 `all`（lifetime）；分钟桶保留 24h、小时桶保留 7d、去重指纹保留 24h。旧版 Agent 网关数据为近似高水位估算（行内 `approximate=true`），导入旧版持久化文件的窗口结果 `partial=true`。受限 PAT 需 `ai.read` 并按节点作用域过滤；合并计数为观察数。

```bash
bpctl --json bmc list         # BMC 设备清单（含 Redfish 缓存与凭据状态）
bpctl --json audit list [--node-id <id>] [--category <cat>] [--status success|failed] [--limit 50] [--offset 0] [--q <kw>]
bpctl --json versions inventory          # 固件/驱动版本清单 observations[]
bpctl --json versions drift [--group <g>] # 版本基线漂移统计（matched/mismatched/unknown/unconfigured）
```

## 错误处理约定

- 非 2xx：stderr 输出 `error: <服务端错误> (HTTP <code>)`，退出码 1。
- 401/403：检查 `BPCTL_TOKEN` 与 Master 控制台会话/角色；404 节点不存在。
- `--json` 模式 stdout 只有 JSON（含末尾换行）；管道消费时直接 `json.loads` 即可。

## 典型工作流

1. `health` → 若 online<total，`nodes list` 找出离线节点。
2. `alerts list --status firing` → 对 critical 事件 `alerts ack` 前先用 `nodes get` / `nodes topo` / `dmesg` 定位根因。
3. 需要修复时 `cmd run` 执行动作；写动作（service_control、apt_update 等）会进审计（`audit list` 可查）。
4. 变更后复跑 `health` / `summary` 验证。
