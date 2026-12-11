# Tasks

## 1. Resume 存储

- [x] 1.1 新增 `internal/session/store/migrations/0002_add_torrent_comment.sql`（`ALTER TABLE resume ADD COLUMN comment TEXT NOT NULL DEFAULT ''`），验证方式：在旧数据库上启动并确认 migration 成功、`PRAGMA user_version` 递增到 2
- [x] 1.2 `store.Resume` 增加 `Comment string`，并在 `Upsert`、扫描逻辑中读写该列，验证方式：新增 store 往返测试，写入后读取 comment 一致，旧行读取为空字符串

## 2. Download 状态与解析

- [x] 2.1 `Download` 增加 `comment atomic.String` 字段，新增 `Download.SetComment` 并调用 `saveResume`，验证方式：单元测试断言设置后 `Info().Comment` 生效
- [x] 2.2 `New` / `newDownload` 增加 `comment` 参数，更新 `client.AddTorrent` 和 `LoadFromResume` 两个调用点，验证方式：`go build ./...` 通过
- [x] 2.3 `resumeRecord` / `LoadFromResume` 读写 comment，验证方式：单元测试构造设置过 comment 的下载，检查 resume 快照字段并在恢复后仍生效
- [x] 2.4 `Download.Info()` 实现“本地非空优先，否则回退 `d.info.Comment`”，验证方式：单元测试覆盖有覆盖、无覆盖、清除覆盖三种情况

## 3. Client 层

- [x] 3.1 新增 `Client.SetComment`（info hash 不存在时返回错误），`DownloadInfo` 增加 `Comment` 并在 `GetTorrent` 中填充，验证方式：单元测试覆盖成功和 torrent 不存在两种情况

## 4. JSON-RPC

- [x] 4.1 新增 `internal/web/torrent_comment.go` 实现 `torrent.set_comment`，校验 40 位十六进制 info hash，空字符串触发清除逻辑，验证方式：handler 单元测试或 e2e 覆盖设置、清除、非法 hash、未知 torrent
- [x] 4.2 在 `internal/web/web.go` 注册 `setComment`，验证方式：e2e 测试确认方法可调用
- [x] 4.3 `torrent.get` 响应增加 `comment` 字段，验证方式：e2e 测试确认返回值等于覆盖值或 metainfo 原值

## 5. SDK 与文档

- [x] 5.1 Python SDK：`models.py` 增加 set_comment 请求类型和 `TorrentInfo.comment`，`client.py` 增加 `torrent_set_comment`，README 方法表同步，验证方式：`uv run --offline ruff check src/` 和 `uv run --offline ty check src/` 通过
- [x] 5.2 TypeScript SDK：`base-client.ts` 方法表和 `types.ts` 参数/响应类型增加 `torrent.set_comment`，验证方式：`tsc` 类型检查通过（仓库内无 TypeScript SDK README）

## 6. 集成验证

- [x] 6.1 运行 `go test -count=1 -short -race ./...`，确认无回归
- [x] 6.2 运行 `task lint`，确认新增代码通过 lint

## Workflow follow-up

- 按项目 review 要求确认后归档该 change，并验证归档结果。
