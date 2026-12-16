# AGENTS.md

供后续在本仓库协作开发的 AI 编程代理参考。

## 项目概览

这是一个零第三方依赖的 Go 流式代理服务端，用于将**国行 Apple Intelligence** 外部扩展请求（`/v1/sessions/responses` 与 `/v1/sessions/{id}/responses`，原目标为阿里千问 `prod-yabuli.qianwen.com`）实时转换为标准 **OpenAI 兼容的 `/v1/chat/completions`** 流式请求，并以 Apple 专有 SSE 协议逐字流回设备。

已支持并在 iOS 27.3 真机实测通过的三大入口：
- **Siri 问答**（单轮及多轮追问）
- **写作工具「撰写」**（正文实时流式输出 + 3 条修改建议 + 多轮点击建议改写）
- **相机视觉智能**（拍照多模态识图 + 追问）

## 架构与目录分层

保持包依赖严格单向无环；除非用户明确同意，否则不引入第三方 Go 依赖：

```text
cmd/server/main.go             程序入口：参数解析、信号处理、优雅退出
internal/
├── config/                    环境变量与可选 .env 读取、URL 规范化、配置校验
├── protocol/                  Apple /v1/sessions/responses 解析、SSE 编码器、写作流式过滤器、视觉摘要、提示词
├── session/                   并发安全的 10 分钟 TTL 内存多轮会话存储
├── upstream/                  OpenAI /chat/completions 流式客户端（含非流式 JSON 兜底）
└── server/                    HTTP 路由、鉴权中间件、访问日志、三类入口编排
```

包依赖方向：
- `internal/protocol` -> 仅标准库
- `internal/config` -> `internal/protocol`
- `internal/session` -> `internal/protocol`
- `internal/upstream` -> `internal/config`、`internal/protocol`
- `internal/server` -> `internal/config`、`internal/protocol`、`internal/session`、`internal/upstream`
- `cmd/server` -> `internal/config`、`internal/upstream`、`internal/server`

## 常用开发命令

```bash
make run          # 本地运行（自动加载 ./.env 作为未设置系统环境变量的兜底）
make vet          # go vet ./...
make test         # go test -count=1 -race -v ./...
make build        # 构建本地二进制到 bin/siri-proxy
make build-linux  # 交叉编译静态 linux/amd64 二进制
make docker-up    # 通过 docker compose 构建并启动
```

注意：`internal/server` 的集成测试会在 `127.0.0.1:0` 启动本地 `httptest.Server`，需要本地环回端口权限。

## 核心协议硬约束（严禁破坏）

Apple Intelligence 的 `/v1/sessions/responses` **不是** OpenAI 公开的 Responses API（`/v1/responses`）。破坏以下任意一条都会导致 iOS 静默失败（例如提示「写作工具不可用」或「无法创作」）：

1. **SSE HTTP 响应头（`internal/server/handler.go`）**
   - 返回 `Content-Type: text/event-stream; charset=utf-8`、`Cache-Control: no-cache` 和 `X-Accel-Buffering: no`。
   - **严禁发送 `Connection: keep-alive`**。iOS 经由 Surge 等 MITM 代理走 HTTP/2，RFC 7540 §8.1.2.2 明确禁止在 HTTP/2 中出现逐跳 `Connection` 头，发送它会导致 iOS 直接断流报错。
2. **SSE 事件顺序与双重包装格式（`internal/protocol/siri.go`）**
   - 每一帧 SSE 载荷必须双重包装：`event: <事件名>\ndata: {"<事件名>": <载荷>, "type": "<事件名>"}\n\n`。
   - 序列化 JSON 时统一使用 `protocol.MarshalJSON`（已设 `SetEscapeHTML(false)`），避免 `<`、`>`、`&` 被转义为 `\u003c` 等形式。
   - ID 格式：`sess_<uuid-v4>`、`resp_<32位hex>`、`choice_<uuid-v4>`。
   - 首轮（`POST /v1/sessions/responses`）事件顺序：
     `session.created` -> `session.response.created` -> `session.response.choices[].added` -> `...items[].added` -> `...message.content[].added` -> `...text.value.delta`（1..N） -> `...text.value.done` -> `...content[].done` -> `...items[].done` -> `...choices[].completed` -> `...choices[].done` -> `session.response.done`。
   - 所有 delta 片段拼接后必须构成一个合法 JSON 字符串：
     - `chat` / `vision`：`{"content":"...", "suggestions":["", "", ""], "summary": "..."}`
     - `compose`：`{"body":"...", "refinements":["...", "...", "..."]}`（当请求里指定了自定义 `response_format.json_schema.content_property` 时沿用该键名）。
3. **功能识别优先级与模型名约束（`internal/protocol/vision.go`）**
   - 必须**先判断 `vision` 再判断 `chat`**，因为视觉智能的 `group_id`（`siri.visualIntelligenceCamera`）也以 `siri.` 开头。
   - 唤起词清理（`CleanSpeech`，如去掉「嘿 Siri 帮我问千问」）**仅用于 `chat`**，绝不对 `compose` 或 `vision` 执行。
   - `vision` 响应中，`session.response.created.model` 必须保持 `qwenapp-apple-tqa`，而 `session.response.done.model` 必须是 `qwenapp-apple-vqa-siri`。
4. **写作工具流式过滤（`internal/protocol/compose.go`）**
   - `ComposeStreamFilter` 边收边推正文，只对行首可能匹配 `@@@` 分隔符的极短前缀做缓冲，确保 `@@@` 绝不漏进 `body`。
   - 若输出中出现多个 `@@@` 分隔行，以**最后一个**为准；建议不足 3 条时用 `DefaultRefinements` 补齐。
   - 任何涉及过滤器的改动，都必须用多种切片粒度（包含逐字 1 rune/chunk）对比 `SplitCompose` 验证一致性。
5. **多轮会话与追问（`internal/session/store.go`、`internal/server/handler.go`）**
   - Siri 追问（`siri.multimodal.noRTI.boomerang`）和写作工具点击建议改写会请求 `POST /v1/sessions/{session_id}/responses`，且 `input` 中**只包含本轮增量用户消息**。
   - 当 `sessionID != ""` 且 `!session.HasAssistantTurn(messages)` 时，必须从会话缓存前置拼接历史消息、复用原 `sessionID`，并跳过 `session.created`（直接从 `session.response.created` 开始推送）。
   - 回写 `session.Store` 时只存纯净助手文本（`compose` 只存 `body`，不存 `@@@` 和 `refinements`）。
   - 妥善响应 `DELETE /v1/sessions/{session_id}`（返回 `200 OK` 与 `session.deleted`）。
6. **错误展示与请求编码**
   - 通过鉴权与 JSON 解析后，上游错误（网络故障、HTTP 4xx/5xx、空回复、流中断）应返回 HTTP `200` 的合法 Apple SSE 帧，在正文里直接输出可读中文报错，避免 iOS 只显示模糊的不可用提示。
   - 支持 `Content-Encoding: gzip` 请求体解压，且允许最大 16 MiB 请求体以容纳高分辨率相机照片。

## 安全与日志规范

- **默认严格鉴权（Fail-Closed）**：除非显式设置 `ALLOW_UNAUTHENTICATED=true`，否则启动时必须配置 `AUTH_TOKEN`；校验令牌必须使用 `crypto/subtle.ConstantTimeCompare`。
- **`INFO` 日志不记录敏感或隐私内容**：严禁在 `INFO` 级别打印 `API_KEY`、`AUTH_TOKEN`、用户原始输入或模型回答；冗长的 `response_format` schema 与生成的 `refinements` 文本仅放 `DEBUG` 级别。
- **严禁提交 `.env`**：`.env` 已在 `.gitignore` 和 `.dockerignore` 中排除；新增或修改环境变量时需同步更新 `.env.example`。

## 修改完成前自检清单

1. 若配置项或接口路径有变动，同步更新 `.env.example` 与 `README.md`。
2. 为改动补充或更新单元测试 / 集成测试（重点覆盖流式分片边界与协议格式）。
3. 运行 `go vet ./...` 与 `go test -count=1 -race ./...`，确认全部通过。
4. 若调整了 `cmd/` 或 `internal/` 下路径，确认 `Dockerfile` 构建目标仍正确无误。

## Commit 规范

- **Commit 格式**：`<gitmoji> <type>(<scope>): <中文描述>`，如 `🐛 fix(session): 修正多轮会话 id 问题`。

## 文档生命周期

- **架构注释**：复杂度上升时，将架构取舍与设计理由写在代码附近或独立文档中。
- **Spec 与 Plan**：
  - Spec 存于 `docs/superpowers/specs/`（永久文档，实现完成后必须保持准确）；Plan 存于 `docs/superpowers/plans/`（仅开发期使用的临时文档）。
  - 功能完成并验证后：1) 更新 spec 反映最终实现与决策；2) 将 plan 中长期有效的架构决策迁入 spec；3) 删除已完成的 plan。实现细节以源码和测试为准。
