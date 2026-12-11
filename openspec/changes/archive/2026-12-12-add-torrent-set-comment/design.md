# Design

## Context

参见 `proposal.md`。当前 comment 是 metainfo 的只读字段，在 `Download.Info()` 中直接取自 `d.info.Comment`；`tags` / `custom` 已经有一整套“内存状态 + resume 持久化 + JSON-RPC”的可编辑元数据路径。session 状态存放在 SQLite `resume` 表，通过按版本号顺序执行的 migration 演进。

## Goals / Non-Goals

**Goals:**

- 用与 `tags` / `custom` 一致的模式实现 comment 覆盖，避免引入第二套持久化机制。
- 保证 `torrent.list`、`torrent.get` 和内部 `Download.Info()` 返回同一个解析后的 comment。
- 旧 session 数据零迁移成本。

**Non-Goals:**

- 不修改已存储的 `.torrent` 文件，也不改变 info hash。
- 不提供“原始 comment 和覆盖值同时返回”的 API。
- 不把 comment 做成可搜索/可过滤字段。

## Decisions

### 持久化到 resume 表，而不是重写 .torrent

`comment` 位于 metainfo 顶层 dict、不在 `info` 里，改写存储的 `.torrent` 文件理论上不改变 info hash。但重写需要文件 IO、重新加载 metainfo，并且重新添加 torrent 时会丢失覆盖。选择在 `resume` 表新增 `comment TEXT NOT NULL DEFAULT ''` 列，与 `tags` / `custom` 保持同一生命周期。

新增 migration 文件 `0002_add_torrent_comment.sql`（`ALTER TABLE resume ADD COLUMN comment TEXT NOT NULL DEFAULT ''`），由现有的 `migrate()` 在启动时自动应用。`store.Resume` 增加 `Comment string`，并在 `Upsert` / 扫描逻辑中读写。

### 覆盖状态用 atomic.String

在 `Download` 上增加 `comment atomic.String`，而不是放进 `downloadState`。comment 是独立标量，读取点 `Info()` 和 `resumeRecord()` 不需要和其它元数据构成同一快照；atomic 让 `SetComment` 不必进入 `s.mu`，也避免把只读路径的锁范围扩大。`SetComment` 更新原子值后调用 `saveResume()`，持久化快照读取最新值。构造函数 `New` / `newDownload` 增加 `comment` 参数；只有 `client.AddTorrent` 和 `LoadFromResume` 两个调用点，新添加 torrent 传空字符串。

选择加参数而不是把 comment 塞进 `InitState`，是因为 comment 属于常规持久化元数据，和 tags/custom 同级，不属于仅 resume 恢复使用的初始化状态。

### 解析规则集中在 Info()

`Download.Info()` 中按“本地值非空则用本地值，否则 `d.info.Comment`”解析。这样 `torrent.list` 和 `client.GetTorrent` 都自动拿到一致结果，不需要每个调用方重复回退逻辑。原始 metainfo comment 保留在 `d.info` 中不被修改。

`client.DownloadInfo` 增加 `Comment` 字段，`torrent.get` 响应增加 `comment`。

### 空字符串表示清除覆盖

这是已确认的产品语义：`torrent.set_comment` 传入 `""` 时把 `downloadState.comment` 置空，后续解析回退到 metainfo。它与 SQLite 列默认值、旧数据行为天然一致，也避免再增加一个 reset 方法。代价是无法刻意把显示值设为空字符串；如果将来需要，可把参数改为可空类型并用 `null` 表示清除，这不会破坏现有语义。

### API 形状

`torrent.set_comment` 请求 `{info_hash, comment}`，返回空结果，实现方式照 `torrent.custom.set`。`info_hash` 校验沿用现有的 40 位十六进制检查。

## Risks / Trade-offs

- [comment 覆盖后无法区分原始值和本地值] → 当前 API 只暴露解析后的值；如果以后需要展示原始值，把它作为新增字段而不是改变现有字段语义。
- [并发保存 resume 时读到半更新状态] → comment 使用原子读写；`resumeRecord()` 读取当下值，与 tags/custom 的锁内快照各自独立，不会出现字段间撕裂。
- [SDK 与后端不同步] → 在 tasks 中显式包含 Python / TypeScript 方法表、类型和 README 更新。
- [migration 在已有数据库上失败] → `ALTER TABLE ... ADD COLUMN` 是 SQLite 的轻量操作，且现有 migration 机制按版本事务应用；失败时启动报错，不会留下半迁移状态。

## Migration Plan

1. 启动时 `migrate()` 自动应用 `0002`，旧行 comment 为空字符串。
2. 旧版本二进制读取新数据库时忽略新增列，可回滚，但回滚后设置的 comment 覆盖不可见。
3. 无额外数据回填步骤。
