// ============================================================================
// Backplane Master ↔ Web 类型契约总出口（barrel re-export）
//
// 原单文件约 1900 行，已按领域拆分至 ./backplane/ 目录：
//   - graph.ts    拓扑图（NodeKind..TopologyGraph、NodeTopologyResponse）
//   - host.ts     主机/心跳/服务快照（DMIInfo..ServicesSnapshot、MasterEvent）
//   - bmc.ts      BMC 电源操作（BmcPowerRequest..BmcOperationInspect）
//   - package.ts  软件源/镜像（PkgOSInfo..PkgMirrorPlan）
//   - ai.ts       AI 服务/网关/历史（AIGPUProcess..AIRegressionsResponse）
//   - exec.ts     远程执行/文件（ExecTargetType..FileReadResult、Windows ACE）
//   - perf.ts     性能诊断（PerfAnalysisReport 等，Controller 冻结契约）
//   - alerts.ts   告警中心（WebhookTargetView 等，Controller 冻结契约）
//   - network.ts  网络探测与审计（AuditListResponse 等）
//   - runtime.ts  容器运行时/系统设置/SQL 迁移（SQLMigrationSummary 等）
//   - jobs.ts     任务中心（JobType..BatchJob）
//
// 本文件仅做 re-export：所有既有导入路径（`../types/backplane`、
// `@/types/backplane` 等）保持不变，消费方无需任何改动。
// ============================================================================

export * from "./backplane/graph";
export * from "./backplane/host";
export * from "./backplane/bmc";
export * from "./backplane/package";
export * from "./backplane/ai";
export * from "./backplane/exec";
export * from "./backplane/perf";
export * from "./backplane/alerts";
export * from "./backplane/network";
export * from "./backplane/runtime";
export * from "./backplane/jobs";
