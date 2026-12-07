# Backplane

轻量级硬件数字孪生与集群拓扑控制平面（C/S 架构 + WebSocket/Yamux 反向隧道）。

## 仓库结构

- `cmd/backplaned`：主控服务端入口
- `cmd/bp-agent`：被控节点探针入口
- `pkg/graph`：统一拓扑图模型（Node / Edge）
- `pkg/protocol`：Master 与 Agent 共享通信协议与帧编解码
- `internal/hostinfo`：跨平台基础主机与硬件摘要采集
- `internal/master`：主控核心状态机、Token/节点存储与 HTTP/WS 服务
- `internal/agent`：探针注册、凭证持久化、反向长连接与心跳上报

## 快速开始

```bash
# 编译本机二进制
make build

# 交叉编译 Linux x86_64 / ARM64 二进制
make build-linux

# 运行自动化测试
make test
```
