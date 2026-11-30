# Text Image Invisible Watermark Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 让不同用户或不同任务生产同一本小说时，文字页肉眼完全一致，但最终上传文件指纹不同；同一任务续跑保持稳定，并修复撞车后仍复用旧合集的问题。

**Architecture:** 保留任务级 `renderUniquenessSeed`。本地文字页渲染时把种子编码成 128 位多像素最低位标记，保证本地成品跨任务不同且同任务稳定；N8 上传前完成压缩/转码后，再根据任务、书、合集、页码和源文件摘要生成每页 HMAC，写入最终像素和 PNG 私有摘要，随后才计算 MD5。撞车自愈会清除旧合集与未确认发布状态，并退回整本渲染阶段。

**Tech Stack:** Go 1.22+、标准库 `crypto/hmac` / `crypto/sha256` / `hash/crc32` / `image` / `image/png`、现有 `batchfactorytext`、`n8comic`、`httpapi` 测试框架。

## Global Constraints

- [ ] 只修改小说文字页链路，不给漫画图、角色图、场景图或用户上传图加水印。
- [ ] 不把用户名、手机号、邮箱、书名、原文或原始任务标识写入图片元数据。
- [ ] 不自动重跑旧任务，不调用真实 N8，不发布生产环境。
- [ ] 保留当前脏工作区的无关文件，只提交本计划涉及的精确文件。
- [ ] 直接在用户指定的 `v88` 维护分支工作，不新建分支或 worktree。

---

## Task 1: 把本地渲染标记从三种结果扩展为 128 位

**Files:**
- Modify: `backend/internal/batchfactorytext/render_test.go`
- Modify: `backend/internal/batchfactorytext/render.go`

- [ ] 在 `render_test.go` 新增回归测试：1000 个不同种子渲染相同内容，输出 SHA-256 不得重复；旧实现会因为只有三个通道而失败。
- [ ] 运行 `go test ./internal/batchfactorytext -run 'TestRenderUniquenessSeed' -count=1`，确认测试按预期失败，失败原因是输出重复。
- [ ] 新增像素差异测试：同一底图加标记后，只允许 RGB 通道变化，单通道差值不超过 1，透明度不变；同一种子重复写入必须稳定。
- [ ] 将 `applyUniquenessSeed` 改为把 SHA-256 的前 128 位稳定写入右下角安全区域的 128 个像素，每个像素只设置一个 RGB 通道最低位。
- [ ] 重新运行聚焦测试，确认通过；再运行 `go test ./internal/batchfactorytext -count=1`。
- [ ] 提交 Task 1 的精确文件。

## Task 2: 在真实 N8 最终上传字节上写入每页隐形摘要

**Files:**
- Modify: `backend/internal/n8comic/client.go`
- Create: `backend/internal/n8comic/invisible_watermark.go`
- Create: `backend/internal/n8comic/invisible_watermark_test.go`
- Modify: `backend/internal/httpapi/batch_factory_text_publish.go`
- Modify or create focused tests under: `backend/internal/httpapi/*text_publish*_test.go`

- [ ] 先在 `n8comic` 写失败测试：同一 PNG 经真实 `compressImageForUpload` 后，用不同水印摘要处理，最终 MD5 必须不同；同一摘要必须字节稳定。
- [ ] 写失败测试验证 PNG 私有摘要存在，但解码后的内容不包含原始用户、任务、书名或原文；像素最大变化不超过 1。
- [ ] 写失败测试覆盖被压缩/转码的上传路径，证明水印是在压缩之后形成且不同摘要仍得到不同最终签名。
- [ ] 运行 `go test ./internal/n8comic -run 'Test.*InvisibleWatermark' -count=1`，确认因为功能缺失而失败。
- [ ] 给 `n8comic.ImageInput` 增加可选的内部水印摘要字段；在 `prepareImageUpload` 和复用签名计算路径中统一调用最终水印处理，确保 MD5 在水印完成后计算。
- [ ] 在 `invisible_watermark.go` 实现最终像素标记；PNG 额外插入 `yzcm.render` 私有文本块，只写不可逆截断摘要。
- [ ] 在文字发布器中用 `HMAC-SHA256(task_seed, owner/batch/book/collection/page ordinal/source SHA/render version)` 生成每页摘要并放入 `ImageInput`；漫画链路不设置该字段。
- [ ] 写/补充 HTTP API 测试：相同任务同一页摘要稳定，不同 owner、batch、book、collection、ordinal 或源 SHA 至少一项变化时摘要不同，且返回值不包含这些原始字段。
- [ ] 运行 `go test ./internal/n8comic ./internal/httpapi -run 'InvisibleWatermark|TextPublishWatermark' -count=1`，确认通过；再运行两个包的相关发布测试。
- [ ] 提交 Task 2 的精确文件。

## Task 3: 修复图片撞车自愈仍固定旧合集

**Files:**
- Modify: `backend/internal/httpapi/batch_factory_automation_test.go`
- Modify: `backend/internal/httpapi/automation_status.go`

- [ ] 扩展 `TestNormalizeTextPublishCollisionSelfHeal`：准备旧的 `textPendingPublishCollectionId`、`textCollectionId`、图片 ID/签名、发布意图和未确认回执字段，断言自愈后全部清除，阶段变为 `text_render`。
- [ ] 运行 `go test ./internal/httpapi -run TestNormalizeTextPublishCollisionSelfHeal -count=1`，确认旧代码失败在“旧指针仍存在”。
- [ ] 最小修改撞车自愈分支：换种子后清除旧合集、图片、签名、发布意图与未确认回执字段，设置 `stage=text_render`，保留原文、分页、排版和发布配置，并继续保持每本书只自愈一次。
- [ ] 再次运行聚焦测试并确认通过；运行相关恢复与自动化测试组。
- [ ] 提交 Task 3 的精确文件。

## Task 4: 总体验证与本机运行验收

**Files:**
- Modify only if a test exposes a scoped defect in the files above.

- [ ] 运行 `gofmt` 处理本次所有 Go 文件。
- [ ] 运行 `go test ./internal/batchfactorytext ./internal/n8comic ./internal/httpapi -count=1`。
- [ ] 运行后端全量测试 `go test ./... -count=1`，记录任何与本次无关的既有失败，不擅自修改无关模块。
- [ ] 按项目既有 Go embed 流程构建本地二进制；不部署生产环境。
- [ ] 只在不触发真实 N8 上传的前提下，启动/重启确认过的本机 4001 运行实例，并检查 `/health`、`/api/runtime-build-info` 以及本地模拟发布测试结果。
- [ ] 用 `git diff --check`、`git status --short` 和精确 diff 检查没有夹带无关修改。
- [ ] 按 `superpowers:verification-before-completion` 重新运行最终证据命令，再汇报已完成范围、测试结果、提交 SHA、尚未执行的线上/旧任务恢复范围。

## Execution Result (2026-11-30)

- [x] 本地渲染标记已从三个可能结果扩展为 128 位多像素标记；1000 个任务种子回归测试无重复。
- [x] 最终 N8 上传字节会在压缩/转码后增加每页独立隐形标记；PNG 只保存不可逆私有摘要。
- [x] 同一任务摘要稳定，不同用户、任务、书、合集、页码或源文件摘要会产生不同结果。
- [x] `IMAGE_ALREADY_IN_CAROUSEL` 自愈会清除旧合集、旧发布意图、旧图片 ID/签名和未确认回执引用，并退回 `text_render`。
- [x] 相关包测试和后端全量 `go test ./... -count=1` 通过。
- [x] 本机 Go embed 二进制已重建并在 4001 启动，`/health` 与 `/api/runtime-build-info` 校验通过。
- [x] 未执行真实 N8 上传、历史任务重跑、远端推送或生产部署。

