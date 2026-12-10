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

<p><strong>English ｜ <a href="README.zh-CN.md">简体中文</a></strong></p>

<a href="#key-features">Features</a> ｜
<a href="#3d-hardware-blueprints--digital-twin">3D Blueprints</a> ｜
<a href="#hardware--platform-support">Support</a> ｜
<a href="#quick-start">Quick Start</a> ｜
<a href="#roadmap">Roadmap</a> ｜
<a href="#repository-structure--testing">Structure</a>

</div>

<br>

**Backplane** is a **full-stack hardware visualization and operations control plane** designed for physical servers, AI compute clusters, and heterogeneous fleets. It ships as a single self-contained binary with zero external dependencies out of the box (and supports lossless live migration to **PostgreSQL** or **MySQL**), managing cross-architecture servers and workstations over reverse **WebSocket + Yamux** tunnels—unifying **2D PCB & 3D official chassis digital twins**, multi-vendor **GPU/NPU interconnect matrices (HCCS / NVLink / MetaXLink / xGMI / PCIe)**, **AI inference & training discovery**, RAID/S.M.A.R.T. health, network topology, out-of-band BMC control, **cross-platform web terminals, and visual file management** inside one modern console.

---

## Key Features

1. 🚀 **Single-Binary Delivery & SQL Migration**: Embeds the React UI via `go:embed` with atomic local JSON storage out of the box; supports connection testing and automated bidirectional data migration to pure-Go **PostgreSQL (`pgx`)** or **MySQL / MariaDB** in Settings, plus built-in `/install-agent.sh`, `/install-agent.ps1`, and `/downloads/` binary hosting.
2. 🔌 **Reverse Multiplexed Tunnels**: `bp-agent` initiates outbound WebSocket + Yamux tunnels back to Master—no inbound ports required on managed hosts across NATs, private LANs, and Linux / Windows / macOS (`amd64` & `arm64`) fleets.
3. 🧩 **Dual-Mode 2D PCB & 3D Official Blueprint Twin**:
   - **2D Planar Topology**: Orthogonal PCB trace diagram routing **System Board (CPU / NUMA / DIMMs) → Accelerator Baseboard → I/O & Storage Risers → VMs/Containers** with persisted drag-and-drop layouts.
   - **3D Server View (Three.js PBR)**: Driven by [Backplane-Blueprint](https://git.itouc.cn/Backplane/Backplane-Blueprint) (with automatic parametric fallback for unlisted models), supporting full 360° orbit/zoom/pan, `X-Ray / Open Lid / Closed Chassis` cutaways, precision silkscreens, animated fan walls, live GPU thermal coloring, 3D interconnect light paths, UID locator blink, and click-to-inspect metadata drawers.
4. ⚡ **Universal GPU/NPU Interconnect Matrix & Link Health**: Unified N×N peer matrix across Huawei Ascend **HCCS**, NVIDIA **NVLink / PCIe**, MetaX **MetaXLink / PCIe**, and AMD **xGMI**—reporting active links, link specs (`Gen4 x16`, `25.8 GB/s/L`), unidirectional/bidirectional bandwidth, cumulative or live TX/RX throughput, and retry/error counters.
5. 🤖 **AI Workload Discovery & Telemetry (Context-Aware)**: Auto-discovers **vLLM, SGLang, Ollama, llama.cpp, Xinference, ComfyUI, Triton, PD Router**, and GPU/NPU training jobs along with custom authenticated endpoints, VRAM usage, token throughput, and 30-minute trends; automatically hides the node **AI Services** nav tab when no AI workloads are present.
6. 💾 **Storage, S.M.A.R.T. & Hardware RAID**: Maps mounted partitions to physical disks and live temperatures; performs native zero-dependency NVMe Admin ioctl polling alongside `smartctl -x` SATA / SAS / MegaRAID passthrough inspection.
7. 🌐 **Cluster Network Topology & Discovery**: Combines LLDP, ARP neighbors, and CIDR route probing to map L2/L3 links, switches, routers, and unmanaged LAN hosts with one-click enrollment commands.
8. 🖥️ **Out-of-Band BMC / IPMI & Firmware Baselines**: Discovers local BMC IP/MAC, stores credentials securely, provides remote power on/off/cycle/UID identify, and tracks **BIOS, BMC firmware, and GPU driver version baselines** across same-model hardware.
9. ⚙️ **Systemd Services, Processes & Kernel Logs**: Start/stop/restart/reload `systemd` units (with critical-unit safeguards), edit unit files visually, sort processes by CPU/memory/disk I/O/network rate, and inspect highlighted `dmesg` hardware faults.
10. 📦 **Multi-Distro Package Repositories**: Manage APT (legacy `sources.list` & DEB822 `.sources`), DNF/YUM, Pacman, APK, and Zypper sources with mirror switching previews, editing, refresh, and rollback.
11. 🌐 **Web & Middleware Monitoring**: Auto-detects Nginx, Apache, PHP-FPM, MySQL, and Tomcat instances and aggregates cluster-wide health/QPS via `GET /api/v1/webservices/overview` without exposing credentials outside Master.
12. 🔬 **Deep Performance Bottleneck Diagnostics**: Inspects per-core 8-state CPU heatmaps, `/proc/softirqs`, and PSI pressure stalls, outputting categorized root-cause findings and disk `%util` / `await` saturation alerts.
13. 📢 **Unified Alerting & Multi-Channel Notifications**: Evaluates thermal, RAID degradation, disconnect, kernel error, S.M.A.R.T. bad sectors, MCE, and PCIe AER rules; dispatches via Webhook, Feishu/Lark, DingTalk, Slack, WeCom, and SMTP email.
14. 🗂️ **Host Grouping, RBAC & Audit Trail**: Group nodes for batch inspections and cascade deletions; enforces three console roles (`viewer` / `operator` / `admin`) and records actor-attributed audit logs for sensitive write operations.
15. 📦 **Container & VM Runtime Controls**: View engine status, list instances, read live logs, and control Docker, Podman, LXC, and QEMU/KVM runtimes.
16. 💻 **Cross-Platform Browser Terminal & Visual File Manager**:
    - **Web Terminal**: SSH-free interactive PTY into Linux hosts, LXC/Docker/Podman containers, Windows (**CMD / PowerShell switcher**), and macOS hosts.
    - **File Manager**: Streaming upload/download, sortable columns, CodeMirror 6 syntax-highlighted editor (**Standard / Vim** modes), graphical `chmod/chown` on Linux, and native **Windows NTFS ACL, Owner, Inheritance, and DOS attributes (R/H/S/A)** management.
17. 🛠️ **System Settings, Live Interval Broadcast, Self-Update & Prometheus**: Hot-reloads heartbeat/topology/AI/alert polling intervals with concurrent broadcast to connected agents; supports `latest / stable` update checks, graceful Master restart/upgrade, SHA-256 verified batch Agent self-updates, 7-day metric retention, and `/metrics` Prometheus scraping.

### Architecture

```text
                    HTTP API + Real-Time WS Events
  ┌───────────────────┐ ◀───────────────────────▶ ┌──────────────────────────────────┐
  │    Web Console    │                           │       backplaned (Master)        │
  │ React 19 + Vite   │                           │ Store · Embedded UI · pkg Host   │
  └───────────────────┘                           └──────────┬─────────────┬─────────┘
                                                              │             │
                              WebSocket + Yamux Tunnel        │             │ Out-of-Band IPMI / Redfish
                        ┌────────────────────────────────────┘             ▼
                        ▼                                        ┌───────────────────┐
  ┌─────────────────────────────────────────┐                    │  BMC / iDRAC /    │
  │    bp-agent (Linux / Win / macOS)       │                    │    iLO / iBMC     │
  │ Topology · SMART · RAID · Terminal · FS │                    └───────────────────┘
  └─────────────────────────────────────────┘
```

---

## 3D Hardware Blueprints & Digital Twin

Backplane integrates directly with the [**Backplane-Blueprint**](https://git.itouc.cn/Backplane/Backplane-Blueprint) repository using a **category → brand → model** layout (Schema v1.1 + optional `.glb` chassis shells):

- **8 Built-in & Syncable Blueprints across 5 Brands**: Dell `PowerEdge R730` / `R740`, HPE `ProLiant DL380 Gen10`, Inspur `NF5280M5` / `NF5288M5` / `NF5468M6`, HuaKun `AT3500 G3 (Atlas 800 9000)`, and Enginetech `EG520-G30`.
- **Manual-Accurate Modeling**: Calibrated from official hardware manuals including left/right rack ears (Dell backlit LCD status panel, power button, VGA, USB), numbered front hot-swap drive caddies with protocol tags, hollow 7-blade fan wall modules, heatpipe CPU coolers, channel-labeled & latch-colored DIMM slots, 1536×1536 copper-trace & silkscreened PCB textures (PCH / PERC / M.2 / OCP / CMOS / PCIe risers), redundant IEC C14 rear PSUs, and 3D GPU/NPU interconnects.
- **One-Click Sync & Parametric Fallback**: Admins can sync upstream blueprints directly from the 3D toolbar; unlisted physical servers and VMs automatically get a live parametric 3D chassis built from SMBIOS and topology graphs.

---

## Hardware & Platform Support

| Category | Supported Capabilities | Notes |
| --- | --- | --- |
| **Accelerators (GPU / NPU)** | Huawei Ascend (`npu-smi` + HCCS), NVIDIA (`nvidia-smi` + NVLink + PCIe), MetaX (`mx-smi` + MetaXLink), AMD ROCm, Linux DRM | Multi-card peer topology, interconnect matrix/bandwidth/errors, thermals, VRAM, power, driver versions |
| **Hardware RAID** | LSI / Broadcom MegaRAID (native ioctl + multi-card + StorCLI), HPE / Microsemi SmartPQI (BMIC ioctl) | Collects logical arrays and member disks without requiring vendor CLIs |
| **Software Storage / LVM** | Linux `mdadm`, ZFS, Btrfs, LVM | Resolves mounted filesystems back to underlying physical disks and RAID members |
| **Drive S.M.A.R.T.** | NVMe (native ioctl + `smartctl`), ATA/SATA, SAS/SCSI, MegaRAID passthrough | Tracks read/write/verify errors, grown defects, thermals, wear level, and PHY errors |
| **Virtualization & Containers** | Proxmox VE (LXC / QEMU), libvirt / KVM, Docker, containerd, Podman | Integrated into topology views, runtime controls, web terminal, and container file browsing |
| **Network & Out-of-Band** | LLDP, ARP, CIDR route discovery, IPMI / Redfish (`ipmitool`) | Discovers neighbor switches/hosts, BMC interfaces, and firmware inventories |
| **OS & Architectures** | Master: Linux `amd64` / `arm64`<br>Agent: Linux / Windows / macOS (`amd64` / `arm64`) | Master hosts 6-platform Agent binaries and scripts; Windows supports native SCM service & NTFS ACLs |

---

## Quick Start

The Gitea workflow builds multi-platform binaries with SHA-256 checksums for rolling `latest` releases on `main` and versioned `v*` tags.

### Prerequisites

| Role | Minimum Requirements | Optional Tools (Graceful Fallback) |
| --- | --- | --- |
| **Source Build** | Go `1.24+`, Node.js `20+` (`npm`) | `make` |
| **Master (`backplaned`)** | Linux `amd64` / `arm64` | — |
| **Agent (`bp-agent`)** | Linux `amd64` / `arm64` (`root`), Windows, or macOS | `smartmontools`, `ipmitool`, `lldpd`, `nvidia-smi` / `rocm-smi` / `mx-smi` / `npu-smi` |

### Option 1: Build from Source

```bash
git clone https://git.itouc.cn/Backplane/backplane.git
cd backplane

# Build for current OS/Arch (automatically builds web/dist first for go:embed)
make build

# Or cross-compile Linux release artifacts into bin/
make build-linux
# Produces:
#   bin/backplaned-linux-amd64
#   bin/bp-agent-linux-amd64
#   bin/bp-agent-linux-arm64
```

Manual build on Windows or without `make`:

```bash
cd web && npm install && npm run build && cd ..

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/backplaned-linux-amd64 ./cmd/backplaned
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/bp-agent-linux-amd64 ./cmd/bp-agent
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o bin/bp-agent-linux-arm64 ./cmd/bp-agent
```

### Option 2: Production Master Deployment (`systemd`)

#### Recommended: Interactive Setup, Update & Uninstall Script

```bash
sudo bash backplane.sh
```

Supports bilingual (`CN`/`EN`, default `CN`) guided installation (source build or release download, listen IP/port, install/data paths, optional local `bp-agent`, easy package detection for `smartmontools`/`ipmitool`/`lldpd` + manual reminder for GPU/NPU SMI tools), upstream updates (`git pull` main / rolling `latest` / stable `v*` release), and guarded uninstall.

#### Manual `systemd` Steps

1. **Install `backplaned` and stage hosted agent binaries**:

```bash
sudo install -m 0755 bin/backplaned-linux-amd64 /usr/local/bin/backplaned

sudo mkdir -p /var/lib/backplane/master/agents
sudo install -m 0755 bin/bp-agent-linux-amd64 /var/lib/backplane/master/agents/bp-agent-linux-amd64
sudo install -m 0755 bin/bp-agent-linux-arm64 /var/lib/backplane/master/agents/bp-agent-linux-arm64
```

2. **Create `/etc/systemd/system/backplaned.service`**:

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

3. **Start the service and check bootstrap logs**:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now backplaned
sudo journalctl -u backplaned -n 20 --no-pager
```

Open `http://<MASTER_IP>:18080` in a browser. On first boot, Master initializes an `admin` account with a generated password saved (`0600`) to `<data-dir>/console-initial-password` (or set `BACKPLANE_ADMIN_PASSWORD`, min 12 bytes, prior to startup).

<details>
<summary>All <code>backplaned</code> CLI Flags</summary>

| Flag | Default | Description |
| --- | --- | --- |
| `-listen` | `:8080` | HTTP / WebSocket listen address (e.g. `0.0.0.0:18080`) |
| `-data-dir` | `./data` | Master persistence directory (auto-scans `<data-dir>/agents`) |
| `-agent-bin-dir` | `""` | Custom directory for hosted `bp-agent-*` binaries |
| `-token` | `""` | Fixed initial enrollment token (random if empty) |
| `-reusable-token` | `true` | Allow multiple hosts to reuse the initial enrollment token |
| `-heartbeat-interval` | `5s` | Default agent heartbeat interval |
| `-heartbeat-timeout` | `15s` | Threshold before marking silent nodes offline |

</details>

### Option 3: One-Command Agent Enrollment (Recommended)

Generate an enrollment token in the console (**Enroll Host**) and run on any target Linux host (`amd64` / `arm64` auto-detected):

```bash
curl -fsSL http://<MASTER_IP>:18080/install-agent.sh | \
  sudo bash -s -- \
  --master http://<MASTER_IP>:18080 \
  --token <ENROLL_TOKEN>
```

The installer detects architecture, downloads `bp-agent` from Master with SHA-256 verification, and configures `/etc/systemd/system/bp-agent.service`. Windows hosts can use `/install-agent.ps1` to register as a Windows Service automatically.

### Option 4: Manual `systemd` Agent Deployment (Air-Gapped)

```bash
sudo install -m 0755 bp-agent-linux-amd64 /usr/local/bin/bp-agent
sudo mkdir -p /var/lib/backplane/agent
```

Create `/etc/systemd/system/bp-agent.service`:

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

Enable and start:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now bp-agent
sudo systemctl status bp-agent --no-pager
```

> Node credentials persist under `-state-dir` after enrollment; subsequent restarts reconnect automatically.

<details>
<summary>All <code>bp-agent</code> CLI Flags</summary>

| Flag | Default | Description |
| --- | --- | --- |
| `-master` | `http://127.0.0.1:8080` | Master URL (`http://` or `https://`) |
| `-token` | `""` | One-time/reusable enrollment token |
| `-state-dir` | `./data/agent` | Node identity & credential persistence path |
| `-heartbeat-interval` | `0` | Override heartbeat interval (`0` uses Master setting) |

</details>

### Option 5: Local Development Mode (Hot Reload)

```bash
# Terminal 1: Start Master (:8080)
go run ./cmd/backplaned -listen :8080 -data-dir ./data/master

# Terminal 2: Start Vite dev server (:5173, proxies /api & WS to :8080)
cd web && npm install && npm run dev

# Terminal 3: Connect a local Agent
go run ./cmd/bp-agent -master http://127.0.0.1:8080 -token <ENROLL_TOKEN> -state-dir ./data/agent
```

### Option 6: Docker / Docker Compose

The repository ships a multi-arch `Dockerfile` (`linux/amd64` + `linux/arm64`, two-stage: `node:22` builds the embedded web frontend, `golang:1.24` builds Master, Alpine runtime runs as a non-root user) and a ready-to-use `docker-compose.yml`:

```bash
# Build and start with Docker Compose (state persisted in the backplane-data volume)
docker compose up -d

# Or build the image manually
docker buildx build --platform linux/amd64,linux/arm64 -t backplane:latest .
```

Master listens on `:8080` and persists everything under `/var/lib/backplane/master`. Set `BACKPLANE_ADMIN_PASSWORD` (e.g. via a `.env` file or shell environment) to fix the initial `admin` password; when unset, a random password is generated and written to `console-initial-password` inside the data volume.

### Console Roles

| Role | Permissions |
| --- | --- |
| `viewer` | Read-only access to topologies, 3D blueprints, metrics, services, and alerts. |
| `operator` | Adds group inspections, service/runtime start-stop controls, node metadata edits, and alert acknowledgments. |
| `admin` | Full control over console accounts, settings, blueprint sync, SQL migration, enrollment tokens, credentials, audit logs, terminals, and files. |

HTTPS reverse proxies are supported cleanly; preserve the external `Host` header and pass `X-Forwarded-Proto: https`.

### Email Alerting

Configure `BACKPLANE_SMTP_RELAY` (e.g. `smtp://smtp.example.com:587` or `smtps://smtp.example.com:465`) and `BACKPLANE_SMTP_FROM` (plus `BACKPLANE_SMTP_USERNAME` / `BACKPLANE_SMTP_PASSWORD` if authenticated) in the Master environment, then add an email webhook target in **Alerts Center**.

---

### Prometheus Integration

Set `BACKPLANE_METRICS_TOKEN` on Master to enable `/metrics` scraping:

```yaml
scrape_configs:
  - job_name: backplane
    scheme: https
    static_configs:
      - targets: [backplane.example.com]
    authorization:
      credentials_file: /etc/prometheus/backplane.token
```

---

## Roadmap

### Completed Milestones
- [x] **Extended Hardware Alerts & Notification Channels**: S.M.A.R.T. bad sectors, drive thermal, MCE / PCIe AER rules, plus WeCom & SMTP email delivery.
- [x] **Group Batch Operations**: Run service, disk, and kernel-log inspections across custom host groups.
- [x] **Console Authentication & RBAC**: `viewer` / `operator` / `admin` roles with user management and actor-attributed audit logs.
- [x] **7-Day Metric Retention & Prometheus `/metrics`**: Minute-level + 15-minute rollups, SQL retention settings, and authenticated Prometheus scraping.
- [x] **Firmware & GPU Driver Version Baselines**: Cluster inventory and same-model baseline drift detection for BIOS, BMC, and GPU drivers.
- [x] **System Settings, SQL Migration & Cluster Hot-Upgrade**: Live interval tuning & agent broadcast, PostgreSQL/MySQL migration, graceful Master restart/upgrade, and SHA-256 verified batch agent self-updates.
- [x] **AI Workload & Compute Monitoring**: Auto-discovery for vLLM/SGLang/Ollama/llama.cpp/ComfyUI/Triton/training jobs, custom endpoints, 30m trends, and automatic tab hiding when unused.
- [x] **Multi-Vendor GPU Interconnect Matrix & 3D Blueprint Twin**: Unified HCCS / NVLink / MetaX / xGMI matrix + Three.js PBR 3D servers synced from [Backplane-Blueprint](https://git.itouc.cn/Backplane/Backplane-Blueprint).
- [x] **Cross-Platform Terminal & File Manager**: Linux / Windows (CMD & PowerShell, NTFS ACLs) / macOS, LXC / Docker / Podman, CodeMirror 6 (Standard/Vim), and streaming file transfer.
- [x] **Containerized Deployment**: Multi-arch `Dockerfile` and `docker-compose.yml`.

### Planned
- [ ] **Expanded 3D Blueprint Catalog**: Additional OEM servers, switches, storage shelves, and optional `.glb` detailed meshes.
- [ ] **KVM Console Plugin**: Lightweight VNC / serial console add-on module.

---

## Repository Structure & Testing

```text
backplane/
├── cmd/
│   ├── backplaned/                # Master control plane entrypoint (embeds web/dist)
│   └── bp-agent/                  # Cross-platform agent entrypoint (incl. Windows SCM)
├── internal/
│   ├── agent/                     # Enrollment, Yamux tunnel, self-update, cross-platform PTY & files
│   ├── hostinfo/                  # Cross-platform host summary, mounts, and IPMI/BMC probing
│   ├── master/                    # JSON / PostgreSQL / MySQL stores, auth, blueprints, alerts, API
│   │   └── blueprints_seed/       # Bundled offline 3D blueprint seed (5 brands, 8 models)
│   └── topology/                  # PCIe/NUMA/HCCS/NVLink/MetaX/RAID/SMART/network collectors
├── pkg/
│   ├── buildinfo/                 # Injected build version, commit, and timestamp metadata
│   ├── graph/                     # Shared topology Graph (Node / Edge) primitives
│   └── protocol/                  # Master-Agent protocol, config broadcasts, and Yamux framing
├── web/                           # React 19 + Three.js + CodeMirror 6 + Vite + Tailwind v4 UI
├── docs/                          # Brand visual assets (SVG banners)
├── .gitea/workflows/              # CI tests and 6-target Linux/Windows/macOS release pipeline
└── Makefile                       # Build, cross-compile, vet, and test targets
```

Run tests & static checks:

```bash
# Go vet & test suite
go vet ./...
go test -count=1 -race ./...

# Frontend unit tests, type-check & production build
cd web && npm test && npx tsc -b && npm run build
```
