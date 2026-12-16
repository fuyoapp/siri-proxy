# Siri Proxy

将国行 Apple Intelligence（Siri 问答、写作工具「撰写」、相机视觉智能）的 `/v1/sessions/responses` 协议实时流式转换为标准 OpenAI `/v1/chat/completions` 请求，并以 Apple SSE 协议逐字流回 iPhone / Mac。

## 特性

- **零第三方依赖**：纯 Go 标准库实现，多阶段静态编译为单一二进制（约 7 MB）。
- **真·逐字流式输出**：Siri 问答、视觉智能、写作工具（实时过滤 `@@@` 分隔符并在末尾回填 3 条 `refinements`）全部实时流式返回。
- **多轮会话上下文**：内置 10 分钟 TTL 内存会话存储，完整支持 Siri 多轮追问、写作工具连续点击建议改写（`POST /v1/sessions/{id}/responses`）及会话清理（`DELETE /v1/sessions/{id}`）。
- **安全隔离**：大模型 `API_KEY` 仅保存在服务端环境变量中，客户端仅持有独立 `AUTH_TOKEN`。

## 项目结构

```text
.
├── cmd/
│   └── server/
│       └── main.go              # 程序入口：读取配置、装配依赖、HTTP 服务与优雅关闭
├── internal/
│   ├── config/                  # 环境变量与 .env 加载、URL 规范化与校验
│   ├── protocol/                # Apple /v1/sessions/responses 协议解析、SSE 流式编码、写作流式过滤、视觉摘要
│   ├── session/                 # 并发安全的 10 分钟 TTL 多轮会话缓存
│   ├── upstream/                # OpenAI 兼容 /chat/completions 流式客户端（含非流式 JSON 兜底）
│   └── server/                  # HTTP 路由、鉴权、访问日志、三类入口编排与集成测试
├── .github/
│   └── workflows/
│       └── docker.yml           # GitHub Actions：测试与双架构镜像构建推送（GHCR + Docker Hub）
├── Dockerfile                   # 多阶段跨平台构建（linux/amd64、linux/arm64，alpine:3.21 非 root 运行）
├── docker-compose.yml           # VPS 一键部署配置
├── Makefile                     # 常用开发、测试、构建命令
├── .env.example                 # 环境变量模板
└── go.mod
```

## 快速开始

### 本地开发

```bash
cp .env.example .env
# 编辑 .env，填写 BASE_URL / API_KEY / MODEL_NAME / AUTH_TOKEN
make run
```

运行测试与静态检查：

```bash
make vet
make test
```

### VPS + Docker 部署

```bash
cp .env.example .env
# 建议生成随机 AUTH_TOKEN：openssl rand -hex 24
vim .env

docker compose up -d --build
curl http://127.0.0.1:8080/healthz
# {"status":"ok"}
```

### GitHub Actions 自动构建镜像（GHCR + Docker Hub）

工作流定义在 [`.github/workflows/docker.yml`](.github/workflows/docker.yml)，会在构建前先执行 `go vet` 和 `go test -race`，通过后构建 `linux/amd64` 与 `linux/arm64` 双架构镜像并同时推送到 **GitHub Packages（GHCR）** 和 **Docker Hub**：

- **推送 Tag**（如 `v0.1` 或 `v1.0.0`）：自动去掉开头的 `v` 前缀，推送 `0.1`（或 `1.0.0`）和 `latest` 两个标签。
- **合并 PR/MR 到 `main`**：仅推送对应合并提交的短哈希标签（`sha-<7位哈希>`），不覆盖 `latest`；直接推送 `main` 分支不触发构建。

使用前请在 GitHub 仓库的 **Settings → Secrets and variables → Actions** 中配置 Docker Hub 凭据：

| 名称 | 类型 | 必填 | 说明 |
| :--- | :--- | :--- | :--- |
| `DOCKERHUB_USERNAME` | Secret 或 Variable | 是 | Docker Hub 用户名 |
| `DOCKERHUB_TOKEN` | Secret | 是 | Docker Hub Personal Access Token（需具备 Read & Write 权限） |
| `DOCKERHUB_IMAGE_NAME` | Variable | 否 | 自定义 Docker Hub 镜像名（默认使用 GitHub 仓库名） |

> GHCR 使用内置 `GITHUB_TOKEN` 自动登录推送，无需额外配置密钥。

## 反向代理与 HTTPS（重要：关闭 SSE 缓冲）

建议在 VPS 上用 **Caddy** 或 **Nginx** 为本服务提供 HTTPS。

### Caddy 示例

```caddyfile
siri.example.com {
    reverse_proxy 127.0.0.1:8080 {
        flush_interval -1
    }
}
```

### Nginx 示例

```nginx
server {
    listen 443 ssl http2;
    server_name siri.example.com;

    client_max_body_size 16m;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;

        # 必须关闭缓冲，确保逐字 SSE 实时流回设备
        proxy_buffering off;
        proxy_cache off;
        proxy_read_timeout 180s;
    }
}
```

## 环境变量说明

| 变量 | 必填 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `BASE_URL` | 是 | - | OpenAI 兼容接口根地址（如 `https://api.openai.com/v1`；只填域名时自动补 `/v1`） |
| `API_KEY` | 否 | 空 | 上游模型 API Key（本地模型无需鉴权时可留空） |
| `MODEL_NAME` | 是 | - | 默认模型名（用于 Siri 对话，及未单独指定的其他功能） |
| `AUTH_TOKEN` | 是* | - | 客户端访问本服务的 Bearer Token（*除非显式设置 `ALLOW_UNAUTHENTICATED=true`） |
| `COMPOSE_MODEL_NAME` | 否 | 同 `MODEL_NAME` | 写作工具「撰写」专用模型 |
| `VISION_MODEL_NAME` | 否 | 同 `MODEL_NAME` | 视觉智能（相机识图）专用多模态模型 |
| `VISION_ENABLED` | 否 | `true` | 设为 `false` 时关闭识图（非多模态模型可关闭） |
| `MAX_TOKENS` | 否 | `0`（不限制） | 最大输出 token（推理模型建议保持不填） |
| `MAX_TOKENS_FIELD` | 否 | `max_tokens` | 长度参数名（部分新模型需 `max_completion_tokens`） |
| `REQUEST_TIMEOUT` | 否 | `120s` | 上游请求总超时时间（如 `120s` 或 `120`） |
| `TIMEZONE` | 否 | `Asia/Shanghai` | 注入系统提示词的本地时区 |
| `CONTINUE_URL` | 否 | `https://m.qianwen.com/` | 回答底部「继续对话」链接 |
| `LOG_LEVEL` | 否 | `info` | `debug` / `info` / `warn` / `error` |
| `SYSTEM_PROMPT` / `COMPOSE_PROMPT` / `VISION_PROMPT` | 否 | 内置提示词 | 分别覆盖 Siri / 写作工具 / 视觉智能的系统提示词 |
