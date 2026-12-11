## Why

Torrent 的 `comment` 目前只能从 `.torrent` metainfo 读取，是只读字段，用户无法通过 WebUI/JSON-RPC 给种子加备注或修正原始 comment。`tags` 和 `custom` 已经支持运行时编辑并持久化，comment 缺少同样的能力。

## What Changes

- 新增 JSON-RPC 方法 `torrent.set_comment`，参数 `{info_hash, comment}`，返回空结果。
- comment 改为“本地覆盖 + metainfo 回退”：设置后优先返回本地值，空字符串表示清除覆盖、回退到 `.torrent` 中的原始 comment。
- 本地 comment 与 `tags` / `custom` 一样写入 session resume 存储，新增 SQLite migration 增加 `comment` 列。
- `torrent.list` 的 `comment` 字段返回覆盖后的值；`torrent.get` 响应新增 `comment` 字段。
- 同步 Python / TypeScript SDK 的方法表和文档。
- 旧 session 数据无需迁移：新增列为空，自动回退到 metainfo。**无 BREAKING 变更。**

## Capabilities

### New Capabilities

- `torrent-metadata`: 单个 torrent 的可编辑本地元数据——comment 覆盖的读写、持久化与 API 暴露

### Modified Capabilities

（无）

## Impact

- `internal/session/store/migrations/` — 新增 migration，`resume` 表增加 `comment` 列
- `internal/session/store/store.go` — `Resume.Comment` 字段及读写
- `internal/download/` — `downloadState.comment`、`SetComment`、resume 序列化/反序列化、`Info()` 回退逻辑
- `internal/client/` — `SetComment` 方法、`DownloadInfo` / `GetTorrent` 返回 comment
- `internal/web/` — 新增 `torrent.set_comment` handler 与注册、`torrent.get` 响应字段
- `sdk/python/`、`sdk/typescript/` — 新增 RPC 方法、请求类型和 README 条目
