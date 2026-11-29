# Portweave

[![CI](https://github.com/nexw/portweave/actions/workflows/ci.yml/badge.svg)](https://github.com/nexw/portweave/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

**轻量的 Caddy 反向隧道。** 内网 agent 主动建立 WebSocket 连接，让现有 HTTPS 网关代理本地 HTTP 服务。

```text
Browser → Caddy ⇄ WebSocket / smux ⇄ Agent → Local service
```

- 常驻多路复用连接池，按活跃流数选路，满载时有界排队。
- 控制连接短暂断线时保留健康数据通道，自动重连与补齐。
- 本地目标由 agent 显式授权，不盲目信任网关下发的地址。
- 插件、agent 和共享协议放在一个仓库，带集成与故障回归测试。

## Quick start

需要 Go **1.25.4+**。在网关和 agent 各自的运行环境中设置相同的强随机密钥 `PORTWEAVE_KEY`。

### Gateway

```sh
go install github.com/caddyserver/xcaddy/cmd/xcaddy@latest
xcaddy build v2.11.4 --with github.com/nexw/portweave
```

已有其他 Caddy 插件时，构建时一并保留。

```caddyfile
tunnel.example.com {
    route /portweave {
        portweave {
            node edge {
                key {$PORTWEAVE_KEY}
                port 8080
            }
        }
    }
}

app.example.com {
    reverse_proxy edge:8080 {
        transport portweave
    }
}
```

两个域名指向网关。`edge:8080` 是隧道中的节点和端口，不做 DNS 解析，也不在网关监听 8080。

### Agent

```sh
go install github.com/nexw/portweave/cmd/portweave-agent@latest
portweave-agent \
  -server wss://tunnel.example.com/portweave \
  -node edge \
  -port 8080=127.0.0.1:8080
```

访问 `https://app.example.com`，请求即到达 agent 本地服务。也可用 `-key-file` 读取密钥。

## Documentation

[配置与部署](docs/configuration.md) · [设计取舍](docs/design.md) · [协议](docs/protocol.md) · [与 hikyaku 的取舍](docs/performance.md)

[研究与测试](docs/research.md) · [安全与来源](docs/provenance.md) · [贡献指南](CONTRIBUTING.md)

早期版本，已有真实 Caddy、WSS、race 和 fuzz 测试；尚未完成生产压测或独立安全审计。

## Acknowledgements

感谢 [wjzhangq](https://github.com/wjzhangq) 的 [Caddy WS tunnel plugin](https://github.com/wjzhangq/caddy-ws-tunnel-plugin) 和 [client](https://github.com/wjzhangq/caddy-ws-tunnel-client) 提供实现思路与协议参考；感谢 [Caddy](https://caddyserver.com/)、[coder/websocket](https://github.com/coder/websocket) 和 [smux](https://github.com/xtaci/smux)。

## License

[MIT](LICENSE)。本项目独立编写，未复制或重新授权未获许可的上游实现；详见[来源说明](docs/provenance.md)和[第三方声明](THIRD_PARTY_NOTICES.md)。
