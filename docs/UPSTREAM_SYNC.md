# 上游同步说明

## 原则

- 定制逻辑尽量放独立文件，上游文件只保留最小接入点，不改上游公开函数签名。
- 合并时保留核心保护：Emby 分页校验、限流、认证刷新、索引失败不丢旧数据。
- 不整仓格式化，不用整文件 ours / theirs 覆盖冲突。
- 后端与 `../OpenList-Frontend` 是两个独立仓库，分开合并和验证。

## 后端边界

| 功能 | 独立实现 | 同步时重点检查的接入点 |
| --- | --- | --- |
| Emby 请求、认证、媒体详情 | `drivers/emby/client.go`、`auth.go`、`items.go` | `driver.go`、`util.go` |
| Emby 继续观看 | `drivers/emby/resume.go`、`resume_lookup.go` | `internal/driver/driver.go`、`internal/op/fs.go`、`internal/op/cache.go`、`internal/fs/`、`server/handles/fsread.go` |
| 驱动原生搜索与本地索引融合 | `internal/driver/search.go`、`internal/search/driver_search.go`、`drivers/emby/search.go` | `internal/search/search.go`、`drivers/emby/types.go`、`drivers/emby/util.go`、`server/handles/search.go`、`server/handles/setting.go`、`server/middlewares/search.go`、`server/router.go` |
| Emby 播放、附属资源、Web 代理 | `drivers/emby/playback.go`、`sidecar.go`、`proxy.go` | `driver.go`、`types.go` |
| Emby 代理路由与签名 | `server/handles/emby_proxy.go`、`server/middlewares/emby.go`、`internal/sign/emby.go` | `server/router.go`、`server/common/proxy.go`（注意上游已新增 `server/handles/emby.go` 提供 `/@emby` 服务端 API，勿混用） |
| 代理请求头白名单 | `internal/net/header_allowlist.go` | `internal/model/args.go`、`internal/stream/util.go`、`server/common/proxy.go`（保持上游 `ProcessHeader` 两参数签名不变） |
| Immich 驱动 | `drivers/immich/` | `drivers/all.go` |
| 弹幕 | `internal/danmaku/`、`server/handles/danmaku.go` | `server/router.go`、`internal/bootstrap/data/setting.go`、`internal/conf/const.go` |
| 固定存储遍历与索引保护 | `internal/fs/walk_storage.go`、`internal/search/build_progress.go`、`request_rate_limit.go`、`internal/search/searcher/counter.go`、`internal/search/db/count.go`、`internal/search/db_non_full_text/count.go` | `internal/search/build.go`、`util.go`、`internal/db/searchnode.go`、`server/handles/index.go`、`internal/model/search.go`、`internal/op/recursive_list.go`、`server/handles/scan.go` |
| 索引请求限流 | `internal/net/request_rate_limit.go` | `drivers/base/client.go`、`internal/net/serve.go`、`internal/op/fs.go` |

几个刻意保留的上游差异：

- `internal/search/build.go` 按具体存储容错遍历：目录报错后跳过并继续扫描其余目录与存储；支持按前缀删除的索引后端（DB / Meilisearch）按存储独立提交、部分失败目录按目录级增量同步并保留失败目录旧索引；Bleve 在已有旧索引且存在异常时保留旧索引。
- Emby 列表分页继续校验 `TotalRecordCount`，避免把异常或截断的响应当成空目录。
- 继续观看的目录和搜索先用所有分页中已知的 `SeasonId` 补齐对应的 `SeriesId`，再按 Resume 返回顺序聚合。每部剧的首条记录决定当前季和当前集，缺少播放时间时不补查详情。仅单文件批量获取媒体源，按季打开后再取整季。首次列目录和缓存重排都要遵守 `PreserveListOrder`，并将 `preserve_order` 返回给网页。
- Emby 原生搜索不受存储的 `DisableIndex` 设置影响，与本地索引同时查询并优先保留原生命中。全局索引关闭时仍可调用 `/api/fs/search`，并通过 `/api/public/settings` 返回 `search_available` 供前端展示搜索入口。融合结果未拉取完时，`total` 为估算值。
- Emby 播放保留原始流优先、可选转码、会话上报、字幕、STRM 与代理签名。
- `.github/workflows/publish_emby_image.yml` 保留 fork 的前端仓库和镜像发布目标，随 `go.mod` 同步更新 Go 版本。

## 同步步骤

```sh
git fetch upstream
git log --left-right --oneline HEAD...upstream/main
git diff --stat upstream/main...HEAD
git merge upstream/main
```

按上表逐处解决冲突后，至少跑一遍测试：

```sh
go test ./drivers/emby ./drivers/immich ./internal/search ./internal/fs ./internal/danmaku ./internal/net ./server/common ./server/handles
go test -race ./drivers/emby ./drivers/immich ./internal/search ./internal/fs
```

注意检查上游在结构体或上下文中新加的字段是否影响到定制代码（例如 `SharingListArgs.ClientIP`、`conf.ThumbnailBaseURLKey`）。

## 当前同步基线

- 2026-11-30 已合并上游 `ef02ff04`（合并提交 `89f51927`）。
