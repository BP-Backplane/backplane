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
<tr><td class="method">GET</td><td>/api/v1/cluster/summary</td><td>集群聚合摘要</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes</td><td>节点列表</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes/{id}</td><td>单节点详情</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes/{id}/topology</td><td>硬件拓扑</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes/{id}/metrics/history</td><td>历史指标采样</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes/{id}/kernel-logs</td><td>已持久化内核日志</td></tr>
<tr><td class="method">POST</td><td>/api/v1/nodes/{id}/command</td><td>执行 Agent 指令（action 见命令目录）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes/{id}/files/download</td><td>下载节点文件</td></tr>
<tr><td class="method">POST</td><td>/api/v1/nodes/{id}/files/upload</td><td>上传文件到节点</td></tr>
<tr><td class="method">POST</td><td>/api/v1/inspections</td><td>分组巡检（NDJSON，findings/severity；opt-in 健康类别 raid/smart/network/firmware/pressure 输出 health[] coverage：healthy|degraded|unavailable|unsupported）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/ai/overview</td><td>AI 服务总览</td></tr>
<tr><td class="method">GET</td><td>/api/v1/ai/endpoints</td><td>手工 AI 端点列表</td></tr>
<tr><td class="method">GET</td><td>/api/v1/ai/ip-stats</td><td>AI IP 统计（source/window/group_by/limit，代理与网关来源区分）</td></tr>
<tr><td class="method">ANY</td><td>/api/v1/ai/proxy/{service_id}/{path...}</td><td>AI 透明代理（不泄漏会话 Cookie）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/bmc</td><td>BMC 列表</td></tr>
<tr><td class="method">POST</td><td>/api/v1/bmc/probe-batch</td><td>批量 BMC 探测</td></tr>
<tr><td class="method">POST</td><td>/api/v1/bmc/power</td><td>BMC 电源控制</td></tr>
<tr><td class="method">GET</td><td>/api/v1/audit</td><td>审计事件查询</td></tr>
<tr><td class="method">POST</td><td>/api/v1/tokens</td><td>创建 Agent 注册口令</td></tr>
<tr><td class="method">GET/POST</td><td>/api/v1/auth/tokens</td><td>PAT 令牌列表 / 创建（DELETE /api/v1/auth/tokens/{id} 撤销）</td></tr>
<tr><td class="method">GET/PUT</td><td>/api/v1/alerts/rules</td><td>告警规则列表 / 更新（PUT /api/v1/alerts/rules/{id}）</td></tr>
<tr><td class="method">GET</td><td>/api/v1/versions/inventory</td><td>固件/驱动版本清单</td></tr>
<tr><td class="method">PUT</td><td>/api/v1/versions/baseline</td><td>设置版本基线</td></tr>
<tr><td class="method">GET</td><td>/api/v1/nodes/{id}/ai</td><td>节点级 AI 服务详情</td></tr>
</table>
<h2>标准错误</h2>
<p><code>{"ok": false, "error": "..."}</code>。审计端点降级时回 503。</p>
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
