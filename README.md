<p align="center">
  <img src="docs/brand-banner.svg" alt="Backplane" width="540" />
</p>

<p align="center">
  <strong>轻量级服务器硬件与集群运维面板</strong>
</p>

<p align="center">
  <img alt="Go" src="https://img.shields.io/badge/Go-1.24+-00ADD8?style=flat-square&logo=go&logoColor=white" />
  <img alt="React" src="https://img.shields.io/badge/Frontend-React%2019%20%2B%20Tailwind%20v4-38BDF8?style=flat-square&logo=react&logoColor=white" />
  <img alt="Arch" src="https://img.shields.io/badge/Linux-amd64%20%7C%20arm64-6366F1?style=flat-square&logo=linux&logoColor=white" />
  <img alt="Deploy" src="https://img.shields.io/badge/Delivery-Single%20Binary-10B981?style=flat-square" />
</p>

---

## 一、项目介绍

**Backplane** 是一款面向物理服务器与算力集群的**轻量级硬件可视化与运维控制面板**。

传统的服务器监控往往只停留在 CPU/内存曲线层面，排查 PCIe 链路降速、NUMA 亲和性、RAID 成员盘隐性坏道、SAS/NVMe 过温、BMC 带外异常或机房二层连接时仍需逐台 SSH 敲命令。Backplane 将这些底层物理硬件与运维能力收敛到一个**零外部数据库依赖的单文件服务端**中：

- **单文件交付**：前端静态资源通过 `go:embed` 直接打入 `backplaned` 二进制，无需额外部署 Nginx、MySQL 或 Redis。
- **反向隧道纳管**：被控节点 `bp-agent` 通过 **WebSocket + Yamux** 主动向 Master 建立多路复用反向长连接，无需被控机开放入站端口，轻松穿越 NAT 与防火墙。
- **深入硬件总线**：原生读取 Linux sysfs、PCIe 拓扑、NUMA 节点、NVMe Admin ioctl、MegaRAID / SmartPQI 控制器 ioctl、`smartctl`、`ipmitool` 与多种加速卡遥测接口，同时支持 `x86_64 (amd64)` 与 `ARM64 (arm64)` 异构集群。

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

## 二、目前已支持的功能

### 1. 集群概览与实时资产盘点
- 实时在线状态、节点心跳可用性条（近 24 分钟）、CPU / 内存 / Load 汇总与 WebSocket 实时事件推送。
- 集群硬件资产聚合统计（CPU、GPU/NPU 型号数量、主机架构、总内存与在线率）。
- 侧边栏支持节点状态列表一键直达与收起/展开折叠模式。

### 2. 单机硬件数字孪生画布（PCB 视图）
- 自动采集并绘制服务器内部 **系统主板（CPU / NUMA / 内存）→ 加速卡基板（GPU/NPU）→ I/O 与存储扩展（NIC / RAID / NVMe）→ 虚拟实例** 正交布线拓扑图。
- 支持拖拽自定义画布布局并持久化保存到 Master。
- 多厂商算力卡与互连识别：支持 **NVIDIA GPU**、**AMD ROCm**、**沐曦 MetaX（含 MetaXLink 拓扑）** 以及 Linux DRM 显卡节点。
- 虚拟化与容器感知：识别 **Proxmox VE**、**libvirt / KVM**、**Docker / containerd / Podman** 运行实例。

### 3. 磁盘管理、S.M.A.R.T. 体检与 RAID 阵列
- **挂载分区明细**：展示各分区挂载点、设备路径、文件系统类型、容量占用进度条，并反查底层归属物理盘或 RAID 阵列与实时温度区间。
- **物理硬盘与 S.M.A.R.T. 健康详情**：
  - **NVMe SSD**：内置 Linux `NVME_IOCTL_ADMIN_CMD` 零依赖原生直采（未安装 `smartctl` 也可读取温度、备用块比例、寿命已用、媒体错误、异常断电、累计读写量等）。
  - **SATA / SAS / MegaRAID 透传盘**：自动调用 `smartctl -x -j` 完整采集 ATA 属性表与 SAS 错误统计页（增长坏道表、不可纠正读/写/校验错误、扇区读写重试、ECC 纠错次数、SAS PHY 链路速率与误码、启停与磁头加载寿命上限）。
  - 统一呈现每项指标的**当前值、健康范围、告警阈值与健康状态标签**（健康 / 需关注 / 异常 / 参考）。
- **硬/软 RAID 阵列统一识别**：支持 **LSI / Broadcom MegaRAID**（原生 ioctl `CFG_READ` + 多控制器 + StorCLI）、**HPE / Microsemi SmartPQI**（BMIC ioctl）、Linux **`mdadm`**、**ZFS**、**Btrfs** 与 **LVM**。

### 4. 传感器与热力监控
- 实时采集 CPU、主板芯片组、硬盘、风扇、整机功耗与 GPU 温度/显存/功耗传感器数据。
- 提供实时趋势图表与按温度分级的色彩告警标识。

### 5. 全网拓扑与未纳管设备发现
- 结合 **LLDP**、**ARP 邻接表** 与 **CIDR 路由探测**，自动构建集群二/三层网络连接拓扑。
- 自动区分已纳管节点、交换机、路由器与局域网内未纳管主机，支持在界面上直接发起纳管引导。

### 6. BMC / IPMI 带外管理
- Agent 自动探测本机带外 BMC IP 与 MAC 地址。
- 支持在 Master 侧统一托管 BMC 凭据，提供带外电源控制（开机 / 关机 / 硬重启 / 定位灯）与带外状态查询。

### 7. 系统服务管理、进程监控与内核日志
- **systemd 服务管理**：支持检索、筛选与在线执行启动 / 停止 / 重启 / 重载（内置核心服务防误停保护），支持在线可视化向导编辑 Unit 配置文件。
- **实时进程与 I/O 监控**：按 PID、CPU%、RSS/MEM%、磁盘读写速率、网络收发速率排序，支持关联归属 `systemd` 服务一键跳转。
- **内核日志（dmesg）**：在线检索内核日志并高亮 MCE、PCIe AER、I/O Error、OOM 等硬件/系统异常告警。

### 8. APT 软件源管理与镜像换源
- 自动识别 Debian / Ubuntu 节点的传统 `sources.list` 与新版 DEB822（`.sources`）软件源配置。
- 支持一键预览并切换国内外主流镜像源、在线编辑/删除源文件、远程执行 `apt-get update`，并在更新失败时支持自动回滚保护。

### 9. 一键纳管与注册口令管理
- 控制台右上角提供「接入主机」向导，支持生成一次性或可复用的注册 Token。
- Master 内置 `GET /install-agent.sh` 与 `GET /downloads/bp-agent-linux-{amd64,arm64}`（附带 `.sha256` 校验接口），被控节点一条命令即可完成自动下载、校验、注册与 `systemd` 服务安装。

---

## 三、日后即将支持的功能（Roadmap）

- [ ] **告警中心与通知推送**：针对磁盘 S.M.A.R.T. 坏道/过温、RAID 降级、节点失联、内核硬件错误（MCE / PCIe AER）配置规则，支持 Webhook、飞书、钉钉、企业微信与邮件通知。
- [ ] **WebSSH 交互式终端与批量运维**：复用现有 Yamux 反向隧道在浏览器内直连节点 Shell（无需开放 SSH 端口），并支持按节点分组批量执行只读巡检或运维脚本。
- [ ] **账号认证、RBAC 权限与操作审计**：支持多用户登录鉴权、只读 / 运维 / 管理员角色隔离，以及电源操作、服务启停、换源等高危操作审计日志。
- [ ] **长周期时序数据与 Prometheus 集成**：扩展节点指标的长期持久化存储与历史回溯，提供标准 `/metrics` 接口对接 Prometheus / Grafana。
- [ ] **更多 Linux 发行版包源与固件基线**：扩展 `dnf / yum`（RHEL / Rocky / openEuler）软件源管理，以及 BIOS、BMC 固件与 GPU 驱动版本一致性核查。
- [ ] **Agent 控制台一键热升级**：在 Web 端向单台或全集群下发新版 `bp-agent` 升级指令，自动完成 SHA-256 校验与平滑重启。
- [ ] **容器化交付与官方 Release 制品**：提供多架构 `Dockerfile`、`docker-compose.yml` 与自动化构建发布流水线。

---

## 四、部署方式

### 环境要求

| 角色 | 最低要求 | 可选增强工具（未安装可自动降级） |
| --- | --- | --- |
| **编译环境** | Go `1.24+`、Node.js `20+`、`pnpm` | `make` |
| **Master (`backplaned`)** | Linux `amd64` / `arm64`（任意发行版） | Nginx / Caddy（用于 HTTPS 反代） |
| **Agent (`bp-agent`)** | Linux `amd64` / `arm64`，`root` 权限运行 | `smartmontools`（完整 SATA/SAS SMART）、`ipmitool`（BMC 探测）、`lldpd`（二层邻居）、`nvidia-smi` / `rocm-smi` / `mx-smi` |

---

### 方式一：源码一键编译（生成单文件二进制）

```bash
git clone https://git.itouc.cn/Backplane/backplane.git
cd backplane

# 1. 编译当前平台二进制（自动先构建 web 前端并嵌入 backplaned）
make build

# 2. 或一次性交叉编译 Linux 生产产物（输出到 bin/ 目录）
make build-linux
# 生成：
#   bin/backplaned-linux-amd64
#   bin/bp-agent-linux-amd64
#   bin/bp-agent-linux-arm64
```

如在 Windows 或无 `make` 环境下手动构建：

```bash
# 先构建前端静态资源到 web/dist
cd web && pnpm install && pnpm build && cd ..

# 再编译 Master 与多架构 Agent
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/backplaned-linux-amd64 ./cmd/backplaned
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/bp-agent-linux-amd64 ./cmd/bp-agent
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o bin/bp-agent-linux-arm64 ./cmd/bp-agent
```

---

### 方式二：Linux 生产环境部署 Master（`systemd` 托管）

1. **安装二进制并托管 Agent 下载包**（放置 `bp-agent-linux-*` 后，Master 即可自动提供 `/install-agent.sh` 与 `/downloads/` 一键接入能力）：

```bash
sudo install -m 0755 bin/backplaned-linux-amd64 /usr/local/bin/backplaned

# 托管 Agent 二进制（供一键接入脚本自动按架构下载）
sudo mkdir -p /var/lib/backplane/master/agents
sudo install -m 0755 bin/bp-agent-linux-amd64 /var/lib/backplane/master/agents/bp-agent-linux-amd64
sudo install -m 0755 bin/bp-agent-linux-arm64 /var/lib/backplane/master/agents/bp-agent-linux-arm64
```

2. **创建 `systemd` 服务 `/etc/systemd/system/backplaned.service`**：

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

3. **启动并查看初始注册 Token**：

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now backplaned
sudo journalctl -u backplaned -n 20 --no-pager
```

日志中会打印初始注册口令（`enrollment token`），同时访问 `http://<MASTER_IP>:18080` 即可打开 Web 控制台。

#### `backplaned` 启动参数说明

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `-listen` | `:8080` | HTTP / WebSocket 监听地址（如 `0.0.0.0:18080`） |
| `-data-dir` | `./data` | Master 状态与节点持久化目录（默认自动扫描 `<data-dir>/agents` 托管 Agent 包） |
| `-agent-bin-dir` | `""` | 可选：自定义 `bp-agent-linux-{amd64,arm64}` 托管目录 |
| `-token` | `""` | 可选：指定固定的初始注册口令（留空则自动随机生成） |
| `-reusable-token` | `true` | 初始口令是否允许被多台节点重复使用 |
| `-heartbeat-interval` | `5s` | 下发给 Agent 的默认心跳间隔 |
| `-heartbeat-timeout` | `15s` | 超过该时间未收到心跳则将节点标记为离线 |

---

### 方式三：被控节点一键脚本接入（推荐）

如果已经安装 Master ，则可在其 Web 控制台点击右上角 **「接入主机」** 获取注册 Token（或使用 Master 启动日志中的初始 Token），在任意目标 Linux 主机（支持 `x86_64` 与 `arm64`）上执行：

```bash
curl -fsSL http://<MASTER_IP>:18080/install-agent.sh | \
  sudo bash -s -- \
  --master http://<MASTER_IP>:18080 \
  --token <ENROLL_TOKEN>
```

脚本会自动完成：
1. 识别系统架构（`amd64` / `arm64`）；
2. 从 Master `/downloads/` 拉取对应 `bp-agent` 并校验 SHA-256；
3. 安装到 `/usr/local/bin/bp-agent` 并写入 `/etc/systemd/system/bp-agent.service`；
4. 自动启用服务并完成首次向 Master 注册上线。

---

### 方式四：被控节点手动 `systemd` 部署（离线 / 无托管场景）

若内网环境不通过 `/downloads/` 分发，可直接拷贝对应架构的 `bp-agent` 到目标机器：

```bash
# 按节点架构选择 amd64 或 arm64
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

启动服务：

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now bp-agent
sudo systemctl status bp-agent --no-pager
```

> 首次注册成功后，节点凭证会自动持久化保存在 `-state-dir` 中，后续重启无需重新注册。

#### `bp-agent` 启动参数说明

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `-master` | `http://127.0.0.1:8080` | Master 控制面地址（支持 `http://` 与 `https://`） |
| `-token` | `""` | 首次接入所需的注册口令（已注册节点重连时自动使用本地凭证） |
| `-state-dir` | `./data/agent` | 节点身份与凭证持久化目录 |
| `-heartbeat-interval` | `0` | 覆盖心跳间隔（`0` 表示遵循 Master 下发默认值） |

---

### 本地开发模式（前后端热更新）

开启 3 个终端分别运行 Master、Vite 前端开发服与本地 Agent：

```bash
# 终端 1：启动 Master（默认监听 :8080，日志输出初始 Token）
go run ./cmd/backplaned -listen :8080 -data-dir ./data/master

# 终端 2：启动前端 Vite 开发服（监听 :5173，自动代理 /api 与 WS 到 :8080）
cd web && pnpm install && pnpm dev

# 终端 3：启动本地 Agent 进行联调
go run ./cmd/bp-agent -master http://127.0.0.1:8080 -token <ENROLL_TOKEN> -state-dir ./data/agent
```

---

## 五、仓库结构与测试

```text
backplane/
├── cmd/
│   ├── backplaned/       # Master 控制平面入口（内嵌 web/dist）
│   └── bp-agent/         # 节点探针 Agent 入口
├── internal/
│   ├── agent/            # 注册、反向隧道、心跳、systemd、APT 源管理、远程指令执行
│   ├── hostinfo/         # 主机摘要、挂载分区与 IPMI/BMC 探测
│   ├── master/           # 状态存储、节点 Hub、HTTP/WS API、一键安装脚本与包分发
│   └── topology/         # PCIe/NUMA/GPU/NIC/RAID(MegaRAID/SmartPQI/ZFS/LVM)/SMART/网络拓扑采集
├── pkg/
│   ├── graph/            # 统一拓扑图数据结构（Node / Edge）
│   └── protocol/         # Master 与 Agent 通信协议与 WebSocket/Yamux 封装
├── web/                  # React 19 + TypeScript + Vite + Tailwind v4 前端工程与 go:embed
├── docs/                 # 品牌视觉素材（SVG Banner 等）
└── Makefile              # 构建、交叉编译、代码检查与测试入口
```

运行自动化测试与静态检查：

```bash
# Go 静态检查与竞态测试
go vet ./...
go test -count=1 -race ./...

# 前端单元测试、类型检查与生产构建
cd web
pnpm test
pnpm exec tsc -b
pnpm build
```
