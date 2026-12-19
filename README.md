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

<p><strong>English ｜ <a href="README.zh-CN.md">简体中文</a></strong></p>

<a href="#quick-start">Quick Start</a> ｜
<a href="#api-cli--ai-agent-integration">API &amp; CLI</a> ｜
<a href="#roadmap">Roadmap</a> ｜
<a href="#repository-structure--testing">Repository Structure</a>

</div>

<br>

**Backplane** is a **visual operations platform** for physical servers and clusters. It integrates 2D PCB / 3D official chassis blueprint digital twins, GPU/NPU inter-card interconnect topologies, AI inference/training service monitoring, RAID and S.M.A.R.T. disk health, cluster-wide network discovery, unified BMC control, visual file management, and terminal management into a unified WebUI.

Backplane works by installing the Master binary as the control plane and WebUI, and then installing the `bp-agent` probe on each host you want to manage.

## Quick Start

The repository provides rolling `latest` builds from the `main` branch and versioned releases on `v*` tags.

### Prerequisites

| Role | Requirements |
| --- | --- |
| **Build from Source** | Go `1.24+`, Node.js `20+` |
| **Master (`backplaned`)** | Linux |
| **Agent (`bp-agent`)** | Linux, Windows, macOS |

### Deployment

Here we mainly cover deploying the Master node. Once Master is deployed, deploying `bp-agent` is straightforward—you can simply open the Backplane WebUI and copy the one-click install script, so we won't go into detail on that here.

#### Fully Automated Deployment

Note that fully automated deployment must be run on Linux (obviously, since Master itself only supports Linux—*(psst, does anyone actually host a server control plane on Windows?...)*).

```bash
# Clone the repository
git clone https://git.itouc.cn/Backplane/backplane.git
cd backplane

bash backplane.sh
# Follow the script prompts to complete the installation
```

#### Manual Build & Deployment

```bash
# Clone the repository
git clone https://git.itouc.cn/Backplane/backplane.git
cd backplane

# Build binaries for the current platform (automatically builds the web frontend first and embeds it into backplaned)
make build

# Or cross-compile Linux production binaries
make build-linux
# Produces:
#   bin/backplaned-linux-amd64 <- Master binary
#   bin/bp-agent-linux-amd64   <- Agent probe binary
#   bin/bp-agent-linux-arm64   <- Agent probe binary
#   bin/bpctl-linux-amd64      <- Control plane CLI
#   bin/bpctl-linux-arm64      <- Control plane CLI (ARM64)
```

Manual build on Windows or without `make`:

```bash
cd web && npm install && npm run build && cd ..

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/backplaned-linux-amd64 ./cmd/backplaned
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/bp-agent-linux-amd64 ./cmd/bp-agent
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o bin/bp-agent-linux-arm64 ./cmd/bp-agent
```

Alternatively, you don't have to build manually—you can also download prebuilt binaries directly from the repository Releases.

Next, deploy it by running the following commands:

```bash
sudo install -m 0755 bin/backplaned-linux-amd64 /usr/local/bin/backplaned
# Note: bin/backplaned-linux-amd64 here is what we just compiled manually. If you downloaded the binary directly, just point to your downloaded file... same for the lines below.

sudo mkdir -p /var/lib/backplane/master/agents
sudo install -m 0755 bin/bp-agent-linux-amd64 /var/lib/backplane/master/agents/bp-agent-linux-amd64
sudo install -m 0755 bin/bp-agent-linux-arm64 /var/lib/backplane/master/agents/bp-agent-linux-arm64
```

Next, create `/etc/systemd/system/backplaned.service` and write:

```ini
[Unit]
Description=Backplane Master Control Plane
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/local/bin/backplaned \ # Path to the backplaned binary
  -listen 0.0.0.0:8080 \ # IP and port to listen on (customize as needed)
  -data-dir /var/lib/backplane/master \ # Directory for storing Master data
  -reusable-token=true
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
```

Then start the service and view the initial login password:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now backplaned
sudo journalctl -u backplaned -n 20 --no-pager
```

Open `http://<MASTER_IP>:8080` in a browser to log in to the Web console. An `admin` account is created on first startup. The default initial password is stored at `<data-dir>/console-initial-password` (written by Master with `0600` permissions, with its file path printed in the logs). You can also set `BACKPLANE_ADMIN_PASSWORD` before first startup to specify the initial password. Once logged in, you can change it to whatever password you prefer.

All `backplaned` CLI Flags

| Flag | Default | Description |
| --- | --- | --- |
| `-listen` | `:8080` | HTTP / WebSocket listen address (e.g. `0.0.0.0:8080`) |
| `-data-dir` | `./data` | Master state and node persistence directory (scans `<data-dir>/agents` by default) |
| `-agent-bin-dir` | `""` | Custom directory for hosted `bp-agent-*` binaries |
| `-token` | `""` | Fixed initial enrollment token (randomly generated if left empty) |
| `-reusable-token` | `true` | Whether the initial token can be reused across multiple nodes |
| `-heartbeat-interval` | `5s` | Default heartbeat interval pushed to Agents |
| `-heartbeat-timeout` | `15s` | Marks a node offline if no heartbeat is received within this duration |

#### Docker / Docker Compose Deployment

The repository ships a multi-arch `Dockerfile` (`linux/amd64` + `linux/arm64`, two-stage build: `node:22` builds the embedded frontend, `golang:1.24` builds Master, Alpine runtime runs as a non-root user) and a ready-to-use `docker-compose.yml`:

```bash
# Build and start with Docker Compose (state persisted to the backplane-data volume)
docker compose up -d

# Or build the image manually
docker buildx build --platform linux/amd64,linux/arm64 -t backplane:latest .
```

Master listens on `:8080` and persists all state under `/var/lib/backplane/master`. Set `BACKPLANE_ADMIN_PASSWORD` via environment variable (or `.env` file) to specify the initial `admin` password; when unset, a random password is generated and written to `console-initial-password` inside the data volume.

### Local Development Mode

```bash
# Start Master (listens on :8080 by default and logs the initial token)
go run ./cmd/backplaned -listen :8080 -data-dir ./data/master

# Start the frontend Vite dev server (listens on :5173, automatically proxies /api and WS to :8080)
cd web && npm install && npm run dev

# Start a local Agent for debugging
go run ./cmd/bp-agent -master http://127.0.0.1:8080 -token <ENROLL_TOKEN> -state-dir ./data/agent
```

### Console Roles

| Role | Permissions |
| --- | --- |
| Read-only | View topologies, 3D blueprints, metrics, service status, and alerts. |
| Operator | Also run group inspections, start/stop services and runtime instances, edit node metadata, and acknowledge alerts. |
| Administrator | Manage accounts, system settings, blueprint sync, database migration, enrollment tokens, credentials, and notifications; access audit logs, terminals, and node files. |

### Email Alerting

Set `BACKPLANE_SMTP_RELAY` (e.g. `smtp://smtp.example.com:587` or `smtps://smtp.example.com:465`) and `BACKPLANE_SMTP_FROM` in the Master process environment. If your relay requires authentication, also set `BACKPLANE_SMTP_USERNAME` and `BACKPLANE_SMTP_PASSWORD`. After restarting Master, add an email channel in Alerts Center, enter the recipient address, and send a test message.

---

### Prometheus Integration

Set `BACKPLANE_METRICS_TOKEN` in the Master environment to enable `/metrics`. Prometheus reads the file containing the same token via `authorization.credentials_file`. Nodes are identified by `node_id`, and `backplane_node_up` indicates whether an Agent is online.

```yaml
scrape_configs:
  - job_name: backplane
    scheme: https
    static_configs:
      - targets: [backplane.example.com]
    authorization:
      credentials_file: /etc/prometheus/backplane.token
```

### API, CLI & AI Agent Integration

Backplane provides bearer-token authentication, machine-readable API specifications, and a zero-dependency CLI so scripts and AI coding agents can inspect and operate clusters directly.

#### Personal Access Tokens (PAT)

Create a Personal Access Token (`bp_pat_` prefix) in **System Settings → Users & Permissions** (or via `POST /api/v1/auth/tokens`). Tokens support role scoping (`readonly`, `operator`, `admin`) and optional expiration, and the plaintext secret is displayed once at creation. Pass it on API calls via:

```http
Authorization: Bearer bp_pat_<token>
```

#### Self-Hosted API Documentation

| Endpoint | Auth | Description |
| --- | --- | --- |
| `GET /docs` | None | Self-contained interactive API documentation page (no external CDN assets) |
| `GET /llms.txt` | None | Concise plain-text guide and endpoint summary tailored for LLMs and agents |
| `GET /api/v1/openapi.json` | Session / PAT | OpenAPI 3.1.0 specification covering cluster, node, inspection, alert, AI, BMC, and audit endpoints |
| `GET /api/v1/commands/schema` | Session / PAT | Structured catalog of supported remote Agent command actions and parameters |

#### `bpctl` CLI & Agent Skill

Build `bpctl` with `make build-bpctl` (outputs `bin/bpctl`) or run it directly with `go run ./cmd/bpctl`. Configure connection defaults via environment variables or `--url` / `--token` flags, and pass `--json` for compact machine-readable stdout (errors go to stderr with exit code `1`):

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

For AI coding agents, see the ready-to-use skill guide at [`docs/skills/backplane/SKILL.md`](docs/skills/backplane/SKILL.md).

## Roadmap

### Completed Milestones
- [x] **Job Center (Group Batch Tasks)**: Persistent asynchronous batch jobs per group in Cluster Overview (service start/stop/restart, hardware health snapshot, AI service snapshot, upgradable-package check) with per-node results, cancel, JSON/CSV export, 30-day/500-job terminal retention, and running jobs marked `interrupted` after Master restart (no auto-replay). API: `POST/GET /api/v1/jobs`, `GET /api/v1/jobs/{id}[/nodes/{id}][/export]`, `POST /api/v1/jobs/{id}/cancel`; Agent action `pkg_check_updates` (read-only, apt/dnf/pacman/apk/zypper/brew).
- [x] **AI-Friendly API Docs, PAT & `bpctl` CLI**: Added Personal Access Tokens (`bp_pat_` Bearer auth) with UI & API management, OpenAPI 3.1 (`/api/v1/openapi.json`), `/api/v1/commands/schema`, `/llms.txt`, self-contained `/docs`, zero-dependency `bpctl` CLI, and [`docs/skills/backplane/SKILL.md`](docs/skills/backplane/SKILL.md).
- [x] **Observability & Diagnostics Enhancements**: Added time-bucket aggregation with avg/max dual series, chart pause/linked zoom/previous-period overlay, S.M.A.R.T. disk local baselines & degradation tracking, alert incident ±15m timeline drawer, multi-dimensional group inspections with CSV export, and 2–6 node AI inference service comparison.
- [x] **Extended Hardware Alert Rules & Notification Channels**: Supports S.M.A.R.T. bad sectors, drive over-temperature, dedicated MCE / PCIe AER rules, and WeCom & email notifications.
- [x] **Group Batch Operations**: Run service, disk, and kernel log inspections by group in Cluster Overview and view per-host results.
- [x] **Multi-User Authentication & RBAC**: Provides three console roles and account management, with operator accounts recorded in audit logs.
- [x] **Long-Term Metric Retention & Prometheus Integration**: Stores 7 days of node metrics by default, exposes `/metrics` real-time scraping, and supports tuning SQL retention in System Settings.
- [x] **Firmware & Driver Version Baselines**: Verify BIOS, BMC firmware, and GPU driver versions in "Firmware & Drivers". Administrators can set versions reported by online nodes as baselines for the same hardware model.
- [x] **Agent & Master Hot-Upgrade & System Settings**: Supports `latest / stable` update checks, graceful Master restart and live upgrade, batch SHA-256 verified Agent self-updates, hot-tuning & real-time broadcast of polling intervals, and automatic migration to external **PostgreSQL / MySQL** databases.
- [x] **AI Inference & Training Service Monitoring**: Automatically discovers major inference/training frameworks, correlates GPU/NPU VRAM, throughput, and 30-minute trends, and auto-shows/hides the node nav tab as needed.
- [x] **AI Client IP Attribution (S2)**: `GET /api/v1/ai/ip-stats` distinguishes reverse-proxy observations (`source=proxy`) from gateway-reported attribution (`source=gateway`, deduplicated per request ID + completion timestamp). Counters persist in `DataDir/ai-ip-stats.json` (versioned, outside SQL migration snapshots; lifetime totals plus sparse 1-minute buckets kept 24h and 1-hour buckets kept 7d; dedup fingerprints kept 24h). Windows `30m/1h/24h/7d/all`, exact-IP filtering, and `group_by=ip|ip_source` are supported; combined counts are observations, not guaranteed unique requests. Legacy agents fall back to approximate high-watermark estimation (`approximate=true`), imported legacy files mark windowed results `partial=true`, and restricted PATs require `ai.read` plus node scope on both sources.
- [x] **AI Gateway Error-Spike × Accelerator Pressure Correlation (S5)**: Performance diagnosis gains an `ai` category: 5-minute error-rate spikes from cumulative gateway counters (≥5%, +3pp, ≥2× baseline, with traffic/coverage gates) correlated with same-node accelerator observations within ±2 minutes (real MemUsed/MemTotal VRAM ≥90%, temperature ≥85°C). Master keeps a bounded ring (30 min, 360 obs/device; topology fallback uses CollectedAt). Findings express temporal association only (explicit node-level wording without service-to-device mapping); counter resets, low traffic, and low coverage never fabricate spikes; `temp_high` alert events are cited only with contemporaneous hot accelerator readings. Restricted PATs: missing `ai.read` drops AI findings, missing `alerts.read` strips alert-evidence lines, `overall_severity` is recomputed after filtering; gateway cards add client-IP drill-down clicks, failed-request error codes, and beyond-limit failure summaries.
- [x] **Universal GPU/NPU Interconnect Matrix & 3D Hardware Blueprints**: Unified Ascend HCCS / NVIDIA NVLink / MetaX / xGMI interconnect matrix & link health; ships Three.js PBR 3D server digital twins and remote sync with [Backplane-Blueprint](https://git.itouc.cn/Backplane/Backplane-Blueprint).
- [x] **Cross-Platform Terminal & Visual File Management**: Supports Linux / Windows (CMD & PowerShell, NTFS ACLs) / macOS and LXC / Docker / Podman file browsing, CodeMirror 6 (Standard/Vim) editing, and streaming transfer.
- [x] **Containerized Deployment**: Provides multi-arch `Dockerfile` and `docker-compose.yml`.

### Planned
- [ ] **Expand 3D Blueprint Catalog Coverage**: Continue adding blueprints and `.glb` detailed meshes for more OEM servers, switches, and storage arrays.
- [ ] **KVM Virtual Machine Console Extension**: Provide lightweight VNC / serial console access as an independent extension module.

---

## Repository Structure & Testing

```text
backplane/
├── cmd/
│   ├── backplaned/                # Master control plane entrypoint (embeds web/dist)
│   ├── bp-agent/                  # Cross-platform node probe Agent entrypoint (incl. Windows SCM support)
│   └── bpctl/                     # Zero-dependency AI-friendly control plane CLI
├── internal/
│   ├── agent/                     # Enrollment, reverse tunnel, heartbeat, self-update, cross-platform terminal & files
│   ├── hostinfo/                  # Cross-platform host summary, mounted partitions, and IPMI/BMC probing
│   ├── master/                    # JSON / PostgreSQL / MySQL storage, auth, blueprint sync, alerts/audit & API
│   │   └── blueprints_seed/       # Bundled offline 3D blueprint seed directory (5 brands, 8 models)
│   └── topology/                  # PCIe/NUMA/HCCS/NVLink/MetaX/RAID/SMART/network topology collectors
├── pkg/
│   ├── buildinfo/                 # Injected build version, commit, and timestamp metadata
│   ├── graph/                     # Unified topology graph data structures (Node / Edge)
│   └── protocol/                  # Master-Agent protocol, settings broadcast, and WebSocket/Yamux framing
├── web/                           # React 19 + Three.js + CodeMirror 6 + Vite + Tailwind v4 frontend project
├── docs/                          # Brand visual assets (SVG banners) and AI Agent skill guides (skills/)
├── .gitea/workflows/              # Automated testing and 6-target Linux/Windows/macOS build & release pipeline
└── Makefile                       # Build, cross-compile, lint, and test entrypoints
```

Run tests and static checks:

```bash
# Go static check and race tests
go vet ./...
go test -count=1 -race ./...

# Frontend unit tests, type check, and production build
cd web && npm test && npx tsc -b && npm run build
```
