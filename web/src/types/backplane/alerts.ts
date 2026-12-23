// ============================================================================
// Controller 冻结的跨轨道公共契约（Wave 1 任务 T1.1：告警中心底座）
// 与 internal/master/alerts_types.go 1:1 对齐，snake_case 字段名与 Go json tag
// 完全一致；下游轨道只引用不修改。
// ============================================================================

export type AlertType = "node_offline" | "cpu_high" | "mem_high" | "temp_high" | "raid_degraded" | "kernel_alert" | "disk_io_saturation"
  | "smart_bad_sector" | "disk_temp_high" | "kernel_mce" | "kernel_pcie_aer"
  | "ai_error_rate_high" | "ai_regression";
export type AlertSeverity = "info" | "warning" | "critical";
export type AlertStatus = "firing" | "resolved" | "acked";

export interface AlertRule {
  id: string;
  name: string;
  enabled: boolean;
  type: AlertType;
  severity: AlertSeverity;
  threshold?: number;
  duration_sec?: number;
  cooldown_sec?: number;
  /** S1 AI 规则：评估窗口（错误率 1m/5m/15m/30m/1h；回归 30m/1h/6h/24h/7d）。 */
  window?: string;
  /** S1 AI 错误率规则：窗口最低请求数门槛。 */
  min_requests?: number;
  /** S1 AI 回归规则：关注指标（空 = 全部）。 */
  metric?: string;
  /** S1 AI 规则：节点内精确服务过滤（空 = 全部服务）。 */
  service_id?: string;
}

export interface AlertEvent {
  id: string;
  rule_id: string;
  rule_type: AlertType;
  node_id: string;
  hostname: string;
  severity: AlertSeverity;
  title: string;
  detail: string;
  status: AlertStatus;
  triggered_at_unix: number;
  resolved_at_unix?: number;
  acked_at_unix?: number;
  /** S1 AI 告警：受影响服务名列表（多服务恢复判定与重启 rehydrate 依赖）。 */
  ai_services?: string[];
  /** 维护窗口静默标记：事件照常持久化/计数，仅通知被抑制（WS toast 与 Webhook/邮件投递）。 */
  silenced?: boolean;
  silence_id?: string;
  silence_name?: string;
  /** 通知投递聚合状态（发件箱派生）：pending 待发送 / suppressed 已静默 / delivered 已投递 / failed 投递失败；缺省 = 无投递记录。 */
  delivery_state?: AlertDeliveryState;
}

export type AlertDeliveryState = "pending" | "suppressed" | "delivered" | "failed";

// 维护窗口（静默）：与 internal/master/alert_silence.go 1:1 对齐。
export interface AlertSilenceWindow {
  id: string;
  name: string;
  reason: string;
  node_ids?: string[];
  groups?: string[];
  rule_types?: AlertType[];
  starts_at_unix: number;
  ends_at_unix: number;
  created_by?: string;
  created_at_unix?: number;
  /** 周期排程（可选）："weekly" = 每周重复；starts_at_unix 为首次 occurrence。 */
  recur?: string;
  recur_weekday?: string;
  recur_hour?: number;
  recur_minute?: number;
  recur_timezone?: string;
}

// 列表视图：附带 now 时刻的生命周期状态。
export type AlertSilenceState = "scheduled" | "active" | "expired";

export interface AlertSilenceView extends AlertSilenceWindow {
  state: AlertSilenceState;
}

// 静默预览：命中节点条目。
export interface AlertSilencePreviewNode {
  node_id: string;
  hostname: string;
  group: string;
}

export type WebhookKind = "generic" | "feishu" | "dingtalk" | "slack" | "wecom" | "email";

// API 返回给前端的脱敏视图：无 secret 字段，仅 has_secret / has_signing_secret 标记
export interface WebhookTargetView {
  id: string;
  name: string;
  kind: WebhookKind;
  url: string;
  email?: string;
  enabled: boolean;
  events?: string[];
  has_secret: boolean;
  has_signing_secret: boolean;
}
