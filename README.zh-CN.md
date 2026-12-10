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
  <img alt="Single Binary" src="https://img.shields.io/badge/Delivery-Single%20Binary-10B981?style=flat" />
</p>

<p><strong><a href="README.md">English</a> ｜ 简体中文</strong></p>

<a href="#主要功能">主要功能</a> ｜
<a href="#3d-硬件蓝图与数字孪生">3D 蓝图</a> ｜
<a href="#硬件与平台支持">硬件支持</a> ｜
<a href="#快速开始">快速开始</a> ｜
<a href="#路线图">路线图</a> ｜
<a href="#仓库结构与测试">仓库结构</a>

</div>

<br>

**Backplane** 是一款面向物理服务器、AI 算力节点与异构集群的**全栈硬件可视化与运维控制平台**。它支持以零外部数据库依赖的单文件方式开箱运行（亦可按需无损迁移至 **PostgreSQL / MySQL**），通过 **WebSocket + Yamux** 反向长连接纳管跨架构服务器与桌面终端，将单机 **2D PCB / 3D 官方机箱蓝图数字孪生**、多厂商 **GPU/NPU 卡间互联矩阵（HCCS / NVLink / MetaXLink / xGMI / PCIe）**、**AI 推理/训练服务监控**、RAID 与 S.M.A.R.T. 硬盘体检、全网连接发现、BMC 带外控制、**跨平台网页终端与可视化文件管理**统一收敛在一个现代 Web 控制台中。

---

## 主要功能

1. 🚀 **单文件开箱与外部数据库迁移**：默认通过 `go:embed` 内嵌前端且内置原子 JSON 存储，无需外部依赖；在系统设置中支持一键测试连接并无损双向迁移至 **PostgreSQL（`pgx`）** 或 **MySQL / MariaDB**，兼容 Linux / Windows / macOS 全平台 Agent 自动分发（`/install-agent.sh`、`/install-agent.ps1` 与 `/downloads/`）。
2. 🔌 **反向多路复用隧道**：`bp-agent` 主动通过 WebSocket + Yamux 反向连接 Master，被控机无需开放入站端口，支持 NAT / 内网环境与 Linux / Windows / macOS（`amd64` / `arm64`）异构节点。
3. 🧩 **2D 平面 + 3D 官方蓝图双模硬件数字孪生**：
   - **平面拓扑**：自动绘制 **系统主板（CPU / NUMA / 内存）→ 加速卡基板 → I/O 与存储扩展 → 虚拟实例** 正交布线图，支持拖拽排版持久化。
   - **3D 拓扑图（Three.js PBR）**：接入官方与社区维护的 [Backplane-Blueprint](https://git.itouc.cn/Backplane/Backplane-Blueprint) 蓝图库（未命中机型自动参数化生成），支持 360° 旋转/缩放/平移、`透视机壳 / 开盖内部 / 合盖外观`切换、精准丝印标注、前盘位/风扇墙/内存/CPU/GPU 热力与 3D 互联光路联动、UID 定位灯闪烁以及点击硬件检视详情。
4. ⚡ **全厂商卡间互联矩阵与链路健康**：统一呈现华为昇腾 **HCCS**、NVIDIA **NVLink / PCIe**、沐曦 **MetaXLink / PCIe** 与 AMD **xGMI** 的 N×N 互联拓扑矩阵，展示活跃链路数、规格（如 `Gen4 x16`、`25.8 GB/s/L`）、单/双向带宽、累计或实时 TX/RX 流量与重试/错误计数。
5. 🤖 **AI 服务与算力监控（按需显隐）**：自动探测节点上的 **vLLM、SGLang、Ollama、llama.cpp、Xinference、ComfyUI、Triton、PD Router** 推理服务与训练任务（含 GPU/NPU 显存、吞吐与近 30 分钟趋势），支持自定义端点注册；仅在检测到 AI 服务或活跃计算进程时在节点中显示 **AI 服务** 导航。
6. 💾 **磁盘管理、S.M.A.R.T. 与 RAID 阵列**：展示各挂载分区容量、底层归属硬盘及实时温度；支持 NVMe 原生 Admin ioctl 直采与 `smartctl -x` 完整 SATA / SAS / MegaRAID 透传体检，统一汇总健康范围、告警阈值与阵列状态。
7. 🌐 **全网拓扑与未纳管发现**：融合 LLDP、ARP 邻接表与 CIDR 路由探测自动绘制二/三层网络拓扑，识别交换机、路由器与局域网未纳管主机并支持一键引导接入。
8. 🖥️ **BMC / IPMI 带外管理与固件基线**：自动发现本机 BMC IP / MAC 并托管凭据，支持远程开机、关机、硬重启、定位灯及 **固件与 GPU 驱动版本基线** 核查对齐。
9. ⚙️ **服务管理、进程监控与内核日志**：支持 `systemd` 服务启停/重启/重载（带核心服务防误停保护）、Unit 配置可视化编辑、进程 CPU / 内存 / 磁盘 IO / 网络速率排序，以及 `dmesg` 硬件异常告警高亮。
10. 📦 **多发行版软件源管理**：支持 APT（传统 `sources.list` 与 DEB822 `.sources`）、DNF / YUM、Pacman、APK 和 Zypper，提供镜像切换预览、配置编辑、软件源刷新与回滚。
11. 🌐 **Web/中间件服务监控与总览**：自动识别 Nginx / Apache / PHP-FPM / MySQL / Tomcat 等常见服务进程与健康度，`GET /api/v1/webservices/overview` 一次聚合全集群 Web/中间件状态（凭据永不出 Master）。
12. 🔬 **综合性能瓶颈诊断**：深入 CPU 每核 8 维时间片热力图、软中断（/proc/softirqs）与 PSI 压力分析，内置规则诊断引擎输出 CPU / 磁盘 IO / 内存 / 网络 / Web 服务分类分级瓶颈结论，并实时判定块设备 IO 饱和告警。
13. 📢 **统一告警中心与多渠道推送**：集中评估温度、RAID 降级、失联与内核异常等告警，支持 S.M.A.R.T. 坏道、物理盘过温、MCE 与 PCIe AER 专项规则，支持通用 Webhook、飞书、钉钉、Slack、企业微信与邮件通知。
14. 🗂️ **节点分组、审计与安全认证**：支持节点自定义分组、分组批量巡检与级联删除；内置三角色 RBAC 控制台认证（`只读` / `运维` / `管理员`）及关键写操作全程审计留痕。
15. 📦 **容器与 VM 运行时管控**：支持 Docker / Podman / LXC 容器与 QEMU / KVM 虚拟机引擎状态、实例查看、启停/重启控制及实时日志抽屉。
16. 💻 **跨平台浏览器终端与可视化文件管理**：
    - **运维终端**：免开放 SSH 访问 Linux 宿主机、LXC / Docker / Podman 容器，原生支持 Windows（**CMD / PowerShell 切换**）与 macOS 交互终端。
    - **文件管理**：流式大文件上传下载、点击列头排序、集成 CodeMirror 6 多语言高亮编辑器（支持 **常规 / Vim** 模式）；Linux 支持图形化 `chmod / chown` 归属与权限设置，Windows 独立支持 **NTFS ACL 显式规则、继承开关、所有者与 DOS 属性（R/H/S/A）** 管理。
17. 🛠️ **系统设置、动态探测调度与集群在线自更新**：支持在线热调心跳/拓扑/AI/告警采集间隔并实时广播至全部在线 Agent；支持 `latest / stable` 发行通道切换检查、Master 一键平滑重启/升级及所选在线 Agent 批量 SHA-256 校验自更新；同步提供 `/metrics` Prometheus 7 天指标留存与抓取端点。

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

## 3D 硬件蓝图与数字孪生

Backplane 与独立蓝图仓库 [**Backplane-Blueprint**](https://git.itouc.cn/Backplane/Backplane-Blueprint) 深度集成，以 **设备大类 → 品牌 → 机型** 的结构化规范（Schema v1.1 + 可选 `.glb` 外壳）描述真实机箱与主板图纸：

- **首批内置及远端同步机型（5 品牌 / 8 款机型）**：Dell `PowerEdge R730` / `R740`、HPE `ProLiant DL380 Gen10`、Inspur `NF5280M5` / `NF5288M5` / `NF5468M6`、HuaKun `AT3500 G3 (Atlas 800 9000)`、Enginetech `EG520-G30`。
- **图纸级精细建模**：依据官方硬件手册校准左右挂耳（含 Dell 蓝光 LCD 屏与电源/VGA/USB）、带盘位编号与协议标签的前部盘托、中空 7 叶风墙模组、铜热管铝鳍片 CPU 散热器、带通道丝印与配色卡扣的 DIMM 槽、1536×1536 铜箔阻焊与白字丝印 PCB 贴图（PCH / PERC / M.2 / OCP / CMOS / PCIe Riser）、后置 IEC C14 + U 型拉手冗余电源及全厂商互联光路。
- **实时同步与参数化兜底**：管理员可在控制台 3D 视图点击 **「同步蓝图库」** 直接从 Git 归档拉取最新蓝图并缓存；未收录机型或虚拟机自动依据 SMBIOS 与拓扑图生成参数化 3D 模型。

---

## 硬件与平台支持

| 类别 | 已支持能力 | 说明 |
| --- | --- | --- |
| **加速卡（GPU / NPU）** | 华为昇腾（`npu-smi` + HCCS）、NVIDIA（`nvidia-smi` + NVLink + PCIe）、沐曦 MetaX（`mx-smi` + MetaXLink）、AMD ROCm、Linux DRM | 自动识别多卡拓扑、互联矩阵与带宽/错误、温度、显存、功耗与驱动版本 |
| **硬件 RAID** | LSI / Broadcom MegaRAID（原生 ioctl + 多卡 + StorCLI）、HPE / Microsemi SmartPQI（BMIC ioctl） | 无需强制安装厂商 CLI 即可采集阵列与成员盘 |
| **软件存储 / 卷管理** | Linux `mdadm`、ZFS、Btrfs、LVM | 自动反查分区底层物理硬盘与阵列归属 |
| **硬盘 S.M.A.R.T.** | NVMe（原生 ioctl 直采 + `smartctl`）、ATA/SATA、SAS/SCSI、MegaRAID 透传盘 | 含读/写/校验错误、坏道表、温度、寿命与 PHY 误码 |
| **虚拟化与容器** | Proxmox VE（LXC / QEMU）、libvirt / KVM、Docker、containerd、Podman | 支持在拓扑、运行时与网页终端/文件管理中直接操作实例 |
| **网络与带外** | LLDP、ARP、CIDR 路由探测、IPMI / Redfish（`ipmitool`） | 自动发现邻居设备、BMC 带外口及固件清单 |
| **操作系统与架构** | Master：Linux `amd64` / `arm64`<br>Agent：Linux / Windows / macOS（`amd64` / `arm64`） | Master 同时托管 6 平台 Agent 二进制包与一键接入脚本；Windows 支持原生服务运行与 NTFS ACL 管理 |

---

## 快速开始

仓库的 Gitea 工作流配置了 `main` 分支的滚动 `latest` 和 `v*` 标签的版本发布，构建多平台二进制文件并附带 SHA-256 校验文件。

### 环境要求

| 角色 | 最低要求 | 可选增强工具（未安装可自动降级） |
| --- | --- | --- |
| **源码编译** | Go `1.24+`、Node.js `20+`（自带 `npm`） | `make` |
| **Master (`backplaned`)** | Linux `amd64` / `arm64` | — |
| **Agent (`bp-agent`)** | Linux `amd64` / `arm64`（`root` 运行）、Windows / macOS | `smartmontools`、`ipmitool`、`lldpd`、`nvidia-smi` / `rocm-smi` / `mx-smi` / `npu-smi` |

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
cd web && npm install && npm run build && cd ..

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
| `-agent-bin-dir` | `""` | 自定义 `bp-agent-*` 托管目录 |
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

脚本会自动完成架构识别、从 Master 下载 `bp-agent` 并校验 SHA-256、安装 `/etc/systemd/system/bp-agent.service` 并启动上线。Windows 节点亦可使用 `/install-agent.ps1` 一键安装并注册为系统服务。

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
cd web && npm install && npm run dev

# 终端 3：启动本地 Agent 联调
go run ./cmd/bp-agent -master http://127.0.0.1:8080 -token <ENROLL_TOKEN> -state-dir ./data/agent
```

### 控制台角色

| 角色 | 权限 |
| --- | --- |
| 只读 | 查看拓扑、3D 蓝图、指标、服务状态与告警。 |
| 运维 | 另可执行分组巡检、启停服务和运行时实例、编辑节点元数据及确认告警。 |
| 管理员 | 管理账号、系统设置、蓝图同步、数据库迁移、接入令牌、凭据与通知配置，可访问审计、终端及节点文件。 |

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

### 已完成里程碑
- [x] **补充硬件告警规则与通知渠道**：支持 S.M.A.R.T. 坏道、硬盘过温、MCE / PCIe AER 专项规则，以及企业微信与邮件通知。
- [x] **分组批量运维**：在集群总览按组执行服务、磁盘和内核日志巡检，逐台查看结果。
- [x] **多用户认证与 RBAC**：提供三种控制台角色及账号管理，操作审计记录操作者账号。
- [x] **长期指标保留与 Prometheus 集成**：默认保存 7 天的节点指标，提供 `/metrics` 实时采集，并支持在系统设置中调整 SQL 存储保留期。
- [x] **固件与驱动版本基线**：在「固件与驱动」中核查 BIOS、BMC 固件和 GPU 驱动版本。管理员可将在线节点上报的版本设为同型号设备的基线。
- [x] **Agent 与 Master 控制台热升级 & 系统设置**：支持 `latest / stable` 更新检查、Master 平滑重启与在线升级、批量 SHA-256 校验下发 Agent 自更新、运行间隔热调整与实时广播，以及 **PostgreSQL / MySQL** 外部数据库自动迁移。
- [x] **AI 推理与训练服务监控**：自动探测主流推理/训练框架，关联 GPU/NPU 显存、吞吐与近 30 分钟趋势，并支持节点导航按需自动显隐。
- [x] **全厂商卡间互联矩阵与 3D 硬件蓝图**：统一呈现昇腾 HCCS / NVIDIA NVLink / MetaX / xGMI 互联矩阵与链路健康；上线 Three.js PBR 3D 服务器数字孪生与 [Backplane-Blueprint](https://git.itouc.cn/Backplane/Backplane-Blueprint) 远端同步。
- [x] **跨平台终端与可视化文件管理**：支持 Linux / Windows（CMD & PowerShell、NTFS ACL）/ macOS 与 LXC / Docker / Podman 文件浏览、CodeMirror 6（常规/Vim）编辑及流式传输。

### 规划中
- [ ] **容器化部署**：提供支持多架构的 `Dockerfile` 和 `docker-compose.yml`。
- [ ] **扩展 3D 蓝图库覆盖**：持续补充更多 OEM 服务器、交换机与存储阵列机型蓝图及 `.glb` 精模资源。
- [ ] **KVM 虚拟机控制台扩展**：以独立扩展模块形式提供轻量 VNC / 串口控制台接入。

---

## 仓库结构与测试

```text
backplane/
├── cmd/
│   ├── backplaned/                # Master 控制平面入口（内嵌 web/dist）
│   └── bp-agent/                  # 跨平台节点探针 Agent 入口（含 Windows SCM 支持）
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
├── docs/                          # 品牌视觉素材（SVG Banner 等）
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
