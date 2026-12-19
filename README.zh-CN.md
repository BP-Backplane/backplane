<p align="center">
  <picture>
    <source media="(prefers-color-scheme: light)" srcset="docs/brand-banner-light.svg" />
    <img src="docs/brand-banner-dark.svg" alt="Backplane" width="560" />
  </picture>
</p>

<div align="center">

<p>
  <img alt="Go" src="https://img.shields.io/badge/Go-1.24+-00ADD8?style=flat&logo=go&logoColor=white" />
  <img alt="Frontend" src="https://img.shields.io/badge/React%2019-Three.js%20%7C%20Tailwind%20v4-38BDF8?style=flat&logo=react&logoColor=white" />
  <img alt="Arch" src="https://img.shields.io/badge/Linux%20%7C%20Windows%20%7C%20macOS-amd64%20%7C%20arm64-4F46E5?style=flat" />
</p>

<p><strong><a href="README.md">English</a> ｜ 简体中文</strong></p>

<a href="#快速开始">快速开始</a> ｜
<a href="#api--cli-与-ai-agent-集成">API &amp; CLI</a> ｜
<a href="#路线图">路线图</a> ｜
<a href="#仓库结构与测试">仓库结构</a>

</div>

<br>

**Backplane** 是一款面向物理服务器与集群的**可视化运维平台**。将主机 2D PCB / 3D 官方机箱蓝图数字孪生、GPU/NPU 卡间互联拓扑、AI 推理/训练服务监控、RAID 与 S.M.A.R.T. 硬盘状态、全网连接发现、BMC 整合控制、可视化文件管理、终端管理统一集成在 WebUI 中

Backplane 需要先安装 Master 程序作为主控并提供 WebUI，然后在需要管理的主机中安装 bp-agent 探针即可使用

## 快速开始

仓库提供 `main` 分支的滚动 `latest` 和 `v*` 标签的版本发布

### 环境要求

| 角色 | 环境要求 |
| --- | --- |
| **源码编译** | Go `1.24+`、Node.js `20+` |
| **Master (`backplaned`)** | Linux |
| **Agent (`bp-agent`)** | Linux 、Windows 、macOS |

### 部署方法

我们主要讲 Master 节点的部署方法，Master 部署完，bp-agent 可以直接进 Backplane 的 WebUI 复制一键脚本部署就行，很简单，这里不讲了

#### 全自动部署

注意，全自动部署必须是在 Linux 下进行（废话，Master 节点不也只支持在 Linux 下部署 (*老大真的有人会在 Windows 部署网站吗...* 小声)）

```bash
# 克隆仓库
git clone https://git.itouc.cn/Backplane/backplane.git
cd backplane

bash backplane.sh
# 然后你跟着脚本的指引安装就可以啦
```

#### 手动编译部署

```bash
# 克隆仓库
git clone https://git.itouc.cn/Backplane/backplane.git
cd backplane

# 编译当前平台二进制（自动先构建 web 前端并嵌入 backplaned）
make build

# 或交叉编译 Linux 生产产物
make build-linux
# 生成：
#   bin/backplaned-linux-amd64 <- Master 主控程序
#   bin/bp-agent-linux-amd64   <- 探针程序
#   bin/bp-agent-linux-arm64   <- 探针程序（ARM64）
#   bin/bpctl-linux-amd64      <- 控制面 CLI 工具
#   bin/bpctl-linux-arm64      <- 控制面 CLI 工具（ARM64）
```

在 Windows 下或无 `make` 环境下的手动构建：

```bash
cd web && npm install && npm run build && cd ..

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/backplaned-linux-amd64 ./cmd/backplaned
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/bp-agent-linux-amd64 ./cmd/bp-agent
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o bin/bp-agent-linux-arm64 ./cmd/bp-agent
```

或者你也可以不手动编译，你直接下仓库的 Release 也可以

接着我们部署它，执行下面的指令

```bash
sudo install -m 0755 bin/backplaned-linux-amd64 /usr/local/bin/backplaned
# 注意，这里的 bin/backplaned-linux-amd64 是我们刚刚手动编译出来的，如果你直接下载这个文件下来了，你直接选中你下载的文件进行安装就行... 下面的同理

sudo mkdir -p /var/lib/backplane/master/agents
sudo install -m 0755 bin/bp-agent-linux-amd64 /var/lib/backplane/master/agents/bp-agent-linux-amd64
sudo install -m 0755 bin/bp-agent-linux-arm64 /var/lib/backplane/master/agents/bp-agent-linux-arm64
```

接着创建 `/etc/systemd/system/backplaned.service` 服务文件，然后写入：

```ini
[Unit]
Description=Backplane Master Control Plane
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/local/bin/backplaned \ # 这个是 Backplaned 的程序的地址
  -listen 0.0.0.0:8080 \ # 这个是你要监听的 ip 和 端口，你可以自己改
  -data-dir /var/lib/backplane/master \ # 这个是放 Master 数据的目录
  -reusable-token=true
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
```

然后我们启动服务并查看初始注册密码：

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now backplaned
sudo journalctl -u backplaned -n 20 --no-pager
```

浏览器访问 `http://<MASTER_IP>:8080` 登录 Web 控制台。首次启动会创建 `admin` 账号。默认初始密码位于 `<data-dir>/console-initial-password`，由 Master 以 `0600` 权限写入并在日志中打印文件路径。也可在首次启动前设置 `BACKPLANE_ADMIN_PASSWORD` 指定初始密码。登录后可以修改成你喜欢的密码

backplaned 的全部启动参数

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `-listen` | `:8080` | HTTP / WebSocket 监听地址（如 `0.0.0.0:8080`） |
| `-data-dir` | `./data` | Master 状态与节点持久化目录（默认扫描 `<data-dir>/agents`） |
| `-agent-bin-dir` | `""` | 自定义 `bp-agent-*` 托管目录 |
| `-token` | `""` | 指定固定初始注册口令（留空则自动随机生成） |
| `-reusable-token` | `true` | 初始口令是否允许被多台节点重复使用 |
| `-heartbeat-interval` | `5s` | 下发给 Agent 的默认心跳间隔 |
| `-heartbeat-timeout` | `15s` | 超过该时间未收到心跳则将节点标记为离线 |

#### Docker / Docker Compose 容器化部署

仓库提供多架构 `Dockerfile`（`linux/amd64` + `linux/arm64`，两阶段构建：`node:22` 编译内嵌前端、`golang:1.24` 编译 Master，Alpine 运行时以非 root 用户运行）与开箱即用的 `docker-compose.yml`：

```bash
# 使用 Docker Compose 构建并启动（状态持久化到 backplane-data 卷）
docker compose up -d

# 或手动构建镜像
docker buildx build --platform linux/amd64,linux/arm64 -t backplane:latest .
```

Master 监听 `:8080`，全部状态持久化在 `/var/lib/backplane/master`。通过环境变量（或 `.env` 文件）设置 `BACKPLANE_ADMIN_PASSWORD` 可指定初始 `admin` 密码；未设置时生成随机密码并写入数据卷内的 `console-initial-password` 文件。

### 本地开发模式

```bash
# 启动 Master（默认监听 :8080，日志输出初始 Token）
go run ./cmd/backplaned -listen :8080 -data-dir ./data/master

# 启动前端 Vite 开发服（监听 :5173，自动代理 /api 与 WS 到 :8080）
cd web && npm install && npm run dev

# 启动本地 Agent 联调
go run ./cmd/bp-agent -master http://127.0.0.1:8080 -token <ENROLL_TOKEN> -state-dir ./data/agent
```

### 控制台角色

| 角色 | 权限 |
| --- | --- |
| 只读 | 查看拓扑、3D 蓝图、指标、服务状态与告警。 |
| 运维 | 另可执行分组巡检、启停服务和运行时实例、编辑节点元数据及确认告警。 |
| 管理员 | 管理账号、系统设置、蓝图同步、数据库迁移、接入令牌、凭据与通知配置，可访问审计、终端及节点文件。 |

### 邮件告警配置

在 Master 进程环境中设置 `BACKPLANE_SMTP_RELAY`（例如 `smtp://smtp.example.com:587` 或 `smtps://smtp.example.com:465`）与 `BACKPLANE_SMTP_FROM`。中继需要认证时设置 `BACKPLANE_SMTP_USERNAME` 和 `BACKPLANE_SMTP_PASSWORD`。重启 Master 后在告警中心添加邮件渠道、填写收件地址并发送测试消息。

---

### Prometheus 采集

在 Master 环境中设置 `BACKPLANE_METRICS_TOKEN` 启用 `/metrics`。Prometheus 通过 `authorization.credentials_file` 读取保存同一令牌的文件。节点以 `node_id` 标识，可用 `backplane_node_up` 查看 Agent 是否在线。

```yaml
scrape_configs:
  - job_name: backplane
    scheme: https
    static_configs:
      - targets: [backplane.example.com]
    authorization:
      credentials_file: /etc/prometheus/backplane.token
```

### API / CLI 与 AI Agent 集成

Backplane 提供个人访问令牌、机器可读 API 规范与零第三方依赖的控制面 CLI，方便自动化脚本与 AI 编码代理直接查询和运维集群。

#### 个人访问令牌（PAT）

在控制台 **系统设置 → 用户与权限**（或通过 `POST /api/v1/auth/tokens`）创建个人访问令牌（`bp_pat_` 前缀），支持指定角色范围（`readonly` / `operator` / `admin`）与过期时间，明文密钥仅在创建时展示一次。调用 API 时通过请求头携带：

```http
Authorization: Bearer bp_pat_<token>
```

#### 内置 API 文档端点

| 端点 | 认证要求 | 说明 |
| --- | --- | --- |
| `GET /docs` | 免认证 | 自包含交互式 API 文档页面（零外部 CDN 依赖） |
| `GET /llms.txt` | 免认证 | 面向 LLM / AI Agent 的精简概览与接口接入说明 |
| `GET /api/v1/openapi.json` | 会话 / PAT | OpenAPI 3.1.0 规范（覆盖集群、节点、巡检、告警、AI、BMC、审计等接口） |
| `GET /api/v1/commands/schema` | 会话 / PAT | Agent 远程命令动作目录与参数 Schema |

#### `bpctl` CLI 与 Agent Skill

通过 `make build-bpctl` 编译 `bin/bpctl`（或直接使用 `go run ./cmd/bpctl`）。支持环境变量或 `--url` / `--token` 参数，开启 `--json` 时向 stdout 输出紧凑 JSON（错误输出至 stderr 并以退出码 `1` 退出）：

```bash
export BPCTL_URL=http://127.0.0.1:8080
export BPCTL_TOKEN=bp_pat_<token>

bpctl --json health
bpctl --json summary
bpctl --json nodes list
bpctl --json inspect --group gpu-cluster --check services,disk,kernel
bpctl --json alerts list --status firing
bpctl --json cmd schema
bpctl --json cmd run <node-id> dmesg_logs
bpctl --json files ls <node-id> /etc/nginx
```

面向 AI 编码代理的完整操作指南见 [`docs/skills/backplane/SKILL.md`](docs/skills/backplane/SKILL.md)。

## 路线图

### 已完成里程碑
- [x] **任务中心（分组批量任务）**：集群总览新增按分组的持久化异步任务：服务启停/重启、硬件健康快照、AI 服务快照、可升级包检查（`pkg_check_updates` 只读，支持 apt/dnf/pacman/apk/zypper/brew）。逐节点结果、取消、JSON/CSV 导出；终态任务保留 30 天/500 条；Master 重启后运行中任务标 `interrupted`（不自动重放）。API：`POST/GET /api/v1/jobs`、`GET /api/v1/jobs/{id}[/nodes/{id}][/export]`、`POST /api/v1/jobs/{id}/cancel`。
- [x] **AI 友好 API 文档、PAT 与 `bpctl` CLI**：新增个人访问令牌（`bp_pat_` Bearer 认证）及管理界面、OpenAPI 3.1（`/api/v1/openapi.json`）、`/api/v1/commands/schema`、`/llms.txt`、自包含 `/docs`、零依赖 `bpctl` 命令行工具以及 [`docs/skills/backplane/SKILL.md`](docs/skills/backplane/SKILL.md)。
- [x] **可观测性与故障诊断增强**：支持时间桶均值/峰值双曲线、图表暂停/同组联动缩放/上一周期对比、S.M.A.R.T. 硬盘本地基线与渐进式劣化对比、告警事件 ±15 分钟时间轴抽屉、多维分组巡检与 CSV 导出，以及 2–6 节点 AI 推理服务横向对比。
- [x] **补充硬件告警规则与通知渠道**：支持 S.M.A.R.T. 坏道、硬盘过温、MCE / PCIe AER 专项规则，以及企业微信与邮件通知。
- [x] **分组批量运维**：在集群总览按组执行服务、磁盘和内核日志巡检，逐台查看结果。
- [x] **多用户认证与 RBAC**：提供三种控制台角色及账号管理，操作审计记录操作者账号。
- [x] **长期指标保留与 Prometheus 集成**：默认保存 7 天的节点指标，提供 `/metrics` 实时采集，并支持在系统设置中调整 SQL 存储保留期。
- [x] **固件与驱动版本基线**：在「固件与驱动」中核查 BIOS、BMC 固件和 GPU 驱动版本。管理员可将在线节点上报的版本设为同型号设备的基线。
- [x] **Agent 与 Master 控制台热升级 & 系统设置**：支持 `latest / stable` 更新检查、Master 平滑重启与在线升级、批量 SHA-256 校验下发 Agent 自更新、运行间隔热调整与实时广播，以及 **PostgreSQL / MySQL** 外部数据库自动迁移。
- [x] **AI 推理与训练服务监控**：自动探测主流推理/训练框架，关联 GPU/NPU 显存、吞吐与近 30 分钟趋势，并支持节点导航按需自动显隐。
- [x] **AI 客户端 IP 归因（S2）**：`GET /api/v1/ai/ip-stats` 区分反向代理观察（`source=proxy`）与网关上报归因（`source=gateway`，按请求 ID + 完成时间戳去重）。计数持久化于 `DataDir/ai-ip-stats.json`（版本化，位于 SQL 迁移快照之外：lifetime 总量 + 稀疏分钟桶保留 24h、小时桶保留 7d；去重指纹保留 24h）。支持 `30m/1h/24h/7d/all` 窗口、精确 IP 过滤与 `group_by=ip|ip_source`；合并计数为观察数，不保证是唯一推理请求。旧版 Agent 回退为近似高水位估算（`approximate=true`），导入的旧版文件对窗口结果标记 `partial=true`；受限 PAT 需 `ai.read` 且两个来源一致执行节点作用域过滤。
- [x] **AI 网关错误率骤升 × 加速卡资源压力关联诊断（S5）**：性能诊断新增 `ai` 类别：基于 AI 历史累计计数的 5 分钟窗口错误率骤升（≥5%、+3pp、≥2× 基线、流量与覆盖率门槛），关联同节点 ±2 分钟内加速卡实测显存（≥90%，真实 MemUsed/MemTotal）与温度（≥85°C）观测；Master 侧维护 30 分钟/每设备 360 条的有界观测环（拓扑回退用 CollectedAt 时间戳）。仅表达时间关联（无服务-卡映射时显式标注节点级），计数器复位/低流量/低覆盖率不产生伪骤升；`temp_high` 告警事件仅在同期实测高温佐证下引用。受限 PAT：`ai.read` 缺失剔除 AI findings，`alerts.read` 缺失剔除告警佐证行，过滤后重算 overall_severity；网关卡片支持来源 IP 点击下钻、失败请求错误码与超量失败汇总。
- [x] **全厂商卡间互联矩阵与 3D 硬件蓝图**：统一呈现昇腾 HCCS / NVIDIA NVLink / MetaX / xGMI 互联矩阵与链路健康；上线 Three.js PBR 3D 服务器数字孪生与 [Backplane-Blueprint](https://git.itouc.cn/Backplane/Backplane-Blueprint) 远端同步。
- [x] **跨平台终端与可视化文件管理**：支持 Linux / Windows（CMD & PowerShell、NTFS ACL）/ macOS 与 LXC / Docker / Podman 文件浏览、CodeMirror 6（常规/Vim）编辑及流式传输。
- [x] **容器化部署**：提供支持多架构的 `Dockerfile` 和 `docker-compose.yml`。

### 规划中
- [ ] **扩展 3D 蓝图库覆盖**：持续补充更多 OEM 服务器、交换机与存储阵列机型蓝图及 `.glb` 精模资源。
- [ ] **KVM 虚拟机控制台扩展**：以独立扩展模块形式提供轻量 VNC / 串口控制台接入。

---

## 仓库结构与测试

```text
backplane/
├── cmd/
│   ├── backplaned/                # Master 控制平面入口（内嵌 web/dist）
│   ├── bp-agent/                  # 跨平台节点探针 Agent 入口（含 Windows SCM 支持）
│   └── bpctl/                     # 零依赖 AI 友好控制面 CLI 工具
├── internal/
│   ├── agent/                     # 注册、反向隧道、心跳、自更新、跨平台终端与文件管理
│   ├── hostinfo/                  # 跨平台主机摘要、挂载分区与 IPMI/BMC 探测
│   ├── master/                    # JSON / PostgreSQL / MySQL 存储、认证、蓝图同步、告警/审计与 API
│   │   └── blueprints_seed/       # 内置离线 3D 蓝图种子目录（5 品牌 8 机型）
│   └── topology/                  # PCIe/NUMA/HCCS/NVLink/MetaX/RAID/SMART/网络拓扑采集
├── pkg/
│   ├── buildinfo/                 # 构建版本、Commit 与时间戳注入信息
│   ├── graph/                     # 统一拓扑图数据结构（Node / Edge）
│   └── protocol/                  # Master 与 Agent 通信协议、设置广播与 WebSocket/Yamux 封装
├── web/                           # React 19 + Three.js + CodeMirror 6 + Vite + Tailwind v4 前端工程
├── docs/                          # 品牌视觉素材（SVG Banner）与 AI Agent 技能文档（skills/）
├── .gitea/workflows/              # 自动化测试与 Linux/Windows/macOS 六端构建发布流水线
└── Makefile                       # 构建、交叉编译、代码检查与测试入口
```

运行测试与静态检查：

```bash
# Go 静态检查与竞态测试
go vet ./...
go test -count=1 -race ./...

# 前端单元测试、类型检查与生产构建
cd web && npm test && npx tsc -b && npm run build
```
