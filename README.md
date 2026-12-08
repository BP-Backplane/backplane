<p align="center">
  <img src="docs/brand-banner.svg" alt="Backplane" width="360" />
</p>

<p align="center">
  <strong>轻量级服务器硬件与集群运维面板</strong>
</p>

<p align="center">
  <img alt="Go" src="https://img.shields.io/badge/Go-1.24+-00ADD8?style=flat-square&logo=go&logoColor=white" />
  <img alt="React" src="https://img.shields.io/badge/Frontend-React%2019%20%2B%20Tailwind%20v4-38BDF8?style=flat-square&logo=react&logoColor=white" />
  <img alt="Arch" src="https://img.shields.io/badge/Agent-Linux%20%7C%20macOS%20%7C%20Windows%20%C3%97%20amd64%20%7C%20arm64-6366F1?style=flat-square" />
  <img alt="BMC" src="https://img.shields.io/badge/BMC-Redfish%20%7C%20IPMI%20%7C%20SNMP-F59E0B?style=flat-square" />
  <img alt="Deploy" src="https://img.shields.io/badge/Delivery-Single%20Binary-10B981?style=flat-square" />
</p>

---

## 一、项目介绍

**Backplane** 是一款面向物理服务器与算力集群的**轻量级硬件可视化与运维控制面板**。

传统的服务器监控往往只停留在 CPU/内存曲线层面，排查 PCIe 链路降速、NUMA 亲和性、RAID 成员盘隐性坏道、SAS/NVMe 过温、BMC 带外异常或机房二层连接时仍需逐台 SSH 敲命令。Backplane 将这些底层物理硬件与运维能力收敛到一个**零外部数据库依赖的单文件服务端**中：

- **单文件交付**：前端静态资源通过 `go:embed` 直接打入 `backplaned` 二进制，无需额外部署 Nginx、MySQL 或 Redis。
- **反向隧道纳管**：被控节点 `bp-agent` 通过 **WebSocket + Yamux** 主动向 Master 建立多路复用反向长连接，无需被控机开放入站端口，轻松穿越 NAT 与防火墙。
- **深入硬件总线**：原生读取 Linux sysfs、PCIe 拓扑、NUMA 节点、NVMe Admin ioctl、MegaRAID / SmartPQI 控制器 ioctl、`smartctl`、`ipmitool` 与多种加速卡遥测接口，支持 `x86_64 (amd64)` 与 `ARM64 (arm64)` 异构集群（硬件深度采集目前以 Linux 为基线，macOS / Windows 先提供主机摘要、服务、日志与反向隧道能力）。
- **跨平台 Agent 与带外代理**：`bp-agent` 覆盖 **Linux (systemd / OpenRC / SysVinit)**、**macOS (launchd)**、**Windows (SCM)** 三大平台 × `amd64/arm64` 六种组合，且全部 `CGO_ENABLED=0` 纯标准库编译。BMC 带外指令统一由 Master 挑选**在线节点做探测/电源代理**下发（Redfish 只走 HTTPS，绝不降级明文），因此无需为带外网络开放任何入站端口。

### 系统架构

```text
                    HTTP API + 实时 WS 事件流
  ┌───────────────────┐ ◀───────────────────────▶ ┌──────────────────────────────────┐
  │    Web 控制台      │                           │       backplaned (Master)        │
  │ React 19 + Vite   │                           │ 状态存储·内嵌前端·Agent分发·BMC代理 │
  └───────────────────┘                           └──────────┬─────────────┬─────────┘
                                                             │             │
                              WebSocket + Yamux 反向隧道      │             │ 带外 Redfish / IPMI / SNMP
                        ┌────────────────────────────────────┘             ▼
                        ▼                                        ┌───────────────────┐
  ┌────────────────────────────────────────────────────┐         │  BMC / iDRAC /    │
  │ bp-agent  ·  Linux (systemd/OpenRC) · macOS (launchd) │         │   iLO / iBMC     │
  │             ·  Windows (SCM)   ·  amd64 / arm64     │         └───────────────────┘
  │ 硬件拓扑 · SMART · RAID · 服务管理 · 内核日志 · APT  │
  └────────────────────────────────────────────────────┘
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

### 6. BMC / IPMI / Redfish 带外管理
- **本机带外探测**：Agent 在 Linux 上通过 `ipmitool` 自动发现本机 BMC IP 与 MAC 地址（非 Linux 平台优雅降级，不报错）。
- **Redfish 只读采集**：经在线节点代理拉取 BMC 机型、序列号、BIOS 版本、健康状态、CPU/内存规模、电源状态与功耗（W），以及**温度传感器与机箱风扇转速（RPM）**列表。
- **认证链兼容国产固件**：优先 Redfish Session 登录（`X-Auth-Token`，适配大量华为 iBMC / 浪潮 ISBMC 禁用 BasicAuth 的固件），失败自动回退 HTTP Basic Auth 并在结束时清理会话；Redfish 强制 HTTPS，禁止明文降级。
- **批量巡检**：`POST /api/v1/bmc/probe-batch` 支持单批最多 64 个 IP、并发上限 8，前端自动去重分批并展示「已探测/总数」进度；失败原因归一化分类为**超时 / 认证失败(401·403) / 不可达 / TLS 异常 / 未知**并附排查建议。
- **凭据托管**：支持按 IP 保存独立凭据，并可设置**默认 Redfish 只读凭据**供未单独配置的 BMC 继承（`PUT /api/v1/bmc/credentials`）。
- **带外电源控制**：`POST /api/v1/bmc/power` 下发 `on / off / cycle`，自动读取固件 `ResetType@Redfish.AllowableValues` 并挑选最佳语义（无声明时回退 `On / ForceOff / ForceRestart`）；UI 默认只读，需显式打开「危险操作」开关，`off/cycle` 还必须二次输入目标 IP 确认。
- **定位灯（UID）**：对纳管节点下发 `chassis_identify`，点亮服务器面板定位灯 15 秒。
- **SNMPv2c 网络设备巡检**：纯 Go BER 编解码实现 MIB-II `sysUpTime / ifTable` 只读查询，优先 `ifHighSpeed` 避免 32 位 `ifSpeed` 饱和假速率，用于交换机/路由器链路状态。

### 7. 跨平台系统服务管理、进程监控与内核日志
- **能力驱动的服务管理**：Agent 上报 `service_manager`（`systemd` / `openrc` / `launchd` / `scm` / `unsupported`）与 `platform_supported`、`capabilities` 能力表，前端按能力开关渲染可用操作，平台不支持时展示明确横幅而非伪造空列表。
  - **Linux systemd**：检索筛选 + 启动 / 停止 / 重启 / 重载 + 开机自启启停 + **Unit 文件在线可视化编辑向导**（写入前校验、原子落盘、失败自动回滚）。
  - **Linux OpenRC**：`rc-service / rc-status / /etc/init.d` 快照与启停、默认运行级管理（Alpine / Gentoo 等）。
  - **macOS launchd**：`launchctl list/print` 合并双域（system 与 `gui/<uid>`）快照，`kickstart / bootout / bootstrap` 控制，`plutil` 改写 plist `Disabled` 实现启用/禁用；SIP 只读的 `/System/...` plist 禁止任何改写。
  - **Windows SCM**：`Get-CimInstance Win32_Service` 快照与 `sc.exe` 启停及启动类型（`auto / demand / disabled`）切换，事件日志读取；`start/stop/restart` 走轻量 `sc.exe`，避开 PowerShell 启动开销。
- **核心服务防误停保护**：`bp-agent / backplaned / cn.itouc.backplane.bp-agent` 等核心单元在三端策略中均**禁止停止与禁用，仅允许重启**，且重启以异步分离方式触发，保证 Yamux 响应帧先写回再退出；前端对拦截原因给出友好文案。
- **实时进程与 I/O 监控**：按 PID、CPU%、RSS/MEM%、磁盘读写速率、网络收发速率、TCP 连接数排序，支持关联归属服务一键跳转（Windows 端口经 `netstat -ano` 采集，无外部依赖）；服务日志按平台能力开放（OpenRC 无 journal 时明确提示而非空结果）。
- **跨平台内核/系统日志**：
  - Linux：`dmesg` 与 `journal-k` 双来源，Master 下发 `tail_anchor` 锚点仅回传增量行，落盘前经 KMP 去重合并，**仅当内容真变化或归档文件缺失时才写盘**。
  - macOS：`log show --style ndjson` 内核谓词过滤（无 dmesg 系统调用面时回退 `dmesg`），最旧优先排序保证尾部最新。
  - Windows：`Get-WinEvent` 过滤 `Microsoft-Windows-Kernel-*`、`WHEA-Logger` 及 `disk / Ntfs / Tcpip / volmgr / ACPI` 等关键驱动；等级以数值 `Level` 映射，**中文/本地化 Windows 下 crit/err/warn 分类依旧稳定**。
  - 前端按节点 OS 自动识别日志家族并按 `source` 分色，支持等级筛选、关键字检索、自动滚动与 MCE / PCIe AER / I/O Error / OOM 等硬件异常高亮。

### 8. APT 软件源管理与镜像换源（Linux）
- 自动识别 Debian / Ubuntu 节点的传统 `sources.list` 与新版 DEB822（`.sources`）软件源配置。
- 支持一键预览并切换国内外主流镜像源、在线编辑/删除源文件、远程执行 `apt-get update`，并在更新失败时支持自动回滚保护。

### 9. 一键纳管与注册口令管理（全平台）
- 控制台右上角提供「接入主机」向导，支持生成一次性或可复用的注册 Token，并按 **Linux / macOS / Windows** 三个 Tab 输出对应的一键命令（Token 经 POSIX / PowerShell 单引号转义，防命令注入）。
- Master 内置安装脚本与制品分发端点：
  - `GET /install-agent.sh`：Linux / macOS 通用脚本，`uname` 自动识别平台与架构（`x86_64|amd64`、`aarch64|arm64`），`curl` 缺失时回退 `wget`。
  - `GET /install-agent.ps1`：Windows 脚本，管理员权限自检 → `PROCESSOR_ARCHITECTURE` 识别 → `Get-FileHash` 校验 → `bp-agent.exe -install-service` 注册 SCM 服务并启动。
  - `GET /downloads/bp-agent-{linux,darwin,windows}-{amd64,arm64}[.exe]`，同名 `+ .sha256` 返回校验和；仅 Linux 兼容旧命名 `bp-agent-linux-*` 保证升级平滑，macOS/Windows 严禁回退 Linux 旧名。
- 服务守护自动适配：Linux 有 systemd 则装 `bp-agent.service`，无 systemd 则注册 **OpenRC** `/etc/init.d/bp-agent`，两者皆无则下发 SysVinit 封装并提示前台调试命令；macOS 注册系统级 **LaunchDaemon**（`cn.itouc.backplane.bp-agent`，`RunAtLoad + KeepAlive`，日志 `/var/log/bp-agent.log`）；Windows 安装 **SCM 服务** `bp-agent`。每步均带安装后健康校验与失败排查提示。
- Windows 服务运行模式：`bp-agent.exe -service` 挂到 SCM 控制调度器，被 `StartServiceCtrlDispatcherW` 拒绝（`ERROR_INVALID_PARAMETER 87` / `ERROR_SERVICE_NOT_ACTIVE 1062`）时自动回退为前台信号模式，便于手工调试；`-install-service` / `-uninstall-service` 可命令行自助装卸。

---

## 三、日后即将支持的功能（Roadmap）

- [ ] **告警中心与通知推送**：针对磁盘 S.M.A.R.T. 坏道/过温、RAID 降级、节点失联、内核硬件错误（MCE / PCIe AER）、BMC 巡检失败（认证失败 / 不可达）配置规则，支持 Webhook、飞书、钉钉、企业微信与邮件通知。
- [ ] **WebSSH 交互式终端与批量运维**：复用现有 Yamux 反向隧道在浏览器内直连节点 Shell（无需开放 SSH 端口），并支持按节点分组批量执行只读巡检或运维脚本。
- [ ] **账号认证、RBAC 权限与操作审计**：支持多用户登录鉴权、只读 / 运维 / 管理员角色隔离，以及电源操作、服务启停、换源等高危操作审计日志。
- [ ] **长周期时序数据与 Prometheus 集成**：扩展节点指标的长期持久化存储与历史回溯，提供标准 `/metrics` 接口对接 Prometheus / Grafana。
- [ ] **更多 Linux 发行版包源与固件基线**：扩展 `dnf / yum`（RHEL / Rocky / openEuler）与 `winget / Chocolatey` 软件源管理，以及 BIOS、BMC 固件与 GPU 驱动版本一致性核查。
- [ ] **Windows / macOS 深度硬件采集**：补齐 Windows 上基于 PowerShell 性能计数器的细粒度 CPU / 吞吐 / 存储采集（当前仅开机时长与内存占用），以及 macOS `system_profiler / ioreg` 级 PCIe 与 NVMe 遥测。
- [ ] **Agent 控制台一键热升级**：在 Web 端向单台或全集群下发新版 `bp-agent` 升级指令，自动完成 SHA-256 校验与平滑重启（Windows 需先 `Stop-Service` 替换二进制再拉起）。
- [ ] **容器化交付与官方 Release 制品**：提供多架构 `Dockerfile`、`docker-compose.yml` 与覆盖六平台 Agent 矩阵的自动化构建发布流水线。

---

## 四、部署方式

### 环境要求

| 角色 | 最低要求 | 可选增强工具（未安装可自动降级） |
| --- | --- | --- |
| **编译环境** | Go `1.24+`、Node.js `20+`、`pnpm` | `make` |
| **Master (`backplaned`)** | Linux `amd64` / `arm64`（任意发行版） | Nginx / Caddy（用于 HTTPS 反代） |
| **Agent (`bp-agent`)** | Linux / macOS / Windows 的 `amd64` / `arm64`；Linux 与 macOS 需 `root`（或等价提权），Windows 需管理员 | Linux：`smartmontools`（完整 SATA/SAS SMART）、`ipmitool`（BMC 探测）、`lldpd`（二层邻居）、`nvidia-smi` / `rocm-smi` / `mx-smi`；Windows：`sc.exe` / `powershell`（系统自带） |

> Master 与 Web 控制台仅构建于 Linux；`bp-agent` 提供 **{linux, darwin, windows} × {amd64, arm64}** 六平台纯标准库（`CGO_ENABLED=0`）二进制。
> Windows / macOS Agent 的服务管理与主机采集为「尽力而为」模式：缺失的系统工具只降级不报错，且平台不支持的操作会在界面上明确提示。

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

# 3. 或交叉编译全平台 Agent 矩阵（六平台，不构建 web 前端）
make build-all-platforms
# 生成（示例）：
#   bin/backplaned-linux-amd64
#   bin/bp-agent-{linux,darwin,windows}-{amd64,arm64}[.exe]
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
sudo install -m 0755 bin/bp-agent-linux-amd64    /var/lib/backplane/master/agents/
sudo install -m 0755 bin/bp-agent-linux-arm64    /var/lib/backplane/master/agents/
sudo install -m 0755 bin/bp-agent-darwin-arm64   /var/lib/backplane/master/agents/
sudo install -m 0755 bin/bp-agent-windows-amd64.exe /var/lib/backplane/master/agents/
# 每个二进制可额外放一份同名 .sha256（内容 "<hash>  <文件名>"），缺失时 Master 会实时计算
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
| `-agent-bin-dir` | `""` | 可选：自定义 Agent 二进制托管目录（默认 `<data-dir>/agents`，兼扫 `/var/lib/backplane/master/agents`、`/usr/local/share/backplane/agents`） |
| `-token` | `""` | 可选：指定固定的初始注册口令（留空则自动随机生成） |
| `-reusable-token` | `true` | 初始口令是否允许被多台节点重复使用 |
| `-heartbeat-interval` | `5s` | 下发给 Agent 的默认心跳间隔 |
| `-heartbeat-timeout` | `15s` | 超过该时间未收到心跳则将节点标记为离线 |

---

### 方式三：被控节点一键脚本接入（推荐）

已安装 Master 时，可在其 Web 控制台点击右上角 **「接入主机」** 获取注册 Token（或使用 Master 启动日志中的初始 Token）。

**Linux / macOS 节点**（脚本按 `uname` 自动区分平台，支持 `x86_64|amd64` 与 `aarch64|arm64`）：

```bash
curl -fsSL http://<MASTER_IP>:18080/install-agent.sh -o /tmp/install-agent.sh && \
  sudo bash /tmp/install-agent.sh \
  --master http://<MASTER_IP>:18080 \
  --token <ENROLL_TOKEN>
```

> 控制台与 README 均推荐「先下载到文件再执行」：`curl ... | bash` 的 `sudo bash -s --` 参数无法安全携带未受信的 Token。

**Windows 节点**（需以**管理员身份**运行 PowerShell）：

```powershell
irm http://<MASTER_IP>:18080/install-agent.ps1 -OutFile "$env:TEMP\install-agent.ps1"
powershell -ExecutionPolicy Bypass -File "$env:TEMP\install-agent.ps1" -Master http://<MASTER_IP>:18080 -Token <ENROLL_TOKEN>
# 可选：-StateDir 自定义数据目录（默认 C:\ProgramData\Backplane\agent）
```

脚本会自动完成：
1. 识别操作系统与架构（`linux|darwin`、`amd64|arm64`，不支持的组合直接拒装）；
2. 从 Master `/downloads/` 拉取对应 `bp-agent-{os}-{arch}` 与 `.sha256` 并校验（Linux 用 `sha256sum`，macOS 用 `shasum -a 256`，Windows 用 `Get-FileHash`）；
3. 安装二进制（Linux/macOS：`/usr/local/bin/bp-agent`；Windows：`%ProgramFiles%\Backplane\bp-agent.exe`）；
4. 注册并启动服务守护：**systemd** → **OpenRC** → SysVinit（Linux）/ **LaunchDaemon**（macOS）/ **SCM 服务**（Windows），并做安装后健康校验；
5. 完成首次向 Master 注册上线。

---

### 方式四：被控节点手动服务部署（离线 / 无托管场景）

若内网环境不通过 `/downloads/` 分发，可直接拷贝对应平台的 `bp-agent` 到目标机器。

#### Linux（`systemd`）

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

> 无 `systemd` 的 Linux（Alpine / Gentoo 等）可直接使用 `/etc/init.d/bp-agent` + `rc-update add bp-agent default`（OpenRC）；一键脚本已自动处理该分支。

#### macOS（`launchd`）

```bash
sudo install -m 0755 bp-agent-darwin-arm64 /usr/local/bin/bp-agent
sudo mkdir -p /var/lib/backplane/agent
sudo tee /Library/LaunchDaemons/cn.itouc.backplane.bp-agent.plist >/dev/null <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>cn.itouc.backplane.bp-agent</string>
  <key>ProgramArguments</key>
  <array>
    <string>/usr/local/bin/bp-agent</string>
    <string>-master</string><string>http://&lt;MASTER_IP&gt;:18080</string>
    <string>-token</string><string>&lt;ENROLL_TOKEN&gt;</string>
    <string>-state-dir</string><string>/var/lib/backplane/agent</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardOutPath</key><string>/var/log/bp-agent.log</string>
  <key>StandardErrorPath</key><string>/var/log/bp-agent.log</string>
</dict>
</plist>
EOF
sudo launchctl bootstrap system /Library/LaunchDaemons/cn.itouc.backplane.bp-agent.plist
```

#### Windows（SCM 服务）

```powershell
# 管理员 PowerShell
New-Item -ItemType Directory -Force -Path $env:ProgramFiles\Backplane | Out-Null
Copy-Item .\bp-agent-windows-amd64.exe $env:ProgramFiles\Backplane\bp-agent.exe -Force

# 注册并启动服务（数据目录默认 C:\ProgramData\Backplane\agent）
& $env:ProgramFiles\Backplane\bp-agent.exe -install-service -master http://<MASTER_IP>:18080 -token <ENROLL_TOKEN>
Start-Service bp-agent

# 卸载服务
# & $env:ProgramFiles\Backplane\bp-agent.exe -uninstall-service
```

> 首次注册成功后，节点凭证会自动持久化保存在 `-state-dir` 中（Windows 默认 `C:\ProgramData\Backplane\agent`），后续重启无需重新注册。

#### `bp-agent` 启动参数说明

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `-master` | `http://127.0.0.1:8080` | Master 控制面地址（支持 `http://` 与 `https://`） |
| `-token` | `""` | 首次接入所需的注册口令（已注册节点重连时自动使用本地凭证） |
| `-state-dir` | 平台相关 | 节点身份与凭证持久化目录：Windows 为 `C:\ProgramData\Backplane\agent`（依次回退 `ProgramData` 环境变量、`%LOCALAPPDATA%`），其他平台为安装脚本指定的路径 |
| `-heartbeat-interval` | `0` | 覆盖心跳间隔（`0` 表示遵循 Master 下发默认值） |
| `-service` | `false` | **仅 Windows**：挂到 SCM 控制调度器运行（由服务自身调用）；非 SCM 启动时自动回退前台信号模式 |
| `-install-service` | `false` | **仅 Windows**：注册为 SCM 服务 `bp-agent` 后退出 |
| `-uninstall-service` | `false` | **仅 Windows**：移除 SCM 服务 `bp-agent` 后退出 |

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
│   └── bp-agent/         # 节点探针 Agent 入口（含 Windows SCM 服务注册与调度回退）
├── internal/
│   ├── agent/            # 反向隧道、心跳、指令分发；跨平台服务管理（systemd/OpenRC/launchd/SCM）、
│   │                    #   跨平台内核日志采集、BMC 电源/探测代理、APT 源管理
│   ├── hostinfo/         # 主机摘要、挂载分区与 IPMI/BMC 探测（linux / darwin / windows 分平台实现）
│   ├── master/           # 状态存储、节点 Hub、HTTP/WS API、BMC 代理/电源、一键安装脚本与全平台包分发
│   └── topology/         # PCIe/NUMA/GPU/NIC/RAID(MegaRAID/SmartPQI/ZFS/LVM)/SMART、网络拓扑、
│                        #   Redfish 客户端与纯 Go SNMPv2c 采集
├── pkg/
│   ├── graph/            # 统一拓扑图数据结构（Node / Edge）
│   └── protocol/         # Master 与 Agent 通信协议（含 BMC 批量探测/电源契约）与 WebSocket/Yamux 封装
├── web/                  # React 19 + TypeScript + Vite + Tailwind v4 前端工程与 go:embed
│   └── src/utils/        # 跳平台纯函数层：BMC 批量探测、服务能力表、内核日志归一、安装命令构造（均带单测）
├── docs/                 # 品牌视觉素材（SVG Banner 等）
└── Makefile              # 构建、六平台交叉编译（build-all-platforms）、静态检查与测试入口
```

> 跨平台模块统一采用「**注册式指令分发 + 解析器无 build tag**」结构：`internal/agent/registerCommand` 按平台注册实现，
> 而解析/策略层（`service_darwin_parse.go`、`service_windows_parse.go`、`service_openrc_parse.go`、`kernellog_parse.go`）不带平台标签，
> 因此 **macOS / Windows 的解析逻辑也能在 Linux 上的 CI 直接跑单测**。

运行自动化测试与静态检查：

```bash
# 一键：Go 竞态测试 + 前端单测
make test

# 分开执行
# Go 静态检查与竞态测试（含跨平台编译校验：darwin/windows 构建标签与解析器）
go vet ./...
go test -count=1 -race ./...

# 验证全平台交叉编译矩阵不被意外破坏
make build-all-platforms

# 前端单元测试、类型检查与生产构建
cd web
pnpm test
pnpm exec tsc -b
pnpm build
```
