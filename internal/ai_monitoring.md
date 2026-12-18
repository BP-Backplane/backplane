# AI 服务监控（F-05：持久化每服务性能历史与回归检测）

本文档描述 Backplane Master 的 AI 推理/训练服务监控链路，重点是 F-05 引入的
每服务持久化历史与回归检测。

## 数据链路

1. **Agent**（`internal/agent/ai_services.go`、`ai_parsers.go`）：周期执行
   `ai_services_list`，发现 docker/systemd/裸进程/手动端点上的 AI 服务，抓取
   Prometheus `/metrics` 与引擎 API，计算 tok/s、TTFT/TPOT/E2E/IPL、队列、
   KV/前缀缓存、抢占等指标（`computeAIMetricsFromProm`）。
2. **Master**（`internal/master/ai_monitor.go`）：`AIMonitor` 每 15s（可配置）
   轮询在线节点，缓存每节点快照并维护 30 分钟内存趋势环（集群 + 每节点）。
3. **持久化历史**（`ai_history_store.go`）：每次成功轮询后按服务归档采样，
   三层环形缓冲：
   - 原始层：最近 30 分钟，15s 一条（上限 200 条/服务）；
   - 分钟桶：最近 24h（1440 桶）；
   - 15 分钟桶：最近 30 天（2880 桶）。
   落盘 `DataDir/ai-history.json`（`writeFileAtomic` 原子写，30s 节流，
   `Server.Close` 强制 flush），Master 重启不丢。只存指标与身份元数据
   （名称/引擎/角色/来源/记录 ID），不存 prompt、凭据、环境变量。
   未收口的开放桶（`min_open`/`coarse_open`）随盘持久化：flush 不折叠开放桶，
   重启后继续在原窗口累计，桶时间戳严格唯一；加载时对旧版折叠产物做合并去重，
   各层截断到确定性上限。序列化与磁盘 I/O 在采样锁外进行（锁内仅构建不可变
   快照），落盘失败保留 dirty 待下轮重试；写盘期间有新采样时同样保持 dirty。

### 服务身份（node 内稳定）

`aiServiceHistoryKey(nodeID, svc)`：

| 来源 | 身份 |
| --- | --- |
| docker | `docker:<container_id>`（容器改名不分裂） |
| systemd | `systemd:<unit>` |
| 手动端点 | `manual:<manual_id>` |
| 裸进程 | `pid:<pid>:<cmdline fnv32>`（PID 复用不会与旧进程合并） |

### 缺失语义（missing != zero）

- 服务从某轮快照消失、或节点轮询失败：为该服务补记 `gap` 采样（10 分钟内的
  已知身份才补，避免无限补洞）。
- 查询输出每桶 `sample_count` / `valid_samples` / `coverage_pct` / `gap`；
  无采样的桶显式标记 gap，绝不当作 0 值。
- 轮询失败后旧快照置 `Stale`，趋势环不再以新时间戳重复输出旧数据
  （stale-sample 修复）；90s 无成功采集同样视为陈旧。

### 数据质量字段（`pkg/protocol/ai.go`，均 `omitempty`，旧 Agent 兼容）

- `sample_valid`：快照是否携带可用引擎遥测。
- `ttft_sample_count` / `tpot_sample_count`：计入平均延迟的请求数（加权用）。
  Master 集群/节点趋势的 TTFT/TPOT 均值按该请求数加权（无计数回退 1）。
- `counter_reset_detected`：两次抓取间累计计数器回退（引擎重启）；delta 按
  新值单独计算，不产生负吞吐或尖刺。
- `preemptions_delta`：本抓取窗口的抢占增量（由累计计数器求差并做复位处理：
  常量计数器 → 0，复位 → 取新值，绝不为负）。历史桶归档的是窗口增量而非
  累计值；旧 Agent 缺省时 Master 按 `preemption_total` 自行求差。

## API

### GET /api/v1/ai/history

参数：`node_id`（可选）、`service_id`（记录 ID，如 `docker:vllm`、
`systemd:x.service`、`manual:ai_ep_x`、`pid:123`；缺省聚合全部）、
`range=30m|1h|6h|24h|7d|30d`（缺省 1h）、`step=<sec>`（缺省 ~180 点自动取整）。

返回按 step 桶聚合的点列：`avg_ttft_ms`、`max_ttft_ms`、`avg_tpot_ms`、
`avg_e2e_ms`、`avg_prefill_ms`、`avg_queue_time_ms`、吞吐、运行/等待、KV、
前缀命中、抢占窗口增量、`sample_count`、`valid_samples`、`coverage_pct`、`gap`。
桶粒度自动选择：step≥900 用 15 分钟桶，≥60 用分钟桶，否则原始采样。
`step` 必须为正整数秒，且被抬到 `range/最大点数`（上限 2016 点）以上、不超过
整个 range，保证单次输出规模有界。

### GET /api/v1/ai/regressions

参数：`node_id`、`service_id`、`window=30m|1h|6h|24h|7d`（缺省 1h）、
`baseline=previous`（固定为前一等长窗口）。窗口聚合使用原始/1m/15m 三层
互不重叠区间（fine→minute→coarse 按时间边界拼接），保证 24h/7d 的当前窗口
与前一基线窗口都完整且不重复计数。确定性检查：

| metric | 规则 |
| --- | --- |
| ttft / tpot | 均值恶化 >25% warn，>60% critical |
| throughput | Decode 均值降 >30% 且并发负载变化 <30%（可比负载） |
| queue | 等待均值 ≥2 且较基线升 >50% |
| preemption | 窗口抢占增量 > 基线 2 倍且 >0 |
| cache_hit | 基线 >20% 且当前低 15 个百分点以上 |
| telemetry | 覆盖率 <60% 或 gap 占比 >40% |

当前**与基线**窗口的有效样本都须 ≥5 且覆盖率 ≥30% 才下结论（回归或健康），
任一窗口不足只输出 info 级"覆盖不足"；全部服务不足时响应 `insufficient_data=true`，
不产生伪结论。

## 前端

- `web/src/components/ai/AIHistoryPanel.tsx`：服务选择器（按 `(node_id, service_id)`
  二元组键，避免不同节点同 ID 服务合并）+ 范围选择器（30m/1h/6h/24h/7d/30d）。
  30m 且未选服务时沿用内存趋势环；其余组合拉取 history API（30s 轮询），
  采样明细表附覆盖率/缺失标记。
- `web/src/components/ai/AIRegressionPanel.tsx`：回归结论列表（严重度/指标/
  当前 vs 基线/覆盖率徽章），点击服务名跳转到其历史图表。显式区分加载中、
  无权限(403)、服务不可用(5xx)、数据不足、健康、回归六种状态；403/5xx 绝不
  显示"未发现回归"。
- `web/src/utils/aiRegression.ts`：查询串构造、排序/摘要、点映射纯逻辑。
  历史点映射缺失（gap/无采样）桶为 `undefined`（图表断点），绝不落 0；有效桶
  内吞吐/并发/计数缺省才是真 0，延迟类缺省为未知。
- `web/src/components/TimeSeriesChart.tsx`：Y 轴上限量化到整洁档位（`niceCeil`），
  数据在档位内小幅波动时坐标轴不变，消除折线上下抖动。
- 服务卡片「历史」按钮：跳转指标历史页并选中该服务。

## 测试

- `internal/master/ai_history_internal_test.go`：归档/查询/持久化往返、身份
  稳定性与 PID 复用、gap 补记、回归检测（TTFT critical、吞吐、缓存）、
  stale 快照不重复输出。
- `internal/master/ai_history_retention_test.go`：开放桶跨 flush/重启保留与桶
  时间戳唯一、保留上限确定性截断、落盘失败保留 dirty、抢占窗口增量。
- `internal/master/ai_regression_window_test.go`：raw/1m/15m 三层不重叠聚合
  （7d/24h 窗口完整且无重复计数）、基线覆盖不足 insufficient_data、step 有界。
- `internal/agent/ai_services_reset_test.go`：计数器重置 delta 与标志位、
  抢占窗口增量（常量→0、增长→差值、复位→新值）。
- `web/src/utils/aiRegression.test.ts`：查询串、排序、摘要、点映射、服务键。
- `web/src/components/ai/AIRegressionPanel.test.tsx`：403/5xx/数据不足/健康/
  回归状态区分。
- `web/src/components/ai/AIHistoryPanel.test.tsx`：(node_id, service_id) 作用域
  服务选择与查询串。