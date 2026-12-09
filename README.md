<p align="center">
  <picture>
    <source media="(prefers-color-scheme: light)" srcset="docs/brand-banner-light.svg" />
    <img src="docs/brand-banner-dark.svg" alt="Backplane" width="560" />
  </picture>
</p>

<div align="center">

<p>
  <img alt="Go" src="https://img.shields.io/badge/Go-1.24+-00ADD8?style=flat&logo=go&logoColor=white" />
  <img alt="Frontend" src="https://img.shields.io/badge/React%2019-Tailwind%20v4-38BDF8?style=flat&logo=react&logoColor=white" />
  <img alt="Arch" src="https://img.shields.io/badge/Linux-amd64%20%7C%20arm64-4F46E5?style=flat&logo=linux&logoColor=white" />
  <img alt="Single Binary" src="https://img.shields.io/badge/Delivery-Single%20Binary-10B981?style=flat" />
</p>

<a href="#主要功能">主要功能</a> ｜
<a href="#硬件与平台支持">硬件支持</a> ｜
<a href="#快速开始">快速开始</a> ｜
<a href="#路线图">路线图</a> ｜
<a href="#仓库结构与测试">仓库结构</a>

</div>

<br>

**Backplane** 是一款面向物理服务器与算力集群的**轻量级硬件可视化与运维面板**。它以零外部数据库依赖的单文件方式交付，通过 **WebSocket + Yamux** 反向长连接纳管跨架构服务器节点，将单机 PCIe/NUMA 硬件拓扑、GPU/NPU 遥测、RAID 与 S.M.A.R.T. 硬盘体检、全网连接发现、BMC 带外电源控制、系统服务与 APT 换源统一收敛在一个现代 Web 控制台中。

---

## 主要功能

1. 🚀 **单文件零依赖交付**：前端通过 `go:embed` 直接内嵌进 `backplaned`，无需额外部署数据库或反向代理组件；内置 `/install-agent.sh` 与 `/downloads/`，被控节点一条命令自动纳管。
2. 🔌 **反向多路复用隧道**：`bp-agent` 主动通过 WebSocket + Yamux 反向连接 Master，被控机无需开放入站端口，支持 NAT / 内网环境与 `amd64` / `arm64` 异构集群。
3. 🧩 **单机硬件数字孪生（PCB 拓扑）**：自动绘制 **系统主板（CPU / NUMA / 内存）→ 加速卡基板（GPU / NPU）→ I/O 与存储扩展（NIC / RAID / NVMe）→ 虚拟实例** 正交布线视图，支持拖拽排版与持久化保存。
4. 💾 **磁盘管理、S.M.A.R.T. 与 RAID 阵列**：展示各挂载分区容量、底层归属硬盘及实时温度；支持 NVMe 原生 Admin ioctl 零依赖直采与 `smartctl -x` 完整 SATA / SAS / MegaRAID 透传体检，统一汇总健康范围、告警阈值与阵列状态。
5. 🌐 **全网拓扑与未纳管发现**：融合 LLDP、ARP 邻接表与 CIDR 路由探测自动绘制二/三层网络拓扑，识别交换机、路由器与局域网未纳管主机并支持一键引导接入。
6. 🖥️ **BMC / IPMI 带外管理**：自动发现本机 BMC IP / MAC，集中托管带外凭据，支持远程开机、关机、硬重启、定位灯与状态查询。
7. ⚙️ **服务管理、进程监控与内核日志**：支持 `systemd` 服务启停/重启/重载（带核心服务防误停保护）、Unit 配置可视化编辑、进程 CPU / 内存 / 磁盘 IO / 网络速率排序，以及 `dmesg` 硬件异常告警高亮。
8. 📦 **多发行版软件源管理**：支持 APT（传统 `sources.list` 与 DEB822 `.sources`）、DNF / YUM、Pacman、APK 和 Zypper，提供镜像切换预览、配置编辑、软件源刷新与回滚。
9. 🌐 **Web/中间件服务监控**：自动识别 Nginx / Apache / PHP-FPM / MySQL / Tomcat 等常见 Web 与中间件服务的进程、端口与存活状态，健康度集中可视化。
10. 🔬 **综合性能瓶颈诊断**：深入 CPU 每核 8 维时间片热力图、软中断（/proc/softirqs）与 PSI 压力分析，内置规则诊断引擎输出 CPU / 磁盘 IO / 内存 / 网络 / Web 服务分类分级瓶颈结论。
11. 🚨 **磁盘 IO 吃满告警**：基于 %util / await / 队列深度阈值实时判定块设备饱和等级，在主机视图中展示醒目告警条并一键跳转性能分析页定位归因。
12. 📢 **统一告警中心与 Webhook 推送**：集中评估温度过高、RAID 降级、节点失联和内核异常等告警，可按需启用 S.M.A.R.T. 坏道、物理盘过温、MCE 和 PCIe AER 专项规则。支持通用 Webhook、飞书、钉钉、Slack、企业微信和邮件通知。
13. 🗂️ **节点分组与删除**：集群节点自定义分组、批量操作与节点删除（级联清理告警/审计/目标配置等关联数据）。
14. 📝 **操作审计日志**：凭据更新、BMC 电源、AI 端点、Web 目标配置等高危写路径全程落审计入盘，Web 端可检索回溯。
15. 🧰 **网络与防火墙只读诊断**：节点网络与防火墙规则只读采集与分级诊断结论展示，绝不回显任何敏感信息。
16. 🌍 **全集群 Web 服务总览**：`GET /api/v1/webservices/overview` 一次聚合全集群 Web/中间件服务健康度与 QPS/连接数汇总（短 TTL 缓存 + 单飞防重入，凭据永不出 Master）。
17. 📦 **容器与 VM 运行时管控**：节点 Docker/Podman 容器与 QEMU/KVM 虚拟机的引擎状态、实例列表查看与启停/重启控制及日志抽屉。
18. 💻 **浏览器终端**：通过 Yamux 反向隧道访问节点主机及支持的 LXC、Docker 和 Podman 容器，无需开放 SSH 端口。
19. 📈 **节点指标历史**：支持回看最近 7 天的 CPU、内存、网络与磁盘指标。最近一天按分钟保存，更早的数据按 15 分钟聚合，在线视图还会显示近期心跳采样。

### 系统架构

```text
                    HTTP API + 实时 WS 事件流
  ┌───────────────────┐ ◀───────────────────────▶ ┌──────────────────────────────────┐
  │    Web 控制台      │                           │       backplaned (Master)        │
  │ React 19 + Vite   │                           │  状态存储 · 内嵌前端 · Agent分发  │
  └───────────────────┘                           └──────────┬─────────────┬─────────┘
                                                             │             │
                              WebSocket + Yamux 反向隧道      │             │ 带外 IPMI / Redfish
                        ┌────────────────────────────────────┘             ▼
                        ▼                                        ┌───────────────────┐
  ┌─────────────────────────────────────────┐                    │  BMC / iDRAC /    │
  │      bp-agent (amd64 / arm64 节点)       │                    │    iLO / iBMC     │
  │ 硬件拓扑 · SMART · RAID · systemd · APT │                    └───────────────────┘
  └─────────────────────────────────────────┘
```

---

## 硬件与平台支持

| 类别 | 已支持能力 | 说明 |
| --- | --- | --- |
| **加速卡（GPU / NPU）** | NVIDIA、AMD ROCm、沐曦 MetaX（含 MetaXLink）、Linux DRM | 自动识别多卡拓扑、温度、显存与功耗 |
| **硬件 RAID** | LSI / Broadcom MegaRAID（原生 ioctl + 多卡 + StorCLI）、HPE / Microsemi SmartPQI（BMIC ioctl） | 无需强制安装厂商 CLI 即可采集阵列与成员盘 |
| **软件存储 / 卷管理** | Linux `mdadm`、ZFS、Btrfs、LVM | 自动反查分区底层物理硬盘与阵列归属 |
| **硬盘 S.M.A.R.T.** | NVMe（原生 ioctl 直采 + `smartctl`）、ATA/SATA、SAS/SCSI、MegaRAID 透传盘 | 含读/写/校验错误、坏道表、温度、寿命与 PHY 误码 |
| **虚拟化与容器** | Proxmox VE、libvirt / KVM、Docker、containerd、Podman | 在硬件视图中展示宿主机运行的虚机与容器实例 |
| **网络与带外** | LLDP、ARP、CIDR 路由探测、IPMI / Redfish（`ipmitool`） | 自动发现邻居设备与 BMC 带外管理口 |
| **CPU 架构** | Linux `amd64 (x86_64)`、`arm64 (aarch64)` | Master 支持同时托管双架构 Agent 下载分发 |

---

## 快速开始

仓库的 Gitea 工作流配置了 `main` 分支的滚动 `latest` 和 `v*` 标签的版本发布，构建多平台二进制文件并附带 SHA-256 校验文件。

### 环境要求

| 角色 | 最低要求 | 可选增强工具（未安装可自动降级） |
| --- | --- | --- |
| **源码编译** | Go `1.24+`、Node.js `20+`、`pnpm` | `make` |
| **Master (`backplaned`)** | Linux `amd64` / `arm64` | — |
| **Agent (`bp-agent`)** | Linux `amd64` / `arm64`（`root` 运行） | `smartmontools`、`ipmitool`、`lldpd`、`nvidia-smi` / `rocm-smi` / `mx-smi` |

### 方式一：源码一键编译

```bash
git clone https://git.itouc.cn/Backplane/backplane.git
cd backplane

# 编译当前平台二进制（自动先构建 web 前端并嵌入 backplaned）
make build

# 或交叉编译 Linux 生产产物（输出到 bin/ 目录）
make build-linux
# 生成：
#   bin/backplaned-linux-amd64
#   bin/bp-agent-linux-amd64
#   bin/bp-agent-linux-arm64
```

如在 Windows 或无 `make` 环境下手动构建：

```bash
cd web && pnpm install && pnpm build && cd ..

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/backplaned-linux-amd64 ./cmd/backplaned
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/bp-agent-linux-amd64 ./cmd/bp-agent
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o bin/bp-agent-linux-arm64 ./cmd/bp-agent
```

### 方式二：Linux 生产环境部署 Master（`systemd`）

1. **安装 `backplaned` 并托管 Agent 分发包**（用于启用一键接入脚本）：

```bash
sudo install -m 0755 bin/backplaned-linux-amd64 /usr/local/bin/backplaned

sudo mkdir -p /var/lib/backplane/master/agents
sudo install -m 0755 bin/bp-agent-linux-amd64 /var/lib/backplane/master/agents/bp-agent-linux-amd64
sudo install -m 0755 bin/bp-agent-linux-arm64 /var/lib/backplane/master/agents/bp-agent-linux-arm64
```

2. **创建 `/etc/systemd/system/backplaned.service`**：

```ini
[Unit]
Description=Backplane Master Control Plane
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/local/bin/backplaned \
  -listen 0.0.0.0:18080 \
  -data-dir /var/lib/backplane/master \
  -reusable-token=true
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
```

3. **启动服务并查看初始注册口令**：

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now backplaned
sudo journalctl -u backplaned -n 20 --no-pager
```

浏览器访问 `http://<MASTER_IP>:18080` 登录 Web 控制台。首次启动会创建 `admin` 账号。默认初始密码位于 `<data-dir>/console-initial-password`，由 Master 以 `0600` 权限写入并在日志中打印文件路径。也可在首次启动前设置 `BACKPLANE_ADMIN_PASSWORD`（至少 12 字节）指定初始密码。首次登录后可从右上角账号菜单修改密码。

<details>
<summary>查看 <code>backplaned</code> 全部启动参数</summary>

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `-listen` | `:8080` | HTTP / WebSocket 监听地址（如 `0.0.0.0:18080`） |
| `-data-dir` | `./data` | Master 状态与节点持久化目录（默认扫描 `<data-dir>/agents`） |
| `-agent-bin-dir` | `""` | 自定义 `bp-agent-linux-{amd64,arm64}` 托管目录 |
| `-token` | `""` | 指定固定初始注册口令（留空则自动随机生成） |
| `-reusable-token` | `true` | 初始口令是否允许被多台节点重复使用 |
| `-heartbeat-interval` | `5s` | 下发给 Agent 的默认心跳间隔 |
| `-heartbeat-timeout` | `15s` | 超过该时间未收到心跳则将节点标记为离线 |

</details>

### 方式三：被控节点一键脚本接入（推荐）

在 Web 控制台点击右上角 **「接入主机」** 生成或复制 Token，在任意目标 Linux 主机（自动识别 `amd64` / `arm64`）上执行：

```bash
curl -fsSL http://<MASTER_IP>:18080/install-agent.sh | \
  sudo bash -s -- \
  --master http://<MASTER_IP>:18080 \
  --token <ENROLL_TOKEN>
```

脚本会自动完成架构识别、从 Master 下载 `bp-agent` 并校验 SHA-256、安装 `/etc/systemd/system/bp-agent.service` 并启动上线。

### 方式四：被控节点手动 `systemd` 部署（离线 / 内网场景）

直接拷贝对应架构的 `bp-agent` 到目标机器：

```bash
sudo install -m 0755 bp-agent-linux-amd64 /usr/local/bin/bp-agent
sudo mkdir -p /var/lib/backplane/agent
```

创建 `/etc/systemd/system/bp-agent.service`：

```ini
[Unit]
Description=Backplane Hardware & Telemetry Agent
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/local/bin/bp-agent \
  -master http://<MASTER_IP>:18080 \
  -token <ENROLL_TOKEN> \
  -state-dir /var/lib/backplane/agent
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
```

启用并启动：

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now bp-agent
sudo systemctl status bp-agent --no-pager
```

> 首次注册成功后，凭证会自动持久化保存在 `-state-dir` 中，后续重启无需重新注册。

<details>
<summary>查看 <code>bp-agent</code> 全部启动参数</summary>

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `-master` | `http://127.0.0.1:8080` | Master 控制面地址（支持 `http://` 与 `https://`） |
| `-token` | `""` | 首次接入所需的注册口令（已注册节点重连自动使用本地凭证） |
| `-state-dir` | `./data/agent` | 节点身份与凭证持久化目录 |
| `-heartbeat-interval` | `0` | 覆盖心跳间隔（`0` 表示遵循 Master 默认值） |

</details>

### 方式五：本地开发模式（前后端热更新）

```bash
# 终端 1：启动 Master（默认监听 :8080，日志输出初始 Token）
go run ./cmd/backplaned -listen :8080 -data-dir ./data/master

# 终端 2：启动前端 Vite 开发服（监听 :5173，自动代理 /api 与 WS 到 :8080）
cd web && pnpm install && pnpm dev

# 终端 3：启动本地 Agent 联调
go run ./cmd/bp-agent -master http://127.0.0.1:8080 -token <ENROLL_TOKEN> -state-dir ./data/agent
```

### 控制台角色

| 角色 | 权限 |
| --- | --- |
| 只读 | 查看拓扑、指标、服务状态与告警。 |
| 运维 | 另可执行分组巡检、启停服务和运行时实例、编辑节点元数据及确认告警。 |
| 管理员 | 管理账号、接入令牌、凭据和通知配置，可访问审计、终端及节点文件。 |

支持通过 HTTPS 反向代理访问控制台。代理应保留外部 `Host` 并设置 `X-Forwarded-Proto: https`。已有 Agent 继续使用节点凭证连接。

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

## 路线图

- [x] **补充硬件告警规则与通知渠道**：支持 S.M.A.R.T. 坏道、硬盘过温、MCE / PCIe AER 专项规则，以及企业微信与邮件通知。
- [x] **分组批量运维**：在集群总览按组执行服务、磁盘和内核日志巡检，逐台查看结果。
- [x] **多用户认证与 RBAC**：提供三种控制台角色及账号管理，操作审计记录操作者账号。
- [x] **长期指标保留与 Prometheus 集成**：默认保存 7 天的节点指标，提供 `/metrics` 实时采集，并支持在系统设置中调整 SQL 存储保留期。
- [x] **固件与驱动版本基线**：在「固件与驱动」中核查 BIOS、BMC 固件和 GPU 驱动版本。管理员可将在线节点上报的版本设为同型号设备的基线。
- [x] **Agent 控制台一键热升级**：系统设置支持为选定在线节点下发 Agent 自更新；Master 使用 SHA-256 校验安装包，Agent 再校验后平滑替换并重启。Agent 在后续心跳中上报运行版本；空目标或超大批次请求会被拒绝，避免意外升级全群。
- [ ] **容器化部署**：提供支持多架构的 `Dockerfile` 和 `docker-compose.yml`。

---

## 仓库结构与测试

```text
backplane/
├── cmd/
│   ├── backplaned/       # Master 控制平面入口（内嵌 web/dist）
│   └── bp-agent/         # 节点探针 Agent 入口
├── internal/
│   ├── agent/            # 注册、反向隧道、心跳、服务管理、APT 源管理、远程指令执行
│   ├── hostinfo/         # 主机摘要、挂载分区与 IPMI/BMC 探测
│   ├── master/           # 状态存储、节点 Hub、HTTP/WS API、一键安装脚本与包分发
│   └── topology/         # PCIe/NUMA/GPU/NIC/RAID/SMART/网络拓扑采集
├── pkg/
│   ├── graph/            # 统一拓扑图数据结构（Node / Edge）
│   └── protocol/         # Master 与 Agent 通信协议与 WebSocket/Yamux 封装
├── web/                  # React 19 + TypeScript + Vite + Tailwind v4 前端工程与 go:embed
├── docs/                 # 品牌视觉素材（SVG Banner 等）
└── Makefile              # 构建、交叉编译、代码检查与测试入口
```

运行测试与静态检查：

```bash
# Go 静态检查与竞态测试
go vet ./...
go test -count=1 -race ./...

# 前端单元测试、类型检查与生产构建
cd web && pnpm test && pnpm exec tsc -b && pnpm build
```
