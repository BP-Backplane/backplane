package master

// docsHTMLBody — 自包含 HTML 文档页（零外部 CDN，内嵌内联 CSS/JS）。
const docsHTMLBody = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Backplane Master API 文档</title>
<style>
:root { color-scheme: light dark; }
body { font-family: system-ui, -apple-system, "Segoe UI", sans-serif; margin: 0 auto; max-width: 960px; padding: 24px 16px 64px; line-height: 1.5; }
h1 { font-size: 1.6rem; } h2 { margin-top: 2rem; font-size: 1.2rem; border-bottom: 1px solid rgba(128,128,128,.3); padding-bottom: 4px; }
code, code { font-family: ui-monospace, monospace; }
.badge { display: inline-block; padding: 1px 8px; border-radius: 10px; font-size: .75rem; border: 1px solid rgba(128,128,128,.4); margin-left: 6px; }
table { border-collapse: collapse; width: 100%; font-size: .9rem; }
th, td { border: 1px solid rgba(128,128,128,.3); padding: 6px 8px; text-align: left; vertical-align: top; }
th { background: rgba(128,128,128,.12); }
.method { font-weight: 700; }
a { color: #0969da; }
</style>
</head>
<body>
<h1>Backplane Master API 文档</h1>
<p>Base URL：<code>http://srv-backplane.lan:8080</code>。认证：Cookie <code>backplane_session</code>（控制台登录）或 Bearer <code>bp_pat_...</code>（<code>POST /api/v1/auth/tokens</code> 生成 PAT）。Agent 注册口令走 <code>POST /api/v1/tokens</code>。免认证：<code>/api/v1/health</code>、<code>/llms.txt</code>、<code>/docs</code>。</p>
<p>机器可读目录：<a href="/api/v1/openapi.json">OpenAPI 3.1 规范</a>、<a href="/api/v1/commands/schema">命令动作目录</a>、<code>bpctl --json</code> CLI。</p>
<h2>主要端点</h2>
<table>
<tr><th>方法</th><th>路径</th><th>说明</th></tr>
<tr><td class="method">GET</td><td>/api/v1/health</td><td>Master 存活探测（免认证）</td></tr>
<tr><td class="method">GET</td><td>/metrics</td><td>Prometheus 指标（免认证）</td></tr>
<tr><td class="method">POST</td><td>/api/v1/enroll</td><td>Agent 注册（免认证）</td></tr>
<tr><td class="method">GET/POST</td><td>/api/v1/agent/connect、/api/v1/agent/deregister</td><td>Agent SSE 连接 / 注销（免认证）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/openapi.json</td><td>OpenAPI 3.1 规范（含 x-required-role / x-pat-permissions）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/commands/schema</td><td>命令动作目录</td></tr>
<tr><td class="method">POST</td><td>/api/v1/auth/login</td><td>控制台登录（429 限流）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/auth/session</td><td>当前会话用户</td></tr>
<tr><td class="method">POST</td><td>/api/v1/auth/logout</td><td>登出</td></tr>
<tr><td class="method">GET/POST</td><td>/api/v1/auth/users</td><td>账号列表 / 新建（PUT/DELETE /api/v1/auth/users/{username}）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/auth/tokens</td><td>PAT 令牌列表（admin；受限令牌 403）</td></tr>
<tr><td class="method">POST</td><td>/api/v1/auth/tokens</td><td>创建 PAT（name/role/ttl_days[/policy]；secret 仅返回一次）</td></tr>
<tr><td class="method">DELETE</td><td>/api/v1/auth/tokens/{id}</td><td>撤销 PAT（204 空响应）</td></tr>
<tr><td class="method">POST</td><td>/api/v1/tokens</td><td>创建 Agent 注册口令（与 PAT 两套体系）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/cluster/summary</td><td>集群聚合摘要</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes</td><td>节点列表</td></tr>
<tr><td class="method">GET/DELETE</td><td>/api/v1/nodes/{id}</td><td>单节点详情 / 删除（在线节点 409）</td></tr>
<tr><td class="method">PUT</td><td>/api/v1/nodes/{id}/meta</td><td>更新节点元数据</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes/{id}/topology</td><td>硬件拓扑</td></tr>
<tr><td class="method">PUT</td><td>/api/v1/nodes/{id}/topology/layout</td><td>保存拓扑布局</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes/{id}/metrics/history</td><td>历史指标采样</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes/{id}/perf-analysis</td><td>性能深度诊断（PAT：metrics.read；AI findings 需 ai.read；告警佐证行需 alerts.read）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes/{id}/kernel-logs</td><td>已持久化内核日志</td></tr>
<tr><td class="method">POST</td><td>/api/v1/nodes/{id}/command</td><td>执行 Agent 指令（action 见命令目录；413 请求体超限）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes/{id}/files/download</td><td>下载节点文件</td></tr>
<tr><td class="method">POST</td><td>/api/v1/nodes/{id}/files/upload</td><td>上传文件到节点</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes/{id}/terminal</td><td>节点终端 WebSocket</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes/{id}/blueprint</td><td>节点蓝图</td></tr>
<tr><td class="method">GET/PUT</td><td>/api/v1/nodes/{id}/webservices-targets</td><td>采集目标列表 / 保存（DELETE .../{targetId}）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes/{id}/webservices-metrics</td><td>采集指标</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes/{id}/perf-analysis</td><td>性能诊断</td></tr>
<tr><td class="method">GET</td><td>/api/v1/webservices/overview</td><td>Webservices 总览</td></tr>
<tr><td class="method">POST</td><td>/api/v1/inspections</td><td>分组巡检（NDJSON，findings/severity；opt-in 健康类别 raid/smart/network/firmware/pressure 输出 health[] coverage：healthy|degraded|unavailable|unsupported）</td></tr>
<tr><td class="method">POST</td><td>/api/v1/jobs</td><td>创建分组批量任务（service_control/hardware_snapshot/ai_snapshot/package_check；202 异步；stop/restart 需 confirm；类型级授权：最低角色前三种 operator、package_check admin；受限 PAT：service_control/package_check 403，hardware_snapshot 需 inspections.run+nodes.read+topology.read+metrics.read，ai_snapshot 需 inspections.run+ai.read+nodes.read；保留 30 天/500 条终态；重启后运行中任务标 interrupted，变更不自动重放；老 Agent package_check 记 unsupported）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/jobs</td><td>任务摘要列表（跨主体监督仅限 Cookie 管理员与无限制 admin PAT；受限 PAT 一律 owner-only，仅见同凭据任务；节点结果按当前令牌作用域过滤）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/jobs/{id}</td><td>任务详情（进度/节点结果；可见性同任务列表）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/jobs/{id}/nodes/{node_id}</td><td>单节点输出（可见性同任务详情）</td></tr>
<tr><td class="method">POST</td><td>/api/v1/jobs/{id}/cancel</td><td>取消任务（提交者本人，或 Cookie 管理员/无限制 admin PAT；受限 PAT 仅本人任务）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/jobs/{id}/export</td><td>导出（format=json|csv；可见性同任务详情）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/ai/overview</td><td>AI 服务总览</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes/{id}/ai</td><td>节点级 AI 服务详情</td></tr>
<tr><td class="method">GET/POST</td><td>/api/v1/ai/endpoints</td><td>手工 AI 端点列表 / upsert（DELETE /api/v1/ai/endpoints/{id}）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/ai/ip-stats</td><td>AI IP 统计（source/window/group_by/limit，代理与网关来源区分）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/ai/history</td><td>AI 每服务历史（range/step；返回生效 step_sec，最大 2016 点）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/ai/regressions</td><td>AI 回归检测（window/baseline=previous；insufficient_data 为信息性成功）</td></tr>
<tr><td class="method">ANY</td><td>/api/v1/ai/proxy/{service_id}/{path...}</td><td>AI 透明代理（不泄漏会话 Cookie）</td></tr>
<tr><td class="method">GET/PUT</td><td>/api/v1/alerts/rules</td><td>告警规则列表 / 更新（PUT /api/v1/alerts/rules/{id}）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/alerts/history</td><td>告警事件历史（status/limit）</td></tr>
<tr><td class="method">POST</td><td>/api/v1/alerts/history/{id}/ack</td><td>确认告警事件</td></tr>
<tr><td class="method">GET/PUT/POST</td><td>/api/v1/alerts/webhooks</td><td>Webhook 目标（PUT/DELETE /{id}；POST /{id}/test 连通性探测）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/alerts/silences</td><td>维护静默窗口列表（受限 PAT 需 alerts.read）</td></tr>
<tr><td class="method">POST</td><td>/api/v1/alerts/silences/preview</td><td>静默预览（命中节点/规则/事件；建议创建前先 preview）</td></tr>
<tr><td class="method">POST</td><td>/api/v1/alerts/silences</td><td>创建静默窗口（weekly 重复按 IANA 时区本地日历展开）</td></tr>
<tr><td class="method">DELETE</td><td>/api/v1/alerts/silences/{id}</td><td>删除静默窗口</td></tr>
<tr><td class="method">GET</td><td>/api/v1/bmc</td><td>BMC 列表</td></tr>
<tr><td class="method">PUT</td><td>/api/v1/bmc/credentials</td><td>更新 BMC 凭据（scope=default|host）</td></tr>
<tr><td class="method">POST</td><td>/api/v1/bmc/probe-batch</td><td>批量 BMC 探测</td></tr>
<tr><td class="method">POST</td><td>/api/v1/appliances/probe</td><td>单目标 BMC 探测</td></tr>
<tr><td class="method">POST</td><td>/api/v1/bmc/power</td><td>BMC 电源控制（off/cycle 必须 confirm:true；409 同目标已有验证中操作）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/bmc/operations/{id}</td><td>电源操作验证进度（cycle 附 agent_recovery: waiting|recovered|unavailable）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/audit</td><td>审计事件查询</td></tr>
<tr><td class="method">GET</td><td>/api/v1/topology</td><td>集群拓扑聚合</td></tr>
<tr><td class="method">GET</td><td>/api/v1/ws/events</td><td>控制台事件 WebSocket</td></tr>
<tr><td class="method">GET</td><td>/api/v1/blueprints/catalog</td><td>蓝图目录（GET /item/{path}；POST /sync）</td></tr>
<tr><td class="method">GET/PUT</td><td>/api/v1/versions/inventory、/api/v1/versions/baseline</td><td>版本清单 / 基线</td></tr>
<tr><td class="method">GET/PUT</td><td>/api/v1/system/settings</td><td>系统设置（GET /api/v1/system/info）</td></tr>
<tr><td class="method">POST</td><td>/api/v1/system/restart</td><td>重启 Master</td></tr>
<tr><td class="method">GET/POST</td><td>/api/v1/system/update/check、/update/master、/update/agents</td><td>更新检查与升级</td></tr>
<tr><td class="method">POST</td><td>/api/v1/system/db/test、/db/migrate</td><td>数据库测试 / 迁移</td></tr>
<tr><td class="method">GET</td><td>/install-agent.sh、/install-agent.ps1、/downloads/{filename}</td><td>Agent 安装与下载（免认证）</td></tr>
</table>
<h2>标准错误</h2>
<p><code>{"error": "..."}</code>（writeJSONError 统一信封；部分端点如 BMC 派发失败额外携带 <code>ok:false</code>，故 <code>ok:false</code> 不作通用必填）。审计端点降级时回 503。</p>
<h2>bpctl CLI</h2>
<p><code>bpctl --json</code> 每命令向 stdout 输出单个 JSON 文档。新增命令族：<code>tokens list/create/revoke</code>（PAT，admin）、<code>alerts silence list/preview/create/delete</code>、<code>bmc power --wait</code>（轮询验证状态机，cycle 追踪 agent_recovery；<code>bmc operation &lt;id&gt;</code> 续查）、<code>ai regressions</code>、<code>ai history</code>。退出码：0 成功/完全验证，1 传输/服务端错误，2 参数无效，3 未验证终态或 CI fail-on 命中，4 客户端等待超时/取消。</p>
<script>
// 渐进增强：拉取命令目录并渲染速查表（渐进增强，失败静默）。
fetch('/api/v1/commands/schema').then(function(r){return r.json();}).then(function(d){
  var catalog = (d && d.catalog) || [];
  if (!catalog.length) return;
  var h2 = document.createElement('h2');
  h2.textContent = '命令动作速查（实时拉取）';
  var table = document.createElement('table');
  table.innerHTML = '<tr><th>动作</th><th>角色</th><th>只读</th><th>说明</th></tr>';
  catalog.forEach(function(e){
    var row = document.createElement('tr');
    var td1 = document.createElement('td'); td1.innerHTML = '<code></code>'; td1.firstChild.textContent = e.action;
    var td2 = document.createElement('td'); td2.textContent = e.role || '';
    var td3 = document.createElement('td'); td3.textContent = e.read_only ? '是' : '否';
    var td4 = document.createElement('td'); td4.textContent = e.description || '';
    row.append(td1, td2, td3, td4);
    table.appendChild(row);
  });
  document.body.append(h2, table);
}).catch(function(){});
</script>
</body>
</html>
`
