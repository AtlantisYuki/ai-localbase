# AI LocalBase

一个本地优先的 AI 知识库与三层记忆系统，面向个人与小团队的长期文档沉淀、版本演进与精准问答。系统在向量检索（RAG）之上引入 **L1 权威规则（Explicit Rules）+ L2 原子事实状态机（Facts）+ Evergreen Wiki 主题总结** 三层知识架构，提供全新 v2 Web 管理后台、后台自动学习管线，以及 35 个标准化 MCP 工具接口，支持 Ollama 与任意 OpenAI 兼容模型接入。

后端基于 Go + Gin，前端基于 React + Vite + TypeScript，向量数据库使用 Qdrant，结构化状态与会话/操作日志保存在本地 JSON 与 SQLite 中。

## 项目来源与演进脉络

本项目经过两次开源 Fork 持续演进，特此说明上游来源并致谢原项目作者与贡献者：

1. **原始上游（一次 Fork）**：[`veyliss/ai-localbase`](https://github.com/veyliss/ai-localbase)
   - 奠定了本地优先 RAG 知识库基础架构，包括 Go + Gin 后端、React + Vite + TypeScript 前端、Qdrant 向量检索、Ollama / OpenAI 兼容模型接入、TXT / Markdown / PDF / XLSX / CSV 文档解析以及 Docker Compose 编排。
2. **二次上游（二次 Fork）**：[`404nffff/ai-localbase`](https://github.com/404nffff/ai-localbase)（`local` 分支）
   - 在原始上游基础上演进了 MCP HTTP 服务、文档标准化 Markdown 归档与知识库导出、内置 Ollama 服务编排、知识库健康诊断、结构化表格查询以及自动化 Wiki 整理与并发队列控制。
3. **当前仓库**：[`AtlantisYuki/ai-localbase`](https://github.com/AtlantisYuki/ai-localbase)（`local` 分支）
   - 面向多版本业务制度与长期工程文档演进场景继续深度改造，落地了三层防幻觉记忆架构（L1 权威规则 / L2 原子事实局部覆盖 / Wiki v4 常青主题页）、长文 `evidenceId` 引文核验与多批次实时进度、35 个标准下划线命名 MCP 工具与服务端异步写入、分块章节向量化、Qdrant 命名卷持久化与零向量检测、Ollama GPU 加速以及全站 v2 管理后台重构。

## 界面预览

> 说明：以下为早期版本界面参考图；当前分支前端已全面升级为 v2 管理后台（固定左栏主导航 + 后台学习任务抽屉 + 知识库三标签工作台 + 四分类设置中心，支持亮/暗双主题）。

### 首页

![首页预览](./assets/home-page.png)

## 功能特性

### 核心能力

- 知识库管理：创建、删除知识库，三标签统一工作台（`原始文件` / `AI 知识` / `权威规则`）
- 多格式文档上传与索引：支持 TXT、Markdown、PDF、XLSX、CSV 上传解析与目录批量导入
- Markdown 归档与导出：上传及更新文档同步生成标准化 Markdown 归档，支持整库导出 `zip`（含 `manifest.json`、原始归档）及知识库 Wiki / 权威规则 / 原子事实导出
- 持久化与存储可靠性：聊天记录与操作日志持久化至本地 SQLite；Qdrant 使用 Docker 命名卷 `qdrant_storage`（规避 Windows/WSL 宿主机挂载重启向量归零），健康检查内置零向量抽样检测
- 内置 Ollama GPU 加速：Docker Compose 默认开启 NVIDIA GPU 支持，按需切换纯 CPU 或外部模型服务

### 三层防幻觉知识架构（L1 / L2 / Wiki v4）

- **L1 权威规则（Explicit Rules）**：人工确认的顶层现行硬口径强约束，按库隔离并自动置顶注入问答系统提示词，支持 `supersedesId` 原子替代与归档留痕；自动学习流程严禁越权改写 L1，发现冲突时自动挂起待人工裁决
- **L2 原子事实要点（Facts）**：自动从原文提炼原子事实并执行逐字引文核验，维护 `active / superseded / conflict / archived` 状态机；多版本文档按业务日期时间线演进，支持**局部覆盖**（仅淘汰发生变更的旧条款，同文档未变条款继续生效），并支持一键升格为 L1 权威规则
- **Evergreen Wiki 主题总结**：将多份同主题来源持续归并为常青主题页，保留历史修订回溯；`002-施工文档`、`003-测试文档`、`Debug` 等过程稿自动跳过编译，减少知识噪点
- **长文可靠编译与实时进度**：分段提取采用结构化 `evidenceId` + 三级安全引文对齐；多批次归并自动保底保留前批已核验引文与页面并即时冻结产出要点；后台学习抽屉与文件列表实时展示 `子任务：X/Y` 进度，区分网络建连超时（自动瞬时重连）与模型思考超时（30–1800 秒可配），并自动收口过期旧版/过程稿历史失败任务
- **可视化人工裁决**：冲突要点与一致性异常统一收口至「AI 知识 → 待确认」，支持 `方案 A vs 方案 B` 并排对比原文与来源，一键采纳胜出项、淘汰旧项并关闭提醒

### 模型接入能力

- 原生支持 Ollama 聊天与嵌入调用，支持 OpenAI 兼容 API 接入
- Chat 与 Embedding 可分别配置 Provider、Base URL、Model、API Key，内置一键连通性测试
- 模型调用失败时提供友好降级提示，并区分网络建连中断与响应超时

### 三层检索增强能力

- 分块向量化自动补全文档名与 Markdown 章节路径，提升按标题与文件名定位命中率
- `scope` 支持 `auto` / `source` / `wiki` / `fact` 与 `topK` 透传；`auto` 模式下执行三层配额召回与来源血缘去重，避免同源原文与派生知识重复占坑
- 检索结果与上下文携带 `kind`、`documentDate`、`uploadedAt`、`section`、`sourceDocumentIds` 等元数据，遵循严格仲裁优先级：`当前对话明确指示 > L1 权威规则 > L2 现行要点 / Wiki > 原始历史文档`
- 支持关键词覆盖重排、MMR 去冗余、低置信度二次扩召回、嵌入缓存及可选 Hybrid Search / Semantic Reranker / Query Rewrite / Semantic Cache / Context Compression
- 支持针对 XLSX / CSV 的确定性结构化数据查询（预览、筛选、计数、极值、均值、分组统计）

### 全站 v2 管理后台

- 固定 68px 垂直主导航（`对话` / `知识库` / `设置`），左下角常驻后台任务状态胶囊与亮/暗主题切换，点击滑出全站/单库「后台学习任务」抽屉
- 知识库支持库内一键「去提问」、独立检索验证弹窗「搜一下」、单状态语义胶囊文件表与失败行直达重试
- 四分类设置中心：`模型服务`、`学习引擎`（总开关、并发数 1–20、超时 30–1800s、分库自动学习开关）、`外部接入`（MCP 配置复制）、`维护与日志`（搜索索引健康检查/重建与四维操作日志筛选）

## 适用场景

- 本地个人与团队工程知识库（沉淀需求设计、现行口径与历史变更）
- 多版本规章制度、产品口径演进与零幻觉防冲突问答
- AI Coding Agent 通过 MCP 接入长期项目记忆与知识检索
- 自托管 RAG 检索策略实验与离线评测

## 技术栈

| 层级 | 技术 |
|------|------|
| 后端 | Go 1.25 + Gin |
| 前端 | React 18 + Vite 5 + TypeScript (Node.js 22) |
| 向量数据库 | Qdrant (Docker 命名卷持久化) |
| 文档解析 | TXT / Markdown / PDF / XLSX / CSV |
| 数据持久化 | JSON + SQLite（聊天记录与操作日志） |
| 模型接口 | Ollama / OpenAI Compatible API |
| 外部接入 | OpenAI Compatible Chat API / MCP Streamable HTTP（35 工具） |
| 部署方式 | 本地开发启动 / Docker Compose |

## 项目结构

```text
ai-localbase/
├── backend/
│   ├── main.go
│   ├── internal/
│   │   ├── config/
│   │   ├── handler/
│   │   ├── model/
│   │   ├── router/
│   │   ├── service/
│   │   └── util/
│   ├── eval/
│   └── data/
├── frontend/
│   ├── src/
│   ├── package.json
│   └── vite.config.ts
├── docker/
├── docs/
├── docker-compose.yml
├── docker-compose.qdrant.yml
└── docker-compose.app.yml
```

## 启动方式

### 方式一：本地开发启动

适合日常开发、调试接口、修改前端页面。

#### 1. 环境要求

- Go 1.25+
- Node.js 22+（建议 20+）
- Docker Desktop（用于启动 Qdrant 或完整 Compose 栈）
- Ollama，或任意 OpenAI 兼容模型服务

#### 2. 启动 Qdrant

在项目根目录执行：

```bash
docker compose -f docker-compose.qdrant.yml up -d
```

启动后默认地址：

- HTTP: `http://localhost:6333`
- gRPC: `localhost:6334`

#### 3. 启动后端

```bash
cd backend
go run .
```

后端默认监听：`http://localhost:8080`

首次启动会自动创建：

- `backend/data/uploads/`（原始文档、Markdown 归档及 Wiki 快照）
- `backend/data/staging/`（异步上传与索引任务暂存）
- `backend/data/app-state.json`（应用配置、知识库、L1 权威规则与 L2 原子事实状态）
- `backend/data/chat-history.db`（聊天记录 SQLite）
- `backend/data/operation-logs.db`（系统操作日志 SQLite）

#### 4. 启动前端

```bash
cd frontend
npm install
npm run dev
```

前端默认地址：`http://localhost:3000`

#### 5. 一键启动前后端

如果你希望在一个控制台里同时启动后端和前端，并通过 `Ctrl+C` 一次停止两个服务，可以在项目根目录执行：

```bash
./start-dev.sh
```

---

### 方式二：Docker Compose 本地构建启动（当前分支推荐）

适合直接运行当前仓库最新特性（L1/L2 三层记忆、v2 管理后台、35 项 MCP 工具、Qdrant 命名卷与 Ollama GPU 支持）。

如需自定义 Docker Compose 使用的环境变量，可先参考根目录的 `.env.example` 生成 `.env`：

```bash
cp .env.example .env
```

其中可直接在 `.env` 中修改宿主机端口映射：

- `PORT_BIND_HOST`
- `BACKEND_PORT`
- `FRONTEND_PORT`
- `OLLAMA_PORT`
- `QDRANT_HTTP_PORT`
- `QDRANT_GRPC_PORT`
- `BACKEND_BIND_HOST`
- `FRONTEND_BIND_HOST`
- `OLLAMA_BIND_HOST`
- `QDRANT_HTTP_BIND_HOST`
- `QDRANT_GRPC_BIND_HOST`

端口绑定规则如下：

- `PORT_BIND_HOST`：全局默认绑定地址，默认建议为 `127.0.0.1`
- 单项 `*_BIND_HOST` 留空时，会继承 `PORT_BIND_HOST`
- 想只允许本机访问时，设置为 `127.0.0.1`
- 想对局域网或公网开放时，设置为 `0.0.0.0`

例如：

```bash
PORT_BIND_HOST=127.0.0.1
BACKEND_BIND_HOST=0.0.0.0
OLLAMA_BIND_HOST=0.0.0.0
```

这表示前端与 Qdrant 默认只监听本机，而后端和 Ollama 对外开放。

同时，`docker-compose` 当前也会直接读取这些关键后端配置：

- `APP_AUTH_TOKEN`
- `OLLAMA_BASE_URL`
- `QDRANT_VECTOR_SIZE`
- `QDRANT_TIMEOUT_SECONDS`
- `QDRANT_API_KEY`

在项目根目录执行：

```bash
docker compose up -d --build
```

编排说明：

- `qdrant` 使用 Docker 命名卷 `qdrant_storage` 持久化向量文件，避免 Windows/WSL 宿主目录挂载导致重启后向量归零；
- 内置 `ollama` 服务默认配置 `gpus: all` 以启用 NVIDIA GPU 加速，模型文件持久化到本地 `ollama_storage/`；若部署在无 GPU 主机上，请先移除 `docker-compose.yml` 中的 `gpus: all` 行；
- 日常仅改动后端或前端代码时，建议只重建对应服务，不触碰向量库与模型容器：
  - 仅重建后端：`docker compose up -d --build --no-deps backend`
  - 仅重建前端：`docker compose up -d --build --no-deps frontend`

默认启动以下服务：

| 服务 | 地址 |
|------|------|
| 前端 | `http://localhost:4173` |
| 后端 | `http://localhost:8080` |
| Ollama API | `http://localhost:11434` |
| Qdrant HTTP API | `http://localhost:6333` |
| Qdrant gRPC | `localhost:6334` |

如果你在 `.env` 中修改了 `BACKEND_PORT`、`FRONTEND_PORT`、`OLLAMA_PORT`、`QDRANT_HTTP_PORT`、`QDRANT_GRPC_PORT` 或对应的 `*_BIND_HOST`，上面的访问地址也会随之变化。

---

### 方式三：使用上游预构建镜像快速部署

> 注意：`docker-compose.prod.yml` 拉取的是原始上游 [`veyliss/ai-localbase`](https://github.com/veyliss/ai-localbase) 的 GHCR 预构建镜像，不包含本分支新增的三层记忆架构、Wiki v4 编译引擎、v2 管理后台及扩展 MCP 工具。如需体验当前分支完整能力，请使用上方的**方式二：Docker Compose 本地构建启动**。

如果你希望快速体验原始上游镜像，可先准备 `.env`：

```bash
cp .env.example .env
```

如果需要避开本机已有端口占用，也可以直接修改 `.env` 中的 `BACKEND_PORT`、`FRONTEND_PORT`、`QDRANT_HTTP_PORT`。

```bash
docker compose -f docker-compose.prod.yml up -d
```

默认前端地址：`http://localhost:4173`  
默认后端地址：`http://localhost:8080`

生产编排同样会启动：

- `qdrant`
- `ollama`
- `backend`
- `frontend`

> 📖 了解更多镜像构建、版本管理和部署细节，请查看 [Docker 镜像与部署指南](./DOCKER_DEPLOY.md)

---

### 方式四：仅启动应用编排

如果你希望单独使用项目提供的完整应用编排文件，也可以执行：

```bash
docker compose -f docker-compose.app.yml up --build
```

该文件同样会启动：

- `qdrant`
- `ollama`
- `backend`
- `frontend`

### Docker Compose 拉取新模型

如果你已经通过 Docker Compose 启动了内置 Ollama，需要继续拉取新的聊天或 Embedding 模型，可在项目根目录执行：

常用模型包括聊天模型 `qwen3.5:0.8b` 和 Embedding 模型 `nomic-embed-text`。

```bash
docker compose exec ollama ollama pull <模型名>
docker compose exec ollama ollama list
```

例如：

```bash
docker compose exec ollama ollama pull qwen3.5:0.8b
docker compose exec ollama ollama pull nomic-embed-text
docker compose exec ollama ollama pull llama3.2
docker compose exec ollama ollama pull bge-m3
docker compose exec ollama ollama list
```

如果你使用的是生产编排，则把命令中的 Compose 文件切到 `docker-compose.prod.yml`：

```bash
docker compose -f docker-compose.prod.yml exec ollama ollama pull <模型名>
docker compose -f docker-compose.prod.yml exec ollama ollama list
```

## 快速使用流程

### 遇到问题？

如果在启动或使用过程中遇到问题，请查看 [故障排查指南](./TROUBLESHOOTING.md)，涵盖常见错误诊断、Docker + Ollama 集成、模型调用失败等问题的解决方案。

### 1. 配置模型与学习引擎

打开前端后，进入左侧「设置」页面：

- 在 **模型服务** 中分别配置 Chat 与 Embedding 模型，并点击连通性测试验证可用性；
- 在 **学习引擎** 中配置后台自动学习总开关、并发任务数（1–20）、单次模型思考超时（30–1800 秒）以及各知识库的自动学习开关；
- 如需接入 AI Agent 客户端，可在 **外部接入** 中一键复制 MCP 配置。

![设置页面（早期版本参考）](./assets/setting.png)

#### Ollama 示例

**Chat 配置**

- Provider: `ollama`
- Base URL: `http://ollama:11434`（Docker Compose 默认）或 `http://localhost:11434`（宿主机直接运行 Ollama）
- Model: `qwen2.5:7b` 或 `llama3.2`
- API Key: 留空

**Embedding 配置**

- Provider: `ollama`
- Base URL: `http://ollama:11434`（Docker Compose 默认）或 `http://localhost:11434`（宿主机直接运行 Ollama）
- Model: `bge-m3` 或 `nomic-embed-text`
- API Key: 留空

#### OpenAI Compatible 示例

**Chat 配置**

- Provider: `openai`
- Base URL: 你的兼容接口地址，例如 `https://your-api.example.com/v1`
- Model: 对应聊天模型名
- API Key: 对应访问密钥

**Embedding 配置**

- Provider: `openai`
- Base URL: 你的兼容接口地址
- Model: 对应嵌入模型名
- API Key: 对应访问密钥

### 2. 创建知识库、上传文档与自动学习

1. 进入左侧「知识库」工作台，创建并选中目标知识库；
2. 在 **原始文件** 标签页上传 TXT、Markdown、PDF、XLSX 或 CSV 文档（支持目录批量导入）；
3. 文档完成向量化后，若本库已开启自动学习，系统会自动入队后台学习任务（点击左下角任务胶囊可随时在「后台学习任务」抽屉查看 `子任务：X/Y` 实时进度）；
4. 学习完成后，可在 **AI 知识** 标签页浏览「要点清单」（L2 原子事实）、「主题总结」（Evergreen Wiki）与「待确认」（并排对比裁决冲突）；在 **权威规则** 标签页维护 L1 顶层硬口径。

上传完成后，后端会额外在上传目录下生成一份标准化 Markdown 归档。默认本地开发目录为：

- `backend/data/uploads/md/<knowledgeBaseId>/<documentId>.md`

如果后续使用 `document_append` 或 `document_update` 更新文档内容，这份归档也会同步刷新。

### 2.1 导出知识库

- 原始资料与归档导出：`GET /api/knowledge-bases/:id/export`（返回 `application/zip`，含 `manifest.json` + `documents/*.md`）
- Wiki / 权威规则 / 原子事实导出：`GET /api/knowledge-bases/:id/wiki/export`（按需打包 `explicit-rules.md`、`facts.md` 与常青主题页）
- 说明：原始导出仅对已生成 Markdown 归档的文档带出正文；缺失归档的文档会保留在 `manifest.json` 中并标记原因

### 3. 发起问答

1. 切换到左侧「对话」界面（或在知识库页头直接点击「去提问」）
2. 选择目标知识库（或「自由聊天（不查知识库）」）
3. 输入问题并发送
4. 系统会自动注入 L1 权威规则，结合 L2 原子事实、主题总结与原始文档完成三层检索、重排与模型回答，并标注 `[权威规则]` / `[AI 要点]` / 原始文档引用来源

### Demo 演示

<p align="center">
  <img src="./assets/demo-1.1.png" alt="Demo 1" width="48%" />
  <img src="./assets/demo-1.2.png" alt="Demo 2" width="48%" />
</p>

### 4. 查看持久化数据

默认本地数据位于：

- `backend/data/app-state.json`：应用配置、知识库、L1 权威规则、L2 原子事实与 Wiki 状态
- `backend/data/chat-history.db`：聊天记录（SQLite）
- `backend/data/operation-logs.db`：系统操作日志（SQLite）
- `backend/data/uploads/`：上传文件、Markdown 归档（`uploads/md/`）及 Wiki 快照（`uploads/wiki/`）
- `backend/data/staging/`：异步上传与索引任务检查点

## 启动命令速查

### 后端

```bash
cd backend
go run .
```

### 前端开发

```bash
cd frontend
npm install
npm run dev
```

### 一键启动前后端

```bash
./start-dev.sh
```

### 前端构建

```bash
cd frontend
npm run build
```

### 后端测试

```bash
cd backend
go test ./...
```

### 启动 Qdrant

```bash
docker compose -f docker-compose.qdrant.yml up -d
```

### 一键启动全部服务

```bash
docker compose up --build
```

## 关键环境变量

后端环境变量由 `backend/internal/config/config.go` 加载，常用项如下：

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `PORT` | `8080` | 后端服务监听端口 |
| `APP_AUTH_TOKEN` | 空（Compose 默认 `change-me-app-token`） | 应用访问令牌（配置后 `/api`、`/v1`、`/mcp`、`/upload` 需携带 `Authorization: Bearer`） |
| `UPLOAD_DIR` | `data/uploads` | 上传文件、Markdown 归档与 Wiki 快照目录 |
| `STAGING_DIR` | `data/staging` | 异步上传与索引任务暂存目录 |
| `STATE_FILE` | `data/app-state.json` | 应用状态文件 |
| `CHAT_HISTORY_FILE` | `data/chat-history.db` | 聊天记录 SQLite 文件 |
| `OPERATION_LOG_FILE` | `data/operation-logs.db` | 系统操作日志 SQLite 文件 |
| `CORS_ALLOWED_ORIGINS` | `http://localhost:3000,...4173` | 允许跨域访问的前端 Origin 列表（逗号分隔） |
| `MAX_UPLOAD_BYTES` | `26214400`（25 MB） | 单次上传体积上限（字节） |
| `OLLAMA_BASE_URL` | `http://localhost:11434`（Compose 为 `http://ollama:11434`） | Ollama 服务地址 |
| `QDRANT_URL` | `http://localhost:6333` | Qdrant 地址 |
| `QDRANT_API_KEY` | 空 | Qdrant API Key |
| `QDRANT_COLLECTION_PREFIX` | `kb_` | 知识库集合名前缀 |
| `QDRANT_VECTOR_SIZE` | `1024`（`docker-compose.yml` 默认 `768`） | 向量维度（必须与嵌入模型输出维度严格一致） |
| `QDRANT_DISTANCE` | `Cosine` | 距离算法 |
| `QDRANT_TIMEOUT_SECONDS` | `5` | Qdrant 超时秒数 |
| `ENABLE_HYBRID_SEARCH` | `false` | 启用 Hybrid Search |
| `ENABLE_SEMANTIC_RERANKER` | `false` | 启用语义重排 |
| `ENABLE_QUERY_REWRITE` | `false` | 启用 Query Rewrite |
| `ENABLE_SEMANTIC_CACHE` | `false` | 启用语义缓存 |
| `ENABLE_CONTEXT_COMPRESSION` | `false` | 启用上下文压缩 |

> 注意：`QDRANT_VECTOR_SIZE` 必须与所使用的嵌入模型输出维度一致（例如 `nomic-embed-text` 为 `768`，`qwen3-embedding:0.6b` / `bge-m3` 为 `1024`）。切换嵌入模型时，如果维度变化，请更新配置并重建对应集合或创建新的知识库。
>
> 混合检索升级提示：新建知识库集合会自动为稀疏向量启用 Qdrant `modifier: "idf"`，并使用中文 bigram 与停用词过滤生成稀疏向量；已有历史知识库仍保持兼容可读，但需要重建索引（若需启用集合级 IDF 权重，需在重建集合后重新索引）以写入新版稀疏向量与 IDF 配置。

## 对外接口概览

### 基础与健康探测接口

- `GET /`：服务首页
- `GET /health`、`GET /livez`、`GET /readyz`：健康、存活与就绪检查
- `POST /upload`：通用上传入口

### 配置、会话与知识库基础接口

- `GET /api/auth/verify`、`GET /api/config`、`PUT /api/config`
- `POST /api/config/test-chat-model`、`POST /api/config/test-embedding-model`
- `GET/PUT/DELETE /api/conversations`、消息编辑/删除/重生成及 `GET /api/conversations/:id/export`
- `GET/POST /api/knowledge-bases`、`DELETE /api/knowledge-bases/:id`、`GET /api/knowledge-bases/:id/export`、`GET /api/knowledge-bases/:id/health`
- `GET/POST /api/knowledge-bases/:id/documents`、`POST .../batch-index`、`GET .../documents/:documentId`、`POST .../reindex`、`DELETE .../documents/:documentId`
- `POST /api/knowledge-bases/:id/retrieval/debug`（三层检索调试）

### L1 权威规则、L2 原子事实与 Wiki 引擎接口

- L1 权威规则：`GET/POST /api/knowledge-bases/:id/explicit-rules`、`PUT .../:ruleId`、`POST .../:ruleId/archive`
- 全站进度与队列：`GET /api/wiki/progress`、`PUT /api/wiki/queue`、`GET /api/wiki/changes`
- 单库 Wiki 与编译：`GET/PUT /api/knowledge-bases/:id/wiki`、`POST .../jobs`、`POST .../ingest-batch`、`GET .../jobs/:jobId`、`POST .../jobs/:jobId/retry`、`POST .../retry-failed`、`GET .../export`
- 主题总结与来源快照：`GET .../wiki/pages`、`GET/PUT .../wiki/pages/:pageId`、`GET .../wiki/sources/:documentId/revisions/:checksum`、`POST .../wiki/capture`
- L2 原子事实与待确认：`GET .../wiki/facts`、`GET/PATCH .../wiki/facts/:factId`、`POST .../wiki/facts/:factId/promote`、`GET .../wiki/issues`、`PATCH .../wiki/issues/:issueId`

### 异步任务与运维接口

- `POST /api/uploads`、`GET /api/jobs/:jobId`、`POST /api/jobs/:jobId/cancel`、`POST /api/jobs/:jobId/retry`
- `GET /api/operation-logs`、`POST /api/admin/rebuild-qdrant-index`

### OpenAI Compatible Chat 接口

- `POST /v1/chat/completions`
- `POST /v1/chat/completions/stream`

### MCP HTTP 接口

- `POST /mcp`（标准 MCP Streamable HTTP JSON-RPC 端点）
- `POST /api/mcp`（API 镜像端点，`tools/list` 附带扩展调用元数据）
- `POST /api/mcp/tools/:name/call`（普通 HTTP API 直接调用工具）

MCP 客户端接入示例：

```toml
[mcp_servers.ai_localbase]
url = "http://127.0.0.1:8080/mcp"
startup_timeout_sec = 120.0
http_headers = { "Authorization" = "Bearer your-app-access-token" }
```

当前 `/mcp` 已统一使用标准下划线工具名（兼容旧点号名调用），共开放 **35 个工具**，涵盖五大类能力：

- 知识库与文档管理（含 `async: true` 服务端后台索引与 `job_get` 查询）：`knowledge_base_list`、`knowledge_base_create`、`document_upload`、`document_append`、`document_update`、`document_delete`、`document_list`、`document_detail`、`document_summarize`、`job_get`
- 三层检索、问答与结构化查询：`chat_ask`、`knowledge_base_search`、`structured_data_query`
- 诊断与会话：`knowledge_base_health`、`conversation_list`、`conversation_get`
- L1 权威规则（Explicit Rules）：`explicit_rule_list`、`explicit_rule_upsert`、`explicit_rule_archive`
- L2 原子事实与 Wiki 引擎（16 项）：`wiki_get`、`wiki_configure`、`wiki_ingest`、`wiki_lint`、`wiki_job_get`、`wiki_job_retry`、`wiki_page_list`、`wiki_page_get`、`wiki_source_get`、`wiki_capture`、`wiki_issue_list`、`wiki_issue_update`、`wiki_fact_list`、`wiki_fact_get`、`wiki_fact_update`、`wiki_fact_promote`

`/mcp` 的 `tools/list` 严格输出标准 MCP 字段（`name`、`description`、`inputSchema`）；`/api/mcp` 作为 API 命名空间镜像保留扩展元数据（`invocation`、`parameters`、`response`）。`/api/mcp/tools/:name/call` 是普通 HTTP API 调用方式，适合不想手动拼 `tools/call` JSON-RPC 包装的客户端。

### MCP 使用方式

推荐把后端 MCP 地址和鉴权头先提成变量，后续所有 JSON-RPC 调用都复用这一组参数：

```bash
export MCP_URL="http://127.0.0.1:8080/mcp"
export MCP_AUTH_HEADER="Authorization: Bearer your-app-access-token"
```

如果后端没有配置应用访问令牌，可以去掉 `-H "$MCP_AUTH_HEADER"` 这一行。

#### 1. 初始化连接

```bash
curl -s "$MCP_URL" \
  -H 'Content-Type: application/json' \
  -H "$MCP_AUTH_HEADER" \
  -d '{
    "jsonrpc": "2.0",
    "id": 1,
    "method": "initialize",
    "params": {
      "protocolVersion": "2025-03-26",
      "capabilities": {},
      "clientInfo": {
        "name": "demo-client",
        "version": "1.0.0"
      }
    }
  }'
```

#### 2. 查询当前可用工具

- 调用 `POST /mcp` 的 `tools/list` 会返回标准 MCP 工具元数据（`name`、`description`、`inputSchema`）；
- 调用 `POST /api/mcp` 的 `tools/list` 会额外返回 `invocation`、`parameters`、`response` 等扩展说明字段。

```bash
curl -s "$MCP_URL" \
  -H 'Content-Type: application/json' \
  -H "$MCP_AUTH_HEADER" \
  -d '{
    "jsonrpc": "2.0",
    "id": 2,
    "method": "tools/list",
    "params": {}
  }'
```

`/mcp` 响应结构示例：

```json
{
  "jsonrpc": "2.0",
  "id": 2,
  "result": {
    "tools": [
      {
        "name": "knowledge_base_list",
        "description": "列出当前系统中的知识库名称和知识库 ID",
        "inputSchema": {
          "type": "object",
          "properties": {}
        }
      }
    ]
  }
}
```

如果你想读取资源能力，也可以继续调用：

- `resources/list`
- `resources/templates/list`
- `resources/read`

#### 3. 调用工具

MCP HTTP 接口走的是单端点 JSON-RPC，真正执行功能统一使用 `tools/call`，并通过 `params.name` 指定标准下划线工具名（服务端同时兼容旧点号名）。

先创建知识库：

```bash
curl -s "$MCP_URL" \
  -H 'Content-Type: application/json' \
  -H "$MCP_AUTH_HEADER" \
  -d '{
    "jsonrpc": "2.0",
    "id": 3,
    "method": "tools/call",
    "params": {
      "name": "knowledge_base_create",
      "arguments": {
        "name": "MCP 示例知识库",
        "description": "README 中的 MCP 调用示例"
      }
    }
  }'
```

再把文本内容上传进知识库（若目标库已开启自动学习，上传成功后会自动入队后台 Wiki/Fact 编译）：

```bash
curl -s "$MCP_URL" \
  -H 'Content-Type: application/json' \
  -H "$MCP_AUTH_HEADER" \
  -d '{
    "jsonrpc": "2.0",
    "id": 4,
    "method": "tools/call",
    "params": {
      "name": "document_upload",
      "arguments": {
        "knowledgeBaseId": "kb-1",
        "filename": "redis-notes.md",
        "content": "# Redis\n\nRedis 是一个高性能内存数据库。"
      }
    }
  }'
```

最后执行检索或问答：

```bash
curl -s "$MCP_URL" \
  -H 'Content-Type: application/json' \
  -H "$MCP_AUTH_HEADER" \
  -d '{
    "jsonrpc": "2.0",
    "id": 5,
    "method": "tools/call",
    "params": {
      "name": "knowledge_base_search",
      "arguments": {
        "knowledgeBaseId": "kb-1",
        "query": "Redis",
        "topK": 3,
        "scope": "auto"
      }
    }
  }'
```

```bash
curl -s "$MCP_URL" \
  -H 'Content-Type: application/json' \
  -H "$MCP_AUTH_HEADER" \
  -d '{
    "jsonrpc": "2.0",
    "id": 6,
    "method": "tools/call",
    "params": {
      "name": "chat_ask",
      "arguments": {
        "knowledgeBaseId": "kb-1",
        "message": "请概括 Redis 的核心特点"
      }
    }
  }'
```

使用要点：

- `/mcp` 的鉴权和 `/api`、`/v1` 一样，走后端 Bearer Token（`APP_AUTH_TOKEN`），不是模型配置里的 `apiKey`
- `knowledge_base_create` 如果遇到同名知识库，会直接返回现有 `knowledgeBaseId`
- `document_upload` 按文本内容上传设计，最少只需 `knowledgeBaseId + content`（`filename` 可选）；如需上传目录，由客户端遍历后逐文件调用；大文档可传 `async: true` 并用 `job_get` 轮询状态
- `document_append` 在原文末尾追加并整篇重建索引，`document_update` 用完整新文本覆盖原文并整篇重建索引，均会自动清理旧向量并按本库配置触发后续学习
- `knowledge_base_search` 返回命中片段与 L1 权威规则，`chat_ask` 会进一步走完整问答链路

### MCP API 调用方式

如果调用方只是普通 HTTP 客户端，推荐使用 `/api/mcp/tools/:name/call`。该接口复用 MCP 工具实现，请求体只需要传 `arguments`，响应同时返回 `content` 与 `structuredContent`。

```bash
export MCP_API_BASE_URL="http://127.0.0.1:8080/api/mcp"
export MCP_AUTH_HEADER="Authorization: Bearer your-app-access-token"
```

如果后端没有配置应用访问令牌，可以去掉 `-H "$MCP_AUTH_HEADER"` 这一行。

#### 1. 复用 JSON-RPC MCP 入口

`POST /api/mcp` 与 `POST /mcp` 请求体一致（`tools/list` 附带扩展调用元数据）：

```bash
curl -s "$MCP_API_BASE_URL" \
  -H 'Content-Type: application/json' \
  -H "$MCP_AUTH_HEADER" \
  -d '{
    "jsonrpc": "2.0",
    "id": 1,
    "method": "tools/list",
    "params": {}
  }'
```

#### 2. 普通 API 方式调用工具

接口格式：

```http
POST /api/mcp/tools/:name/call
Authorization: Bearer your-app-access-token
Content-Type: application/json
```

请求体格式：

```json
{
  "arguments": {}
}
```

响应体格式（`content[0].text` 包含摘要与完整 JSON 明细，方便只展示文本内容的 MCP 客户端读取全部字段；`structuredContent` 同步返回结构化对象）：

```json
{
  "name": "knowledge_base_create",
  "content": [
    {
      "type": "text",
      "text": "已创建知识库 API 示例知识库（kb_xxx）\n{\"created\":true,\"id\":\"kb_xxx\",\"knowledgeBaseId\":\"kb_xxx\",\"name\":\"API 示例知识库\"}"
    }
  ],
  "structuredContent": {},
  "isError": false
}
```

创建知识库与上传示例：

```bash
curl -s "$MCP_API_BASE_URL/tools/knowledge_base_create/call" \
  -H 'Content-Type: application/json' \
  -H "$MCP_AUTH_HEADER" \
  -d '{
    "arguments": {
      "name": "API 示例知识库",
      "description": "通过 /api/mcp/tools/:name/call 创建"
    }
  }'

curl -s "$MCP_API_BASE_URL/tools/document_upload/call" \
  -H 'Content-Type: application/json' \
  -H "$MCP_AUTH_HEADER" \
  -d '{
    "arguments": {
      "knowledgeBaseId": "kb-1",
      "filename": "redis-notes.md",
      "content": "# Redis\n\nRedis 是一个高性能内存数据库。"
    }
  }'
```

检索与问答示例：

```bash
curl -s "$MCP_API_BASE_URL/tools/knowledge_base_search/call" \
  -H 'Content-Type: application/json' \
  -H "$MCP_AUTH_HEADER" \
  -d '{
    "arguments": {
      "knowledgeBaseId": "kb-1",
      "query": "Redis",
      "topK": 3,
      "scope": "auto"
    }
  }'

curl -s "$MCP_API_BASE_URL/tools/chat_ask/call" \
  -H 'Content-Type: application/json' \
  -H "$MCP_AUTH_HEADER" \
  -d '{
    "arguments": {
      "knowledgeBaseId": "kb-1",
      "message": "请概括 Redis 的核心特点"
    }
  }'
```

#### 3. 完整工具清单（35 项）

调用方式统一支持两种（统一采用标准下划线命名，同时向后兼容旧点号名）：

- JSON-RPC：`POST /mcp` 或 `POST /api/mcp`，`method=tools/call`，`params.name=<工具名>`，`params.arguments=<参数对象>`
- 普通 HTTP：`POST /api/mcp/tools/<工具名>/call`，请求体为 `{"arguments": {...}}`

| 分类 | 工具名 | 说明 | 必填参数 | 常用可选参数 |
|------|--------|------|----------|--------------|
| 检索与问答 | `chat_ask` | 基于知识库执行非流式问答（自动置顶注入本库 L1 权威规则） | `message` | `knowledgeBaseId`、`documentId`、`conversationId`、`scope`（`auto`/`source`/`wiki`/`fact`） |
| 检索与问答 | `knowledge_base_search` | 执行三层检索并返回命中片段与 L1 权威规则（`auto` 配额与血缘去重） | `query` | `knowledgeBaseId`、`documentId`、`topK`、`scope` |
| 检索与问答 | `structured_data_query` | 对 CSV/XLSX 文档执行预览、筛选、计数、极值、均值或分组统计 | `query` | `knowledgeBaseId`、`documentId`（两者至少填一） |
| 知识库与文档 | `knowledge_base_list` | 列出当前全部知识库名称、ID 与文档数 | 无 | 无 |
| 知识库与文档 | `knowledge_base_create` | 创建新知识库；同名时直接复用已有库 | `name` | `description` |
| 知识库与文档 | `knowledge_base_health` | 读取知识库索引健康评分（含零向量检测）与逐文档诊断 | `knowledgeBaseId` | 无 |
| 知识库与文档 | `document_list` | 列出指定知识库的文档元数据 | `knowledgeBaseId` | 无 |
| 知识库与文档 | `document_detail` | 读取文档索引诊断、摘要、原文与分块预览 | `knowledgeBaseId`、`documentId` | `focusChunkId` |
| 知识库与文档 | `document_summarize` | 读取文档摘要、索引诊断与前 5 个分块预览 | `knowledgeBaseId`、`documentId` | 无 |
| 知识库与文档 | `document_upload` | 上传文本并建立索引（自动触发已开启的 Wiki 学习） | `knowledgeBaseId`、`content` | `filename`、`async` |
| 知识库与文档 | `document_append` | 在原文末尾追加文本并重建索引 | `knowledgeBaseId`、`documentId`、`content` | `async` |
| 知识库与文档 | `document_update` | 用完整文本覆盖原文并重建索引 | `knowledgeBaseId`、`documentId`、`content` | `async` |
| 知识库与文档 | `document_delete` | 删除指定文档并清理向量与孤儿问题 | `knowledgeBaseId`、`documentId` | 无 |
| 知识库与文档 | `job_get` | 查询服务端异步写入/索引任务状态与结果 | `jobId` | 无 |
| 会话管理 | `conversation_list` | 列出已保存的历史会话 | 无 | 无 |
| 会话管理 | `conversation_get` | 按会话 ID 读取完整消息记录 | `conversationId` | 无 |
| L1 权威规则 | `explicit_rule_list` | 列出指定知识库的 L1 顶层硬口径 | `knowledgeBaseId` | `status`（`active`/`archived`/`all`）、`module`、`query` |
| L1 权威规则 | `explicit_rule_upsert` | 新建或修订单条 L1 顶层硬口径（支持 `supersedesId` 原子替代） | `knowledgeBaseId`、`title`、`rule` | `id`、`module`、`priority`、`effectiveDate`、`sourceDocIds`、`confirmedBy`、`supersedesId` |
| L1 权威规则 | `explicit_rule_archive` | 归档/停用单条 L1 顶层硬口径并留存原因 | `knowledgeBaseId`、`ruleId`、`reason` | 无 |
| Wiki 与 L2 要点 | `wiki_get` | 读取知识库自动学习开关、统计计数与近期学习任务 | `knowledgeBaseId` | 无 |
| Wiki 与 L2 要点 | `wiki_configure` | 启停本库自动学习开关（不自动回填历史资料） | `knowledgeBaseId`、`enabled` | 无 |
| Wiki 与 L2 要点 | `wiki_ingest` | 手动触发指定文档集合的 Wiki / Fact 编译 | `knowledgeBaseId`、`documentIds`、`requestKey` | 无 |
| Wiki 与 L2 要点 | `wiki_lint` | 触发结构体检及可选语义矛盾检查 | `knowledgeBaseId`、`requestKey` | `semantic` |
| Wiki 与 L2 要点 | `wiki_job_get` | 查询后台学习任务阶段、子任务进度与失败原因 | `knowledgeBaseId`、`jobId` | 无 |
| Wiki 与 L2 要点 | `wiki_job_retry` | 显式重试失败或暂停的学习任务 | `knowledgeBaseId`、`jobId` | 无 |
| Wiki 与 L2 要点 | `wiki_page_list` | 分页浏览常青主题总结页 | `knowledgeBaseId` | `pageType`、`freshness`、`query`、`cursor`、`limit` |
| Wiki 与 L2 要点 | `wiki_page_get` | 按修订版读取主题页完整 Markdown 分页片段 | `knowledgeBaseId`、`pageId` | `revision`、`offset`、`limit` |
| Wiki 与 L2 要点 | `wiki_source_get` | 读取原始文档的历史校验快照 | `knowledgeBaseId`、`documentId`、`checksum` | `offset`、`limit` |
| Wiki 与 L2 要点 | `wiki_capture` | 将已保存的高质量问答沉淀进主题总结页 | `knowledgeBaseId`、`conversationId`、`messageId`、`requestKey` | `targetPageId` |
| Wiki 与 L2 要点 | `wiki_issue_list` | 分页查看本库待确认/已处理的一致性与冲突提醒 | `knowledgeBaseId` | `status`、`cursor`、`limit` |
| Wiki 与 L2 要点 | `wiki_issue_update` | 更新待确认项状态（`resolved`/`dismissed` 等）及处理理由 | `knowledgeBaseId`、`issueId`、`status`、`reason` | 无 |
| Wiki 与 L2 要点 | `wiki_fact_list` | 分页浏览 L2 原子事实条目（默认 `active`） | `knowledgeBaseId` | `status`、`entity`、`query`、`cursor`、`limit` |
| Wiki 与 L2 要点 | `wiki_fact_get` | 读取单条 L2 原子事实、演进替代链与冲突规则 | `knowledgeBaseId`、`factId` | 无 |
| Wiki 与 L2 要点 | `wiki_fact_update` | 人工裁决、修正或停用单条 L2 原子事实并同步向量索引 | `knowledgeBaseId`、`factId`、`reason` | `status`、`statement`、`entity`、`attribute`、`effectiveDate` |
| Wiki 与 L2 要点 | `wiki_fact_promote` | 将活跃 L2 原子事实一键升格为 L1 权威规则 | `knowledgeBaseId`、`factId` | `module`、`title`、`priority`、`confirmedBy`、`supersedesId` |

## 检索与问答流程说明

当用户或 MCP 客户端发起问题时，系统按以下流程协同三层记忆与向量检索：

1. 读取目标知识库配置与激活的 **L1 权威规则**（按库隔离，无库自由聊天零注入）
2. 为用户问题生成嵌入向量（可选稀疏向量混合召回）
3. 在 Qdrant 中按 `scope` 执行召回：`auto` 模式下分路召回 L2 活跃事实、Evergreen Wiki 与原始文档，并执行三层配额控制与基于 `SourceRefs` 的来源血缘去重
4. 过滤过期或已淘汰的事实/页面，执行关键词覆盖重排、MMR 去冗余及低置信度二次扩召回
5. 将 L1 权威规则置顶注入系统提示词，并连同带 `kind`/`documentDate`/`section` 元数据的命中片段组装上下文，遵循 `当前对话指示 > L1 权威规则 > L2 现行要点 / Wiki > 原始历史文档` 仲裁链请求 Chat 模型
6. 返回回答、引用来源及命中的权威规则，并持久化当前会话记录

## 测试与质量验证

### 后端测试

```bash
cd backend
go vet ./...
go test ./internal/router ./internal/service ./internal/util
```

当前覆盖：

- 三层检索配额、血缘去重、L1 权威规则与 L2 原子事实生命周期测试
- 长文 `evidenceId` 引文核验、多批次自动合并、网络建连重试与子任务进度测试
- 路由与 35 项 MCP 工具端到端（E2E）测试

### 前端静态检查、单测与构建预算验证

```bash
cd frontend
npx tsc --noEmit
npm run lint
npm test
npm run build
```

`npm run build` 会自动执行 `scripts/check-build-budget.mjs`，校验首包与初始资源 gzip 体积预算。

## 已知限制

- 当前定位于本地单机或小团队自托管，未内置多租户账号体系（通过单令牌 `APP_AUTH_TOKEN` 保护接口）
- PDF 解析效果受原始排版复杂度影响
- 向量维度需与所选嵌入模型输出维度严格匹配
- 部分高级检索能力（Hybrid / Semantic Reranker / Query Rewrite / Semantic Cache / Context Compression）默认关闭，按需通过环境变量开启
- 多主题一次性混合提问可能挤占单次召回槽位，复杂场景建议拆分为单一业务主题提问或调大 `topK`
- 历史文档不会自动补齐 Markdown 归档；导出旧知识库时，缺失归档的文档只会出现在 `manifest.json` 里

## 开源协作与致谢

- **原始上游项目**：[`veyliss/ai-localbase`](https://github.com/veyliss/ai-localbase)
- **二次上游项目**：[`404nffff/ai-localbase`](https://github.com/404nffff/ai-localbase)
- **当前分支仓库**：[`AtlantisYuki/ai-localbase`](https://github.com/AtlantisYuki/ai-localbase)
- License: [LICENSE](./LICENSE)
- 贡献指南: [CONTRIBUTING.md](./CONTRIBUTING.md)
- 安全策略: [SECURITY.md](./SECURITY.md)
- 更新记录: [CHANGELOG.md](./CHANGELOG.md)
- 架构文档: [docs/architecture.md](./docs/architecture.md)
- 开源计划: [docs/open-source-plan.md](./docs/open-source-plan.md)

## 后续规划

- 后台任务抽屉支持单任务手动取消
- 知识库列表响应瘦身与大库分页加载优化
- 嵌入维度自动适配与知识库导入能力
- 更多文档类型支持与多用户权限隔离

**如果这个项目对你有帮助，欢迎给本项目及两位上游作者点个 ⭐ Star!**
 