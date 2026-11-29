# Portweave

[![CI](https://github.com/nexw/portweave/actions/workflows/ci.yml/badge.svg)](https://github.com/nexw/portweave/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

**Weave private HTTP services into your existing HTTPS gateway.**

一个仓库，一套协议：**Caddy 插件 + `portweave-agent` 客户端**。内网客户端主动通过 WSS 连接现有 Caddy，公网业务请求再经同一条反向隧道到达本地 HTTP 服务。公网只需 **TCP 443**，无需额外开放隧道端口或业务端口。

> **早期版本。** 已有本地 WSS、真实 Caddy 集成和故障回归测试；尚未完成生产公网部署、长期压力测试或独立安全审计。请先在测试环境验证。

```text
Private network                              Public gateway

portweave-agent ───── WSS :443 /portweave ───► Caddy + Portweave
       ▲                                           ▲
       │ HTTP over WS / smux                       │ HTTPS :443
       ▼                                           │
127.0.0.1:8080                              https://app.example.com
```

## Why Portweave?

- **443-only ingress**：隧道与现有 HTTPS 网站共用 Caddy，可按域名或路径区分。
- **Client-owned targets**：客户端本地映射与服务端授权端口 ID 取交集，服务端不能擅自改变内网目标地址。
- **Multiplexing**：固定 WS/smux 通道池、least-active 选路、容量等待和超时。
- **Reconnect without cascading failures**：控制通道短暂断线时保留健康数据通道；同 session 恢复，过期 session 重建。
- **One protocol package**：插件和客户端共享消息结构、流头编解码及 smux 配置。
- **Operational visibility**：客户端上报通道、流、累计字节和拨号失败计数；服务端库提供状态快照。
- **Tested failure paths**：认证拒绝、session 绑定、空闲心跳、大请求体、并发、重连、背压、配置变更和 drain。

## Quick start

需要 Go **1.25.4+**。当前测试依赖 Caddy **v2.11.4**。

### 1. Build Caddy with the plugin

```sh
go install github.com/caddyserver/xcaddy/cmd/xcaddy@latest
xcaddy build v2.11.4 --with github.com/nexw/portweave
```

已有 DNS 等插件时，重建必须保留它们，并固定现有版本。先验证候选配置，备份旧二进制和配置，再切换。

### 2. Configure the gateway

两个域名指向同一个 Caddy；下面配置不需要公网 80 重定向入口：

```caddyfile
{
    auto_https disable_redirects
}

tunnel.example.com {
    route /portweave {
        portweave {
            node edge {
                key {$PORTWEAVE_KEY}
                channels 4
                max_streams_per_conn 256
                port 8080
            }
        }
    }
}

app.example.com {
    reverse_proxy portweave.invalid:80 {
        transport portweave edge:8080
        flush_interval -1
    }
}
```

**`portweave.invalid:80` 是 reverse_proxy 要求的逻辑占位上游，不是网络目标。** 自定义 transport 完全接管拨号，按 `edge:8080` 选择隧道；不会解析这个域名，也不会连接公网 80。不要省略上游，否则 Caddy 会报告没有可用 upstream。

`port 8080` 是内网目标的逻辑 ID，**不会在公网监听 8080**。服务端默认地址 `127.0.0.1:8080` 供协议兼容；Portweave 客户端始终采用自己的本地映射。

仅开放公网 443 时，证书请使用 DNS-01 或可直达 Caddy 的 TLS-ALPN-01；`auto_https disable_redirects` 不等于自动禁用所有 80 端口证书挑战。可用下面的全局 TLS 配置限制 HTTP-01，或沿用现有 DNS 验证：

```caddyfile
{
    auto_https disable_redirects
    cert_issuer acme {
        disable_http_challenge
    }
}
```

如果 443 前有 CDN/其他 TLS 终止代理，需单独验证 WSS 转发与证书签发路径。示例未配置身份认证，公开业务入口还应按需要加访问控制。

### 3. Build and start the agent

```sh
go install github.com/nexw/portweave/cmd/portweave-agent@latest

# 将强随机密钥安全写入文件，文件内容与服务端 PORTWEAVE_KEY 一致。
chmod 600 /path/to/node-key
portweave-agent \
  -server wss://tunnel.example.com/portweave \
  -node edge \
  -key-file /path/to/node-key \
  -port 8080=127.0.0.1:8080
```

也支持 `PORTWEAVE_KEY` 环境变量。`-port` 可重复；服务端和客户端的端口 **ID 必须一致**。密钥不会通过 URL query 或明文 CLI 参数传入。

此时访问 `https://app.example.com`，请求会到达客户端本地 `127.0.0.1:8080`。

## Existing site, same hostname

不需要单独的隧道域名。将精确路径的 `handle` 放入已有站点，保留原有 fallback：

```caddyfile
example.com {
    handle /portweave {
        route {
            portweave {
                node edge {
                    key {$PORTWEAVE_KEY}
                    port 8080
                }
            }
        }
    }
    handle {
        root * /srv/www
        file_server
    }
}
```

客户端使用 `wss://example.com/portweave`。不要重复定义同一个站点，也不要用不必要的 `handle_path` 剥离路径。独立插件指令需放在 `route` 内，避免未知的全局 directive 排序。

## Agent flags

| Flag | Purpose |
|---|---|
| `-server` | WSS 地址，默认端口 443 |
| `-node` | 服务端配置的 node 名，必填，不从 key 推导 |
| `-key-file` | 节点密钥文件；否则读取 `PORTWEAVE_KEY` |
| `-port` | `ID=HOST:PORT`，可重复，本地白名单，必填 |
| `-dial-timeout` | 握手、流头、本地 TCP 拨号上限，默认 `10s` |
| `-ca-file` | 增加受信任 CA，仍验证域名和证书 |
| `-allow-insecure-ws` | 仅供本地测试显式开启明文 `ws://` |

Termux 构建时可使用 `GOTOOLCHAIN=local go build ./cmd/portweave-agent`，避免无关项目要求的工具链自动下载。不需要 Android 共享存储权限。

## Configuration and boundaries

服务端 node 支持 `key`、`channels`（默认 4）、`max_streams_per_conn`（默认 256）、`port ID [ADDRESS]`、`heartbeat`（默认 15s）、`queue_timeout`（默认 5s）、`dial_timeout`（默认 10s）。

- 数据通道最多 64 条、每通道配置上限 4096 流；agent 另有总活跃流上限 4096。
- 服务端拨号超时下发后，agent 取其与本地 `-dial-timeout` 的较小值。
- transport 块形式支持 `node`、`port`、`response_header_timeout`；响应头超时默认 0，长请求可保持，由部署者按业务设置限制。
- 离线节点和容量等待超时返回 503；其他隧道/目标故障交给 Caddy 处理，通常为 502。
- 服务端 `tunnel.Gateway` 提供 `Status`、`Reconfigure` 和 `Drain` API；**目前没有公开的管理 HTTP 端点或 Prometheus exporter**。
- 库级 `Reconfigure` 可发送端口、容量和通道热更新。**Caddy reload 是新的配置生命周期，会重新连接，不承诺无损热迁移。**
- drain 继续心跳，停止新流，等待在途完成或 deadline 后退出。SIGINT/SIGTERM 是立即清理，不是 drain。
- 一请求一流，不复用上游 HTTP keepalive。当前是 **HTTP/1.1 反代入口，不是通用公网 TCP/UDP 端口转发器**。不承诺任意 TCP 半关闭语义；WebSocket/SSE 业务的专项兼容性仍需补充测试。
- 同一 node 只运行一个 agent；新控制连接会替换旧连接，不支持同 node 多 agent 负载均衡。

## Test and contribute

```sh
go test -count=1 ./...
go vet ./...
go test -race ./...   # 在支持的平台运行；Android/arm64 不支持
```

[设计取舍](docs/design.md) · [协议](docs/protocol.md) · [研究与验证记录](docs/research.md) · [安全与来源](docs/provenance.md) · [贡献指南](CONTRIBUTING.md)

## Acknowledgements

感谢 **[wjzhangq](https://github.com/wjzhangq)** 的两个项目提供反向隧道的实现思路与公开协议参考：

- [caddy-ws-tunnel-plugin](https://github.com/wjzhangq/caddy-ws-tunnel-plugin)
- [caddy-ws-tunnel-client](https://github.com/wjzhangq/caddy-ws-tunnel-client)

Portweave 的起点是对这些项目的研究、独立客户端实现和兼容性验证。我们保留了自己的代码与测试成果，同时吸收了集中配置、遥测等值得借鉴的设计，而不是因发现已有实现就推翻已有工作。

审查时未发现上述仓库的许可证文件；我们**没有将其源码复制、合并或重新授权为 MIT**。Portweave 发布的是独立编写的实现；致谢不替代源码授权，也不表示原作者背书。协议兼容范围和具体差异见研究记录。

感谢 [Caddy](https://caddyserver.com/)、[coder/websocket](https://github.com/coder/websocket) 和 [xtaci/smux](https://github.com/xtaci/smux)。

## License

Portweave 自有代码采用 [MIT](LICENSE)。第三方依赖保留各自许可证，见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)。
