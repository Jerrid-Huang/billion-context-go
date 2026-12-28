# billion-context-go

[English](README.md) | [中文](README.zh-CN.md)

基于 Go 实现的 [billion-context](https://github.com/ranxianglei/billion-context)：
面向 AI 编程代理的、PostgreSQL 支撑的上下文压缩代理。

## 为什么重写

- **性能。** 请求/响应编解码和 raw-hash 流水线账本都用 Go 实现。请求体只解析一次，
  压缩历史按原始 32 字节 unit hash 匹配，常见路径不需要 Node 运行时和额外的进程跳转。
- **精简存储。** 数据库中实际使用的表有三张：`pipeline_blocks`（raw 32 字节 hash，
  物理删除）、`stats`（协议上报的 cached/uncached 输入与输出总量）、
  `schema_version`。旧的扁平账本已改名为 `summary_blocks_legacy` 保留，不做迁移。
  没有 session store、MCP server、snapshot renderer、cache ledger 或网页 session browser。
- **迁移。** [bili-migrate](https://github.com/Jerrid-Huang/bili-migrate)
  可以在 PostgreSQL 和 SQLite 之间迁移账本，便于搬迁或备份部署。

## 用法

### 前端网页

代理启动后打开：

<http://127.0.0.1:8787/__bili/>

### 命令行

构建：

```bash
go build -o build/bili ./cmd/bili
```

启动：

```bash
./build/bili start \
  --dsn postgres:///billion_context_go \
  --addr 127.0.0.1:8787
```

`start` 只有两个选项：PostgreSQL DSN 和监听地址。
`./build/bili version` 打印版本。

### 插件

构建并安装轻量 harness 插件：

```bash
cd plugin
npm install
npm run build
node dist/install.js install <agent> --proxy http://127.0.0.1:8787
```

支持的 agent：`claude`、`codex`、`pi`、`omp`、`opencode`、`kimi`、
`hermes`、`zcode`，以及手动安装的 `dsh`。
`node dist/install.js list` 查看安装状态，`remove` 卸载；
`--home DIR` 可创建便携安装。

## 参考

这是原 [billion-context](https://github.com/ranxianglei/billion-context)
TypeScript 项目的 Go 重写。插件协议和 wire 行为遵循原项目；
本实现刻意更小，并聚焦性能。当前流水线规格见
[docs/pipeline-redesign-spec.md](docs/pipeline-redesign-spec.md)。

## 迁移

使用 [bili-migrate](https://github.com/Jerrid-Huang/bili-migrate)：

```bash
bili-migrate -from postgres:///billion_context_go -to sqlite:/tmp/copy.db
bili-migrate -from sqlite:/tmp/copy.db -to postgres:///billion_context_go
```
