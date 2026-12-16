# AGENTS.md — Backplane 仓库协作与分支开发规范

本文件面向所有在本仓库工作的 AI 编码代理（以及人类贡献者）。目标是让并行开发互不破坏：`main` 始终保持可构建、可发布，一切改动经由 topic 分支 + PR 合入。

## 分支开发（Branch Workflow）

### 分支模型

- `main` 是唯一长期分支，受保护：不接受直接 push，只接受 PR 合并（merge commit）。
- 所有开发在短生命周期的 topic 分支上进行，命名规范：
  - `feat/<简述>` 新功能
  - `fix/<简述>` 缺陷修复
  - `chore/<简述>` 构建、CI、脚本、依赖
  - `docs/<简述>` 文档
  - 例如：`feat/version-baseline`、`fix/terminal-reconnect`
- 一个分支只做一件事，保持小步提交，便于审查与回滚。

### 标准流程

1. 同步远端并新建分支（永远从最新 `origin/main` 切出）：

   ```bash
   git checkout main
   git pull --ff-only origin main
   git switch -c feat/<简述>
   ```

2. 开发期间保持提交原子化；同一逻辑改动不要拆散到多个不相关提交。
3. 推送分支并创建 PR（目标分支 `main`）：

   ```bash
   git push -u origin feat/<简述>
   ```

4. PR 必须通过 CI（`.gitea/workflows/build-release.yaml` 与 `.github/workflows/build-release.yaml`，二者对 `pull_request` 事件都会跑 Go 测试 + 前端构建；发布 job 只在 push main / tag 时执行）。
5. 合并前若 `main` 有新提交，优先 rebase 同步（保持线性历史），rebase 后需重新推送并确认 CI 通过：

   ```bash
   git fetch origin
   git rebase origin/main
   git push --force-with-lease
   ```

6. 合并方式为 **merge commit**（`--no-ff` 语义），保留特性分支上下文；禁止 squash 到丢失分步提交历史，也禁止对他人分支 rebase/force-push。
7. 合并后删除远端 topic 分支：`git push origin --delete feat/<简述>`，本地 `git branch -d` 清理。

### 分支上的验证要求

推送或创建 PR 前，本地必须全部通过：

```bash
mise exec -- go test ./...
mise exec -- go vet ./...
mise exec -- gofmt -s -l .        # 输出应为空
cd web && npm ci && npm test
cd web && mise exec -- pnpm exec tsc -p tsconfig.json --noEmit --tsBuildInfoFile /tmp/backplane-web.tsbuildinfo  # 或 npm run build
git diff --check
```

race 测试（`go test -race ./internal/master`）耗时较长（约 90s+），涉及 master 并发逻辑改动时必须本地跑一次，CI 也会执行 `go test -race ./...`。

### 禁止事项

- 禁止直接在 `main` 上提交或推送（除非用户明确要求）。
- 禁止 force push `main`，或改写他人/已合并提交。
- 禁止把互不相关的改动混入同一 PR。
- 提交信息使用 `type: 描述` 或约定式提交风格（仓库现有历史两者并存），描述用中文或英文均可，正文说明动机与验证方式。

## 项目结构与常用命令

- Go 模块：`git.itouc.cn/Backplane/backplane`；入口 `cmd/backplaned`（Master）与 `cmd/bp-agent`（Agent）。
- 前端：`web/`，React + TypeScript + Vite + Tailwind，包管理器为 **npm**（`web/package-lock.json` 是锁定文件，不要引入 pnpm/yarn lock）。
- 工具链统一通过 `mise exec --` 调用（Go、Node 等版本由 mise 管理）。
- 常用任务（见 `Makefile`）：
  - `make build` 构建前端 + Master + Agent 二进制（输出到 `bin/`）
  - `make test` 等价于 `go test -race ./...` + 前端 `npm test`
  - `make vet`、`make fmt`、`make clean`
- 前端产物 `web/dist` 通过 `go:embed`（`web/embed.go`）嵌入 Master 二进制。

### 关键目录

- `internal/master/` Master HTTP/API/存储/告警/审计/终端代理等
- `internal/agent/` Agent 心跳、命令执行、自更新、自卸载
- `internal/topology/`、`internal/hostinfo/` 硬件拓扑与主机信息采集
- `pkg/protocol/` Master ↔ Agent 协议类型（改动需向后兼容）
- `web/src/` 前端源码；`backplane.sh` 交互式安装/升级脚本

## 代码与提交约束

- 不要提交生成物：`bin/`、`web/dist/`、`web/node_modules/`、`web/tsconfig.tsbuildinfo`（类型检查如需产出，写入 `/tmp`）。
- 改动协议字段时在 `pkg/protocol` 中使用 `omitempty` 并保持新旧版本互操作。
- 涉及 Agent 升级、自卸载、终端、审计等敏感路径时，保守校验输入（长度限制、显式目标、校验和）。
- 不触碰仓库外的运行中服务；测试环境操作前先确认隔离（临时端口/临时 data-dir）。

## Issue 与 PR 模板

- Issue 模板位于 `.gitea/ISSUE_TEMPLATE/` 与 `.github/ISSUE_TEMPLATE/`（bug 报告、功能建议），创建 issue 时选择对应模板填写。
- PR 模板位于 `.gitea/PULL_REQUEST_TEMPLATE.md` 与 `.github/PULL_REQUEST_TEMPLATE.md`；新建 PR 时按模板勾选变更类型、验证项并填写兼容性说明。
- 模板内容变更需两个平台目录同步修改。

## 文档

- 用户文档：`README.md`（英文）与 `README.zh-CN.md`（简体中文），修改用户可见行为时两份同步更新。
- CI/CD：`.gitea/workflows/build-release.yaml`（Gitea，主站）与 `.github/workflows/build-release.yaml`（GitHub 镜像）。发布仅在 `main` push 或 `v*` tag 时触发。
- Gitea action 来源：Gitea 的 `DEFAULT_ACTIONS_URL` 只接受 `github`/`self`（其他值静默回退 github）。r730 runner 在 `config.yaml` 中设置 `runner.github_mirror: http://srv-gitea.lan:3000`（指向 Gitea 内网地址的独立主机名，并加入容器 `NO_PROXY`），`uses: actions/<name>@<tag>` 由 runner 从本地 Gitea 的 `actions/` 组织匿名克隆（该组织是 github.com/actions 同名仓库的 pull mirror，每 6h 同步，已含 checkout / setup-go / setup-node / setup-python / cache / upload-artifact / download-artifact）。注意不能把 `github_mirror` 写成与 `GITEA_INSTANCE_URL` 相同的地址：act 对同源地址会自动附带 job token，而 job token 无权读取其他仓库，会报 `Password authentication is not supported for Git operations`。workflow 中**保持默认短写法**，不要写显式 URL（runner 容器到公网 github.com / `git.itouc.cn:443` 不稳定，#185、#194 均因此失败）。新增其他 action 时先用管理员账号在 `actions/` 组织下建同名 mirror。
