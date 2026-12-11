# torrent-metadata Specification

## Purpose

为单个 torrent 提供可编辑的本地元数据，目前覆盖 comment 字段：用户可以通过 JSON-RPC 设置或清除备注，结果持久化并在重启后保留，且不修改 `.torrent` 文件或其 info hash。

## Requirements

### Requirement: Set torrent comment

系统 SHALL 提供 `torrent.set_comment` JSON-RPC 方法，接受 `info_hash` 和 `comment` 参数，把该 torrent 的 comment 设置为本地的值。`info_hash` 不是 40 位十六进制字符串或 torrent 不存在时，MUST 返回错误且不修改任何状态。

#### Scenario: Set comment on an existing torrent

- **WHEN** 客户端调用 `torrent.set_comment`，传入存在的 torrent 的 `info_hash` 和非空 `comment`
- **THEN** 系统返回空结果，且后续 `torrent.list` 中该 torrent 的 `comment` 为传入值

#### Scenario: Reject invalid info hash

- **WHEN** 客户端调用 `torrent.set_comment`，传入长度或格式非法的 `info_hash`
- **THEN** 系统返回 invalid info hash 错误，且没有任何 torrent 的 comment 被修改

#### Scenario: Reject unknown torrent

- **WHEN** 客户端调用 `torrent.set_comment`，传入合法格式但不存在的 `info_hash`
- **THEN** 系统返回错误，且不新增任何 torrent 状态

### Requirement: Empty comment clears the local override

`torrent.set_comment` 收到空字符串时 MUST 清除该 torrent 的本地 comment 覆盖，而不是把显示值设置为空；清除后 comment MUST 回退为 `.torrent` 中 metainfo 的原始值。

#### Scenario: Clear an existing override

- **WHEN** 某个 torrent 已设置本地 comment，客户端再次调用 `torrent.set_comment` 并传入空字符串
- **THEN** 后续查询该 torrent 的 comment 返回 `.torrent` 中记录的原始 comment

#### Scenario: Clear when no override exists

- **WHEN** 某个 torrent 没有本地 comment 覆盖，客户端调用 `torrent.set_comment` 并传入空字符串
- **THEN** 系统返回成功，且该 torrent 的 comment 仍为 `.torrent` 中的原始值

### Requirement: Comment resolution falls back to metainfo

torrent 的对外 comment 值 SHALL 遵循“本地覆盖优先，否则使用 metainfo”的解析规则。本地覆盖 MUST NOT 修改 `.torrent` 文件内容，也 MUST NOT 改变 info hash。

#### Scenario: Override takes precedence

- **WHEN** torrent 同时具有 metainfo 原始 comment 和本地覆盖
- **THEN** `torrent.list` 返回本地覆盖值

#### Scenario: Fallback without override

- **WHEN** torrent 没有本地覆盖且 metainfo 中存在 comment
- **THEN** `torrent.list` 返回 metainfo 中的原始 comment

### Requirement: Comment override persists across restart

本地 comment 覆盖 MUST 与 torrent 的 resume 状态一起持久化，并在进程重启、从 resume 恢复后继续生效。没有 comment 覆盖的旧 session 数据 MUST 正常加载并回退到 metainfo。

#### Scenario: Restart preserves the override

- **WHEN** 设置本地 comment 后进程重启并从 resume 恢复
- **THEN** 恢复后的 torrent 仍返回该本地 comment

#### Scenario: Old session without comment column data

- **WHEN** 从没有 comment 覆盖的旧 session 数据恢复 torrent
- **THEN** torrent 正常加载，comment 为 metainfo 中的原始值

### Requirement: Torrent detail exposes comment

`torrent.get` 的响应 SHALL 包含解析后的 `comment` 字段，使调用方无需依赖 `torrent.list` 即可读取当前 comment。

#### Scenario: Get torrent returns comment

- **WHEN** 客户端调用 `torrent.get` 查询一个 torrent
- **THEN** 响应中的 `comment` 等于本地覆盖值或 metainfo 原始值
