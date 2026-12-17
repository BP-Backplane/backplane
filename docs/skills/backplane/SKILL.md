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
bpctl --json nodes metrics <id>      # 指标历史（可选 --since-ts）
bpctl --json nodes dmesg <id>        # 内核日志（可选 --since-idx / --level error）
```

## 巡检

```bash
bpctl --json inspect --group <group> [--check services,disk,kernel]
```

响应为 NDJSON 流：首行 `{"total":N}`，随后每节点一行 `nodeOperationResult`（`node_id`、`name`、`status`、`message`、`severity`、`findings`）。bpctl `--json` 会聚合为 `{"total":N,"results":[...]}`。离线节点 severity=offline。

## 告警

```bash
bpctl --json alerts list [--status firing|resolved|acked]   # events + firing_count
bpctl --json alerts ack <event-id>                          # {ok:true, event:{...}}
```

## 远程指令（经 master 代理到节点 agent）

```bash
bpctl --json cmd schema                       # 可用动作清单（master 无 /api/v1/commands/schema 时回退本地静态清单）
bpctl --json cmd run <node-id> <action> [--param k=v ...]
# 示例：
bpctl --json cmd run <node-id> service_control --param unit=nginx --param operation=restart
bpctl --json cmd run <node-id> dmesg_logs
bpctl --json cmd run <node-id> disk_smart
bpctl --json cmd run <node-id> net_probe --param host=1.1.1.1 --param port=443
bpctl --json cmd run <node-id> bmc_power --param target_ip=10.0.0.50 --param operation=off --param confirm=true
```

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
bpctl --json bmc list         # BMC 设备清单（含 Redfish 缓存与凭据状态）
bpctl --json audit list [--node-id <id>] [--category <cat>] [--status success|failed] [--limit 50] [--offset 0] [--q <kw>]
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
