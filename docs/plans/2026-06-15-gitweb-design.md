# gitweb SDD（系统设计说明）

> **文档状态**：现行规格（Canonical SDD）
> **最后核对代码**：`main` @ `d57c203362a4c2589a508ce172f1c60cf7bad13c`（2026-12-25，含 PR #13 / QEST-275 的 502 修复与错误分类、PR #15 / QEST-274 横竖屏布局修复、PR #16 / QEST-276 目录默认收起与底部停靠避让）
> **核对方式**：逐条阅读 `cmd/gitweb`、`internal/*`、`web/*` 与对应测试，并执行 `go test ./...`、`go vet ./...`（结果见 §11）。
> **行号约定**：本文中的 `file:line` 均基于上述 commit；函数名、常量名与测试名可在后续版本中继续定位。
> **相关历史文档**：`2026-06-21-implementation-status.md`、`2026-08-30-frontend-refactor-design.md` 已归档为历史记录；与本文冲突时以本文和当前代码为准。

---

## 1. 系统边界与核心模型

gitweb 是一个单二进制 Go 服务：给定 Git 仓库地址与一个短标识 `pathid`，服务按需从远端抓取**单个文件**，在浏览器中渲染为可浏览页面。它不克隆仓库、不维护本地工作区、不做写操作。

```
注册:  https://github.com/owner/repo  ──►  pathid = mytest（自定义或随机 8 位）
访问:  BASE_URL/mytest/                ──►  viewer 页面（前端再请求 README/index 与文件树）
       BASE_URL/mytest/docs/a.md       ──►  渲染 HTML 片段（或分页 JSON）
       BASE_URL/mytest/page.html       ──►  原始 HTML 字节
       BASE_URL/mytest/pic.png         ──►  图片字节
```

### 1.1 当前能力边界（均可由代码复核）

- **单文件按需获取**：不 `clone`/`pull`，不缓存整仓库；每次只向 GitHub / GitLab / Gitea 请求目标文件（`internal/provider/provider.go`）。
- **三种 Provider**：GitHub（含配置的 GitHub Enterprise）、GitLab、Gitea；host 识别与自托管探测见 §4.3。
- **路径前缀路由**：每个仓库绑定一个 `pathid`；`GET /:pathid/*filepath` 同时承载 viewer 与文件。
- **两类凭据**：
  - 预置站点凭据（仅来自 `config.yaml` 的 `sites[].auth`，按 `pathid` 通过内存 overlay 叠加，不落盘）；
  - 运行时仓库凭据（浏览器输入，经 `Authorization` 头或 base64 cookie 随单次请求透传，服务端不落盘、不记录日志、不返回列表）。
- **缓存**：进程内 LRU + TTL 内容缓存；长文本额外使用临时目录磁盘缓存（仅保存稀疏索引在内存，分页读取磁盘文件）。
- **渲染**：Markdown（goldmark，GFM/Table/Strikethrough/自动标题 ID/允许原始 HTML）、CSV/TSV 表格、纯文本转义 `<pre><code>`、HTML 原样透传、图片原样透传；二进制原样透传。
- **前端**：零构建，模板/CSS/JS 通过 `//go:embed` 进单二进制；仅使用原生 JS 与 CSS 变量。
- **持久化**：可选的 JSON state 文件保存站点路由、浏览数、hidden；**不保存凭据**。文件内容缓存不持久化。
- **可选全局访问密码**：`password` 非空时，除公开路径外所有页面与 `/api/*` 都需登录会话；不设置时为完全公开服务，无注册鉴权。
- **自更新**：`gitweb upgrade` 从源仓库 GitHub Releases 下载并原子替换二进制（Linux/macOS amd64/arm64）。

### 1.2 非目标（当前实现明确不做）

- 不 clone/pull 仓库，不维护工作区，不写入远端，不做 commit/diff/blame 浏览。
- 不重写仓库文件内的相对链接、`<img>`/`<script>`/`<a>` 路径；站点是“单文件查看器”，不是静态站点生成器。
- 不做用户账户体系；最多一个全局访问密码，无注册鉴权、无 `admin_token`。
- 不使用数据库或外部缓存（Redis 等多实例方案未实现）。
- 不识别未识别的 host 做“通用 raw 模板回退”；识别失败直接返回错误（避免任意 host 请求）。
- 不把运行时凭据写入 state/缓存/日志，也不在 `/api/sites` 返回凭据。

---

## 2. 模块职责与依赖关系

```
浏览器 / HTTP
    │
    ▼
cmd/gitweb/main.go ── config.Load ── 启动装配、state 路径解析、优雅退出、upgrade 子命令
    │
    ▼
internal/server ── Gin 路由、认证/会话、文件响应、流式转发、错误分类、/api/*
    ├── internal/registry   站点注册表（内存 map + 可选 JSON state）
    ├── internal/provider   上游发现、SSRF、限流、单文件/树/分支/ref 查询
    ├── internal/cache      内存 LRU+TTL 与文本磁盘分页缓存
    ├── internal/render     扩展名唯一判定、Markdown/CSV/文本渲染
    └── web/                嵌入模板与静态资源
```

| 模块 | 路径 | 职责（当前实现） |
| --- | --- | --- |
| 入口/CLI | `cmd/gitweb/main.go` | 解析 flag、加载 config、解析 state 路径优先级、构造依赖、Gin 静态资源/模板挂载、SIGINT/SIGTERM 优雅退出、`upgrade` 子命令 |
| 配置 | `internal/config/config.go` | YAML 读取、整份 `os.ExpandEnv` 环境变量插值、默认值、`fetch.github_base_url` 校验 |
| 注册表 | `internal/registry/registry.go`、`store.go` | `Site` 结构、pathid/ref 校验、CRUD、hidden、views、auth overlay、线程安全；state 文件读写与探针 |
| Provider | `internal/provider/provider.go`、`refs.go`、`tree.go`、`ssrf.go` | 平台识别、凭据头收敛、文件获取（缓冲/流式）、tree/branches/refs、SSRF、限流、错误哨兵 |
| 缓存 | `internal/cache/cache.go`、`text.go` | 32 MiB 内存 LRU（单条 ≤2 MiB）+ TTL；长文本临时文件 + 稀疏行索引 + 分页读取 |
| 渲染 | `internal/render/render.go` | `Kind` 唯一分派、`IsRenderable`/内置扩展名表、goldmark、CSV/TSV、纯文本转义 |
| HTTP 层 | `internal/server/server.go`、`errors.go`、`pagination.go` | 路由、登录会话、请求校验、文件响应分支、流式转发、分页 JSON、错误到 HTTP 状态码/消息映射 |
| Web | `web/embed.go`、`web/templates/*`、`web/static/*` | `go:embed` 模板/静态资源、公共片段（head/controls）、viewer 前端逻辑与样式 |
| 自更新 | `internal/upgrade/*` | GitHub Release 解析、HTTPS/同源与 CDN 重定向策略、下载校验、原子替换 |

依赖方向：`server` 依赖 `provider`/`registry`/`cache`/`render`/`web`；`provider` 只依赖标准库与 `singleflight`/`rate`；`web` 不反向依赖 Go 包。`cache` 不感知凭据，仅接收已计算好的键。

---

## 3. 关键数据流

### 3.1 注册站点

1. 浏览器 `POST /api/sites`，JSON 体 `{git_url, pathid?, ref?, hidden?}`（不接收凭据，`server.go:358-419`）。
2. 校验 `git_url`：`isHTTPSGitURL` 要求 http/https、1–2048 字符、无空白、无 userinfo、host 合法（`isValidAuthorityHost` 限制字符白名单与 label 规则）。
3. `provider.IdentifyProvider(gitURL)` 识别平台；失败时如 `SsrfHint` 命中私网提示返回 `unsupported git provider: ...`，否则 `unsupported git provider`。
4. GitHub URL 经 `NormalizeGitHubURL` 标准化（支持 `/tree/{ref}/path` 与 `/blob/{ref}/path`，默认 ref `main`）；用户显式传入的 `ref` 优先于从 URL 提取的 ref。
5. `registry.Register` 校验/生成 `pathid` 与 `ref`，写入内存 map；若启用 state，立即全量落盘（失败仅记日志，不撤销内存注册）。
6. 返回 `201 {"pathid": "...", "url": "<requestBaseURL>/<pathid>/"}`；`requestBaseURL` 优先取合法的 `X-Forwarded-Proto`/`X-Forwarded-Host`（语法校验），否则回退 `base_url`。

### 3.2 打开 viewer（`GET /:pathid/` 或 `/` 空 filepath）

1. 若启用密码且未登录：页面请求 302 到 `/login?redirect=<base64url(RequestURI)>`；`/api/*` 返回 401 JSON。
2. 查 registry；不存在返回 `404 error.html`（Site not found）。
3. 生成 16 字节随机 nonce，写入 `Content-Security-Policy`；对站点执行 `IncrementViews`（内存 +1，置 dirty）。
4. 返回 `viewer.html`，注入 `{PathID, GitURL, Ref, Provider, CreatedAt, HasPresetAuth, RepoName, Views, Nonce, Hidden}`。
5. 浏览器加载 `/static/css/viewer.css`、`toast.css`、`toast.js`、`theme.js`；内联启动脚本带 nonce。前端随后：
   - `authFetch('/api/sites/<pathid>/tree?ref=<currentRef>')`；
   - 依据 README 候选列表自动打开首屏（`README.md`/`readme.md`/`README.MD`/`index.html`/`README.txt`/`README`）；
   - 文件树可拖拽/缩放/停靠/缩小，详见 §4.8 与 §8。

### 3.3 文件请求分支（`GET /:pathid/*filepath`，`server.go:605-785`）

1. 查 registry；不存在 → 404 `error.html`。
2. `auth := authFromHeader(c, site.Auth)`：按 `Authorization`（Bearer/token/Basic）→ `PRIVATE-TOKEN` → `gitweb_repo_auth_<pathid>` cookie → 站点预置凭据的顺序解析；凭据只活到本次请求。
3. `ref := effectiveRef(c, site.Ref)`：`?ref=` 通过 `registry.IsValidRef` 才覆盖，否则记日志并回落默认 ref。
4. 解析 `?raw=1`、`?embed=1`；计算凭据指纹 `AuthFingerprint(auth)`。
5. **文本分页分支**（非 raw/embed 时）：
   - `?preview=source` 且任意类型 → `handleTextPage`；
   - 纯文本/代码且 `preview=auto` 或存在 `?page`/`?per_page` → `handleTextPage`；
   - Markdown/HTML 只有在存在 `?page`/`?per_page` 且 `preview != auto`，或 `preview=source` 时才走 `handleTextPage`（普通 Markdown 渲染与 HTML iframe 不走分页 JSON）。
6. **缓存命中**：`cacheKey = pathID:ref:filepath:AuthFingerprint`，raw 再加 `:raw`；命中直接返回（raw 为 `text/plain`，否则按类型设置 Content-Type；HTML/Markdown/Text/Image/Binary）。
7. **流式直通**（`streamable` 为真）：`embed` 为假，且 raw 或类型为 HTML/Image/Binary/Unsupported 时走 `FetchStream`，边读边写并 `Flush`；凭据内容不进缓存，完整读完且 ≤2 MiB 才回填内存缓存。
8. **缓冲分支**（Markdown/Text 渲染、embed 等）：`provider.Fetch(context.Background(), ...)`（singleflight 共享，超时由 `fetch.timeout` 控制）。
   - `raw=1`：HTML/MD/Text 以 `text/plain; charset=utf-8` 返回原始字节并缓存；
   - `embed=1`：HTML 原样、图片套 `embed.html` 的 img、MD/Text 渲染后套 `embed.html`、其它二进制透传；
   - 普通：MD/Text 渲染为 HTML 片段缓存并返回；HTML/Image/Binary 原样字节缓存并透传。
9. 错误经 `serveFetchError`/`writeProviderJSONError`/`textPageErrorInfo` 分类为准确状态码和消息（§5.4）。

### 3.4 文本分页与磁盘缓存数据流

1. `handleTextPage` 校验 `page`（默认 1，上限 2^30）与 `per_page`（默认 1000，上限 5000）；非数字返回 400。
2. `textCache.Load(ctx, key, fetch)`：内存中只保留 `TextFile` 元数据（文件名、大小、行数、每 256 行一个偏移、最多 500 个目录标题）；首次未命中时用 `FetchStream` 完整下载一次，写入临时文件（`os.CreateTemp("", "gitweb-text-*")`，0600），并按行扫描建立索引；同一 key 的并发填充用 singleflight 合并；最多 4 个并发填充。
3. 小文件快速路径：`preview != "" && page == 1 && size <= 256 KiB` 时不返回分页 JSON：`preview=source` 返回 `text/plain` 原文，否则用 `renderer.Render` 渲染后返回 HTML。
4. 其余情况按请求行区间从磁盘 seek 读取（每页输出上限 2 MiB，超长单行按 UTF-8 边界截断并标记 `truncated`），返回分页 JSON 和 `X-Gitweb-Text-Page: 1`（§8）。
5. 并发页面请求超过 8 个时返回 503 + `Retry-After: 1`；文本缓存忙/关闭同样 503。
6. `DELETE /api/sites/:pathid` 与 `POST /api/sites/:pathid/refresh` 分别使 `cache` 与 `textCache` 中以 `pathid:` 为前缀的条目失效；`TextStore.Invalidate` 递增 epoch，阻止在途填充把旧快照重新发布。

---

## 4. 模块规格

### 4.1 配置、启动与 State 路径

- 配置文件通过 `-config <path>` 加载；整份 YAML 先做 `os.ExpandEnv`（`${VAR}` 展开）。`config.Load` 应用默认值并校验 `fetch.github_base_url`（必须为 http/https、有 host、无 path/query/fragment）。
- 无 `-config` 时使用内置默认配置（`main.go:71-84`）：`listen=:8080`、`base_url=http://localhost:8080`、`cache.ttl=60s`、`max_entries=2048`、`max_file_size=50 MiB`、`fetch.timeout=30s`。若使用配置文件且未写 `base_url`，其值为空串，依赖 `requestBaseURL` 的请求头回退或显式配置。
- 命令行覆盖文件：`-listen`、`-base-url`、`-password`、`-http-proxy`、`-https-proxy`、`-state`、`-allow-host`（逗号分隔追加到 `allow_hosts`）、`-v`。`-state` 与 `GITWEB_STATE` 的“显式空串”表示纯内存；配置文件的 `state_file` 空值表示未配置并继续继承（`main.go:408-433`）。
- state 路径优先级：显式 `-state`（即使为 `""`） > 非空 `state_file` > `GITWEB_STATE`（即使为 `""`） > 默认 `./gitweb.state.json`。
- 启动时若启用持久化：`Registry.EnablePersistence` 先用与 Save 相同的目录创建/删除临时文件探针，不可写则 `log.Fatalf` 退出；随后加载 state，打印解析后的绝对路径与 `uid`。state 文件不存在视为空；JSON 解析失败拒绝启动。
- 优雅退出：监听 SIGINT/SIGTERM，`http.Server.Shutdown`（3 秒超时）后 `reg.Close()` 做最后一次 views flush；`srv.Close()` 清空文本磁盘缓存；cache janitor 随进程结束停止。

### 4.2 Registry 与 State 持久化

- `Site` 字段：`PathID`、`GitURL`、`Ref`、`Auth *Auth`、`Provider`、`CreatedAt`、`Views int64`、`Hidden bool`。
- `Register(gitURL, pathID, ref, providerType, auth, hidden)`：
  - `ref` 为空默认 `"main"`；非空必须通过 `IsValidRef`（1–200 字符，允许 `[a-zA-Z0-9._/-]`，禁止 `..`、首尾 `/`、连续 `/`、`.lock` 结尾、每段首尾 `.`）；
  - `pathID` 为空时用 5 字节随机数转小写 base32 截取 8 位；自定义必须 1–32 字符 `[a-zA-Z0-9_-]`，且不能是保留前缀 `api`/`static`/`healthz`；
  - 重复 `pathid` 返回 `ErrDuplicatePathID`；注册成功后若存在 store 立即保存全量快照。
- `Get`：站点自身 `Auth == nil` 时应用 `authOverlay[pathid]`（返回副本，overlay 深拷贝，不写回 map、不进 snapshot）；`Remove`/`SetHidden` 存在 store 时立即保存；`ListPublic` 只返回 `Hidden == false`；`IncrementViews` 仅内存累加并置 dirty。
- 持久化文件（`store.go`）：JSON `{"version":1,"sites":[{"pathid","git_url","ref","provider","created_at","views?","hidden?"}]}`；**不含 Auth/Token/Password**。写入流程：同目录 `CreateTemp` → 写入 → `Close` → `chmod 0600` → `os.Rename` 原子替换；不做 fsync；单个 state 文件只允许一个写者。
- 浏览数 flush：`EnablePersistence` 启动 goroutine 每 5 秒调用 `Flush()`（仅当有 dirty 时保存快照）；`Close()` 停止并最后 flush 一次。注册/删除/隐藏变更失败只记日志，不回滚内存状态（避免“返回错误但实际已注册”的不一致）。
- 预置站点与 state 合并（`main.go:151-180`）：state 为运行时唯一真相源；`sites[]` 若 `pathid` 已存在（或空 pathid 时同 `git_url` 已存在）则跳过；预置私有凭据通过 `SetAuthOverlay` 按 `pathid` 注入；空 `pathid` 的预置条目首次随机 id，重启后无法匹配，启动时用 `missingAuthWarnings` 告警。

### 4.3 Provider

#### 4.3.1 平台识别

`Manager.IdentifyProvider`（`provider.go:821-866`）：

1. 若配置了 `fetch.github_base_url` 且 `git_url` 的 host 与其一致（大小写不敏感）→ `github`。
2. 快速路径（零网络，基于整串 `strings.Contains`）：含 `github.com` → `github`；含 `gitlab.com` 或 `gitlab` → `gitlab`；含 `gitea` → `gitea`。
3. 回退探测：依次 `GET <scheme>://<host>/api/v1/version`（200 → `gitea`）、`GET <scheme>://<host>/api/v4/version`（200 → `gitlab`）；单个探测超时 5 秒，探测 URL 先过 SSRF 校验，正例按 host 缓存在 `sync.Map`（只缓存正例），并发探测用 singleflight 合并。
4. 均不命中返回 `""`。

#### 4.3.2 上游 URL 与凭据头

- **GitHub**（`GitHubProvider`）：
  - 公网：raw `https://raw.githubusercontent.com/{owner}/{repo}/{ref}/{filepath}`（始终 https）；API `https://api.github.com/...`。
  - 配置 `github_base_url` 且仓库 host 匹配时：raw `{base}/{owner}/{repo}/raw/{ref}/{filepath}`，API `{base}/api/v3/...`；`github.com` 仓库仍走公网地址。
  - API：tree `/repos/{o}/{r}/git/trees/{ref}?recursive=1`；branches `/repos/{o}/{r}/branches?per_page=100`；refs：空 `q` 用 `/branches?per_page=limit`，非空并发查 `/git/matching-refs/heads/{q}` 与 `/git/matching-refs/tags/{q}`（`per_page=limit`）。
  - 凭据：`Authorization: token <token>`（`applyAuth`）。
- **GitLab**（`GitLabProvider`）：
  - 基于 `git_url` 的 scheme/host 与完整项目路径（去掉 `.git`，`url.PathEscape`）。
  - 文件：`/api/v4/projects/{project}/repository/files/{path}/raw?ref={ref}`；
  - tree：`/api/v4/projects/{project}/repository/tree?ref={ref}&recursive=true&per_page=1000`；
  - branches：`/repository/branches?per_page=100`；refs：空 `q` 只查 branches，非空并发查 branches/tags 并带 `search=<q>&per_page=limit`。
  - 凭据：`PRIVATE-TOKEN: <token>`。
- **Gitea**（`GiteaProvider`）：
  - scheme 跟随 `git_url`（支持 http 自建实例）；owner/repo 取路径前两段（去 `.git`）。
  - 文件先尝试 web raw：`<scheme>://<host>/{owner}/{repo}/raw/{branch|tag|commit}/{ref}/{filepath}`，ref 形式顺序 `branch`→`tag`→`commit`；命中后按 `host/owner/repo:ref` 缓存形式（后续请求优先，同时保留回退；缓存不自动过期）。
  - 回退 API raw（`openAPIRaw`）：`<scheme>://{host}/api/v1/repos/{owner}/{repo}/raw/{filepath}?ref={ref}`，该端点对 token/Basic 有稳定契约。
    - 触发条件：web raw 跳登录页且请求带凭据；web raw 返回 401/403 且带凭据且非限流；所有 ref 形式均 404 且带凭据。
    - 无凭据遇到登录页重定向 → `ErrAuthRequired`；无凭据三种形式均 404 → `ErrAuthRequired`（不泄露私有仓库存在性）。
    - 带凭据的登录重定向/API 登录重定向 → `ErrAuthRequired`（不会把登录 HTML 当文件返回）。
  - tree：`/api/v1/repos/{o}/{r}/git/trees/{ref}?recursive=true`；branches：`/api/v1/repos/{o}/{r}/branches?limit=100`；refs：空 `q` 查 branches；非空分支 `branches?limit=&q=` + 标签分页扫描（每页 50，最多 3 页，本地关键字过滤，若扫满标记 `truncated`）。
  - 凭据：有 token 用 `Authorization: token <token>`，否则用户名词 Basic。
- **登录页重定向识别**（`isLoginRedirect`，`provider.go:754-780`）：最终 URL 路径与请求路径不同、响应 `Content-Type` 含 `text/html`、最终路径末段为 `login`/`sign_in`/`signin` 且路径段数 ≤2 时判定为登录页，映射为 `ErrAuthRequired`。仓库重命名/路径标准化但内容类型不是 HTML 的重定向不误判。

#### 4.3.3 文件获取与大小/编码限制

- `Fetch`（缓冲）：先按 `extractHost(gitURL)`（不含端口）取 host 令牌桶限流；singleflight 合并键 `providerType:gitURL:ref:filepath:AuthFingerprint(auth)`；读取响应体用 `io.LimitReader(resp.Body, maxSize+1)`，读到 `maxSize` 以上返回 `ErrTooLarge`；`maxSize` 来自 `cache.max_file_size`（默认 50 MiB）。
- `FetchStream`（流式）：限流逻辑相同，但**刻意不经过 singleflight**（一份 Body 只能被一个读者消费）；请求头设 `Accept-Encoding: identity`（流式请求需要可信 Content-Length 以支撑前端进度条）。
  - 先按 `Content-Length`（仅当无 Content-Encoding）在写响应头前拦截超过 `maxSize` 的响应，返回 `ErrTooLarge`；
  - `Content-Encoding: identity` 视作无编码；`gzip`/`x-gzip` 用 `gzip.NewReader` 解压（ContentLength 置 -1）；其他编码（如 `br`）返回 `ErrUnsupportedEncoding`（→ 502）；非法 gzip 同样 502；
  - 解压后通过 `maxSizeReader` 再限制解压后字节数，超过返回 `ErrTooLarge`（防 gzip 炸弹）；
  - `Stream` 返回 `Body` 与 `ContentLength`（未知为 -1）。
- 状态码映射 `mapStatus`（缓冲/流式共用，`provider.go:136-161`）：
  - 200 → 成功；
  - 401 → `ErrAuthRequired`；
  - 403：若 `X-RateLimit-Remaining: 0` 或存在 `Retry-After` → `ErrRateLimited`，否则 → `ErrAuthRequired`；
  - 404：无可用凭据（无 token 且无 username）→ `ErrAuthRequired`；有凭据 → `ErrNotFound`；
  - 419 → `ErrUpstream419`；
  - 429 → `ErrRateLimited`（错误文本含 `HTTP 429`）；
  - 413 → `ErrTooLarge`；
  - 其它 → `*StatusError{Provider, Status}`。
- 传输错误 `transportError` 包装为 `request to <provider> upstream failed: ...`，不回显 URL/凭据头；`isLoginRedirect` 也会统一归入鉴权错误。

#### 4.3.4 SSRF 与限流

- `ssrf.go`：
  - host 解析前先去掉端口（支持 `[::1]:port`）；`deny_hosts` 优先拒绝，`allow_hosts` 命中直接放行（支持 `*` 通配，如 `*.gitea.*`）；不在列表中的 host：IP 字面量直接判断，域名先 `net.LookupIP` 再逐个判断；解析失败按拒绝处理。私网/环回/链路本地/未指定地址（`IsLoopback`/`IsPrivate`/`IsLinkLocalUnicast`/`IsLinkLocalMulticast`/`IsUnspecified`）默认拒绝。
  - 每个上游请求（含探测 URL、API 请求、文件 raw URL）在 `do` 中调用 `checkSSRF`；命中返回 `ErrHostNotAllowed`。
  - `SsrfHint` 在注册识别失败时检查 host 是否解析到私网且未被 allow，返回 `start server with --allow-host <host>...` 提示。
- 限流：`getLimiter(host)` 按 hostname（不含端口）创建令牌桶：速率 `rateLimit/60` 每秒、突发 `rateLimit`，默认 `100 req/min/host`；应用于 `Fetch`、`FetchStream`、`FetchTree`、`ListBranches`、`SearchRefs`；超限返回 `ErrRateLimited`（无上游请求）。
- 代理：`NewManager` 中若 `httpProxy`/`httpsProxy` 任一非空，设置 `http.Transport.Proxy` 按请求 scheme 选择；为空时使用默认 `Transport`（`Proxy` 为 nil；配置加载时才回退 `HTTP_PROXY`/`HTTPS_PROXY` 环境变量）。`fetch.timeout` 作为 `http.Client.Timeout`。
- 超时：`probeTimeout=5s`（独立探测）；其余请求受 `fetch.timeout`（默认 30s）控制；`context.DeadlineExceeded`/`net.Error.Timeout()` 归类 504。

#### 4.3.5 树、分支与 ref 搜索

- `FetchTree` 将三种平台响应统一转换为仅 `type=blob` 的节点 `{path,type:"file",size}`；`FilterRenderableFiles` 再用 `renderer.IsRenderable` 过滤。各平台限制见 §12。
- `ListBranches` 返回分支名数组（各平台单页最多 100 条，暂无分页）。
- `SearchRefs`：`limit` 默认 30、上限 100（handler 校验正整数，provider 再 clamp）；空 `q` 只返回分支；非空时 GitHub/Lab/Gitea 在服务端过滤，分支与标签并发查询，任一失败整体失败（不返回半截结果）；返回 `[]Ref{{name,type:"branch"|"tag"}}` 与 `truncated`（命中条数 ≥ limit 或扫描页数用尽）。

### 4.4 Cache 与文本缓存

- 内存缓存（`cache.go`）：
  - `New(ttl, maxEntries)` 用 `hashicorp/golang-lru/v2`；硬编码总量 `MaxMemoryBytes = 32 MiB`、单条 `MaxItemBytes = 2 MiB`；`Set` 先删同 key，条目 >2 MiB 直接丢弃，超 32 MiB 从最旧开始驱逐；`Get` 命中不刷新 TTL，过期惰性删除；`Invalidate(prefix)` 按前缀删；`RunJanitor(ctx)` 以 `min(ttl, 1min)` 周期调用 `CleanExpired`（ttl≤0 时按 1min）。
- 文本磁盘缓存（`text.go`）：
  - 常量：最多 `textEntries=8` 个文件、`indexStride=256` 行一个偏移、`maxHeadings=500`、标题标签最多 100 字节、`MaxPageBytes=2 MiB`、`MaxTextBytes=128 MiB` 硬上限、并发填充 `fills=4`、服务器并发分页请求槽位 8。
  - `TextStore.Load` 以 key 做读取缓存；未命中时 singleflight 合并填充；写临时文件时统一换行（`\r\n`/`\r` → `\n`），去掉末尾换行产生的幻影空行，空文件按 1 行处理；返回的 `TextFile` 持有行总数、偏移索引、`Size`、`Headings`。
  - `Page(f,start,end)` 用 seek 读取给定 0 基半开行区间，限制输出不超过 2 MiB；超长行截断并返回 `truncated=true`；非法区间返回错误；输出非法 UTF-8 替换为 `�`。
  - `Invalidate(prefix)` 删条目并递增 epoch（阻止旧填充回写）；`Close` 置关闭并删除所有临时文件；`CleanExpired` / `RunJanitor` 与内存缓存同周期清理过期条目。

### 4.5 渲染器（`internal/render/render.go`）

- `Kind(path)` 是扩展名判定唯一来源：
  - `KindHTML`：`.html`/`.htm`/`.xhtml`；
  - `KindMarkdown`：`.md`/`.markdown`（注意 `.mdx` 在内置文本表，按纯文本渲染）；
  - `KindImage`：`.png`/`.jpg`/`.jpeg`/`.gif`/`.bmp`/`.ico`/`.webp`/`.svg`；
  - `KindText`：内置 `renderableExts` 表（文档/脚本/语言/配置等，含 `.ps1/.psm1/.psd1/.bat/.cmd/.reg/.vbs`）、配置追加的 `extra_text_exts`、或无扩展名文件（保守按文本）；
  - `KindBinary`：其它有扩展名文件；
  - 常量 `KindUnsupported` 保留但当前 `Kind` 不返回它。
- `IsRenderable`：排除 `KindBinary`/`KindUnsupported`，其余（HTML/Markdown/Text/Image）为可预览；`FetchTree` 过滤与前端目录共用此判定。
- `Render(path, content)`：
  - `.csv`/`.tsv` 先转 Markdown 表格再走 goldmark；空内容或 CSV 解析失败回退纯文本 `<pre><code>`；
  - `KindHTML` 返回原样字符串（安全由承载方式处理，见 §7）；
  - `KindMarkdown` 用 goldmark：`extension.GFM`、`extension.Table`、`extension.Strikethrough`、`parser.WithAutoHeadingID()`、`html.WithUnsafe()`（允许 Markdown 内原始 HTML 透传）；
  - 其余（Text 等）输出 `<pre><code>`，转义 `&`、`<`、`>`（不转义引号，因为不在属性上下文）。
- 新增文本扩展名通过 `render.New(extra...)` 注入：规范化小写、自动补前导点、忽略空项；内置表保持只读、实例隔离；影响 `Kind`/`IsRenderable`/文件树过滤/`?raw=1` 的 `text/plain` 判定。

### 4.6 HTTP 层

见 §5 的接口契约与错误映射；核心文件为 `server.go`、`errors.go`、`pagination.go`。补充：

- Gin 使用 `ReleaseMode` + 默认 Logger/Recovery；`r.Use(s.authMiddleware())` 全局生效（密码为空时直接放行）。
- 静态资源 `/static/*` 从嵌入 FS 提供（`fs.Sub(web.Static, "static")`）；模板由 `web.LoadTemplates()` 装配（`templates/*.html` + `templates/partials/*.html`）。
- viewer 页面每次请求生成新 nonce；CSP 字符串为：
  `default-src 'self'; script-src 'self' 'nonce-<NONCE>'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob: *; connect-src 'self'; frame-src 'self'`。
- 登录/会话、请求校验、`requestBaseURL`、凭据解析详见 §4.1、§5、§7。

### 4.7 自更新（`gitweb upgrade`）

- `main.go:37` 在 `flag.Parse` 前识别子命令 `upgrade`。支持 `--yes`/`-y` 跳过确认、`--version <tag>` 指定目标 tag（默认查询 `releases/latest`）。
- 默认源：`api.github.com/repos/fimreal/gitweb`，可用 `GITWEB_UPGRADE_REPO` 覆盖；`GITHUB_TOKEN` 可选且只发往 API 源站；目标平台 linux/darwin amd64/arm64。
- 版本比较 `internal/upgrade/version.go`：语义化版本核心部分 + 预发布比较；伪版本（`v0.0.0-2023...`）与 `dev` 不参与比较。
- 安全边界（`internal/upgrade/upgrade.go`）：
  - 仅 HTTPS；API 请求每一跳严格同源；asset 下载只允许同源或固定 GitHub 资产 CDN 域名（端口 443），跨源重定向剥离 Authorization，显式限制最多 10 跳；
  - 归档校验 gzip CRC、tar 结构、目标二进制大小/架构/头部表边界；存在 API `digest`（sha256）则强制校验，否则存在 `<asset>.sha256` 时强制校验；校验失败原二进制不动；
  - 替换：同目录临时文件写完再 `os.Rename` 原子覆盖；错误信息固定分类，不带路径/URL/底层错误（版本号仅出现在 CLI 确认提示与成功摘要）。
- 本项目当前发布流水线见 §10。

### 4.8 Web 前端（当前实现）

**总体约束**：零构建、无 npm/框架/外链 CDN；模板与静态资源全部 `go:embed`；`web/embed.go` 中 `LoadTemplates` 统一 ParseFS，模板文件名（不含目录）不得重名（`web/embed_test.go` 守卫）。公共片段：`templates/partials/head.html`（charset、`viewport-fit=cover`、`tokens.css`、`theme.js`）、`controls.html`（主题/语言按钮，仅首页与登录页）。

- **设计变量**：`web/static/css/tokens.css` 是唯一颜色/圆角/阴影/字体变量定义处；`style.css`/`viewer.css`/`toast.css` 只消费不定义。`internal/server/design_tokens_test.go` 守卫：tokens 外禁止色号与变量定义、禁 `backdrop-filter`/`--glass-*`、禁 `:root:not(` 双写、禁 px 字号、消费变量必须已定义、浅色颜色变量在暗色块必须有值。基准字号 1rem=14px；主题只保留 `[data-theme="dark"]` 机制（`theme.js` 负责跟随系统/浅色/深色，`localStorage` 共享 `theme` 键，页面首帧前执行）。
- **页面**：
  - 首页 `index.html` + `app.js`：注册表单（Git URL、可选 pathid/ref/hidden）、最近 3 个公开站点卡片、右下角站点列表浮层（按 pathid/git_url/ref/provider 搜索、每页 5 条翻页、打开时请求 `/api/sites`）、简介折叠区、主题/语言按钮。
  - viewer `viewer.html`：共 3188 行，内联脚本约 2.9k 行（截至核对 commit 未拆分为 `static/js/viewer/`）；使用 `viewer.css` + `toast.css` + `toast.js`（`theme.js` 经 head 片段加载）。
  - login `login.html`：站点密码表单；error `error.html`：错误页；embed `embed.html`：独立分享页（仅标题带 + 正文，无 viewer chrome）。
- **viewer 文件树与布局**：
  - 文件树面板 `#floating-tree-window`：可拖拽标题栏、可原生 resize、单击 `-` 缩小为 48px 浮岛并支持边缘吸附（`SNAP_DIST=12`）。首次访问默认缩为迷你浮岛并弹引导气泡（`localStorage` 键 `gitweb_dock_bubble_seen`）；用户手动展开后写入 `gitweb_tree_start_expanded=1`，后续默认展开。位置/尺寸/停靠方向/尺寸/状态持久化在 `localStorage` 的 `gitweb_viewer_pos`（含 `dockSide`、`dockAutoFrom`、`dockOrigin`、`landscapeDockSide`、`dockW`/`dockH`、`winLeft/winTop/winWidth/winHeight`）。
  - 停靠：双击标题栏或双击文件项切换停靠/取消停靠；停靠态标题栏按钮可展开左/底/右菜单；停靠边缘（桌面 24px/触屏 32px 热区）拖拽调整宽高，尺寸存 `--dock-w`/`--dock-h`。默认方向由 `defaultDockSideForViewport()` 决定：`prefersBottomDock()` 为真（`vvH() > vvW()` 竖屏，或 `vvW() < 480px` 极窄屏）时停靠底部；否则恢复上次横屏侧栏方向 `landscapeDockSide`（left/right），无记录时左侧。`--reading-left/right/bottom` 挂在 `.main-content`（缺省回退 `#content-area`），同时给 `#content-area` padding 与 `#reading-bar` margin 让位；`--reading-left/right` 通过 `max(var(...), env(safe-area-inset-*))` 合并安全区，停靠面板 CSS 对左/右/底侧也加安全区 padding 与视口上限。header 高度由 `ResizeObserver` 同步到 `--header-h`，侧栏顶部跟随 header 收起（`head-hidden` 镜像到 `<html>`）。
  - 横竖屏/视口变化收敛：`initFloatingTree` 内统一入口 `reconcileViewportLayout(isInit)` 监听 `orientationchange`、`resize`、`visualViewport.resize` 与 `screen.orientation.change`（`orientationchange` 额外延迟 150ms/350ms 再收敛）。它按三态处理：迷你浮岛经 `clampMinimizedIsland()` 钳制在可视区；停靠态在竖屏/窄屏与横屏之间切换时自动从 side 改底部（记录 `dockAutoFrom`）或从底部恢复原侧栏（`restoredAuto`/`landscapeDockSide`），并清理残留内联定位/尺寸/transform（`clearWindowInlineGeometry()`）、`clampDockSize()`、重设让位变量；展开浮窗经 `clampFloatingWindow()` 钳制尺寸与坐标（被动钳制通过 `suppressResizeSaveForFrame`/`lastClampedSize` 避免覆盖用户保存尺寸）。
  - 文件搜索：输入框 `#tree-search` 默认折叠（`data-open="false"` + `inert`），点标题栏放大镜展开；按路径不区分大小写过滤，匹配片段高亮，`Esc` 清空查询回到树；折叠同时清空查询；所有布局默认收起。
  - 分支下拉：`#branch-trigger` 点击懒加载 `/api/sites/<pathid>/branches`，选中后临时切换 `currentRef`（不写 state）、清空前端内容缓存并重拉树。
  - 设置菜单：主题、语言、隐藏文件（默认隐藏任意一段以 `.` 开头的文件/目录，`showHidden` 不持久化）、行号（不持久化）、每页行数、显示源代码、下载、分享、站点信息（含 views/可见性开关 toggle）、切换 ref、凭据、删除站点；各按钮文案按当前状态/目标状态显示，中英双语通过 `data-en`/`data-zh`/`data-en-title`/`data-zh-title` 与 `lang` 键切换。
- **viewer 读取与渲染**：
  - 文件 URL `/<pathid>/<encoded path>?ref=<currentRef>`；前端 `contentCache` 是约 10 MiB 的内存 LRU（单条 >2 MiB 不存），键为 `currentRef|r或v|path`，命中显示小圆点并跳过网络请求；刷新树时清空前端缓存。
  - 类型分派：`.html`/`.htm` 用 `fetch` 获取文本后以 `srcdoc` 写入 `<iframe sandbox="allow-same-origin">`（**不加 `allow-scripts`**），并提示“在新标签页打开/查看源码”；图片直接 `<img src>`；其它文本请求 `&preview=auto&per_page=<linesPerPage>`：小文件返回 HTML 片段，长文件返回 `X-Gitweb-Text-Page: 1` 的分页 JSON；源码模式请求 `&preview=source&per_page=<linesPerPage>`。
  - 读取进度：顶部进度条 `#top-progress` 对可流式响应按真实 `Content-Length` 比例推进，无法取得长度或需整体渲染时使用渐近缓动到 80% 并在结束消失。
  - 凭据弹窗 `#auth-modal`：`401` 自动弹出或设置菜单手动打开；支持 token 与用户名/密码；默认存 `sessionStorage`（键 `gitweb_auth_<pathid>`），勾选“保存到浏览器（7 天）”存 `localStorage`（键 `gitweb_auth_saved_<pathid>`，带 `expiresAt`）并同时在 `localStorage`/cookie 中保留；同时写 `gitweb_repo_auth_<pathid>` base64 cookie（`path=/; SameSite=Lax`，https 时 `Secure`；会话 cookie 4 小时、持久 7 天）；清除凭据同时清两处存储与 cookie。
- **分页与目录 UI 规格**：详见 §8；关键实现为 `createContents`/`renderTextWithPagination`/`renderToc`/`jumpToLine`（`viewer.html:1762-1934`）、`initFloatingTree`/`reconcileViewportLayout`（`viewer.html:2046-3010`）。

---

## 5. HTTP API 契约与错误语义

### 5.1 路由表

| 方法 | 路径 | 鉴权（密码启用时） | 说明 |
| --- | --- | --- | --- |
| GET | `/` | 需要 | 首页 |
| GET | `/login` | 公开 | 未设 password 时 302 回 `/`；否则渲染登录页（解析 `redirect` base64） |
| POST | `/login` | 公开 | 提交 `password`、`redirect`；成功设会话 cookie 302，失败 401/锁定 429 |
| POST | `/logout` | 公开 | 删除会话与 cookie，302 到 `/login`（无密码时到 `/`） |
| GET | `/healthz` | 公开 | `200 {"status":"ok"}` |
| GET | `/static/*` | 公开 | 嵌入静态资源 |
| POST | `/api/sites` | 需要（401 JSON） | 注册站点，201 |
| GET | `/api/sites` | 需要 | 公开站点列表（hidden=false），含 views |
| DELETE | `/api/sites/:pathid` | 需要 | 注销站点并清缓存，200/404 |
| POST | `/api/sites/:pathid/refresh` | 需要 | 清该站点 cache + textCache，200/404 |
| PATCH | `/api/sites/:pathid/hidden` | 需要 | 设置 `{hidden:bool}`，200/404/400 |
| GET | `/api/sites/:pathid/tree` | 需要 | 可渲染文件树；支持 `?ref=`、凭据头/cookie |
| GET | `/api/sites/:pathid/branches` | 需要 | 分支列表（忽略 `?ref=`；`current` 为站点配置 ref） |
| GET | `/api/sites/:pathid/refs` | 需要 | 按 `q`/`limit` 搜索分支与 tag |
| GET | `/:pathid/*filepath` | 需要 | 空路径=viewer（Views+1）；非空=文件/分页/embed/raw |

> 说明：`authMiddleware` 对未登录的 `/api/*` 返回 `401 {"error":"authentication required"}`，页面请求 302 到 `/login?redirect=...`。服务未配置 `password` 时上述鉴权列全部跳过且无注册鉴权。

### 5.2 注册与站点管理 API 细节

- `POST /api/sites`
  - 请求：`{ "git_url": string(必填), "pathid": string?, "ref": string?, "hidden": bool? }`；JSON 解析失败/缺 git_url/URL 非法/provider 不识别/pathid 或 ref 校验失败均返回 400 `{"error":"..."}`。
  - 成功：201 `{"pathid":"...","url":"<base>/<pathid>/"}`。
- `GET /api/sites`：200 `{"sites":[{"pathid","git_url","ref","provider","created_at","views"}]}`；只含 `hidden=false`，不含凭据。
- `DELETE /api/sites/:pathid`：不存在 404 `{"error":"site not found"}`；成功 200 `{"status":"deleted"}`，同时 `cache.Invalidate(pathid+":")` 与 `textCache.Invalidate(pathid+":")`。
- `POST /api/sites/:pathid/refresh`：不存在 404；成功 200 `{"status":"refreshed"}`，清两类缓存（不重写 state）。
- `PATCH /api/sites/:pathid/hidden`：请求 `{"hidden":bool}`；JSON 解析失败 400；站点不存在 404 `{"error":"site not found"}`；成功 200 `{"hidden":bool}` 并立即落盘 state（如启用）。
- `GET /api/sites/:pathid/tree`：支持 `?ref=`（非法 ref 回落默认 ref）；凭据解析同文件请求；200 `{"files":[{"path","type":"file","size"}]}`；错误由 `writeProviderJSONError(c, err, "failed to fetch tree")` 分类。
- `GET /api/sites/:pathid/branches`：200 `{"branches":[...],"current": site.Ref}`；错误分类 action `"failed to list branches"`。
- `GET /api/sites/:pathid/refs`：`q` 先去首尾空格，长度 ≤100，字符仅 `[A-Za-z0-9._/-]` 且不含 `..`，否则 400 `{"error":"invalid ref query"}`；`limit` 可选，必须为正整数否则 400 `{"error":"invalid limit"}`（provider 再 clamp 到 100）；200 `{"refs":[{"name","type":"branch|tag"}],"truncated":bool,"current": site.Ref}`（空结果序列化为 `[]`）；错误 action `"failed to search refs"`。

### 5.3 文件端点查询参数

`GET /:pathid/*filepath` 支持：

| 参数 | 取值 | 语义 |
| --- | --- | --- |
| `ref` | 合法 ref | 覆盖站点默认 ref（临时，不写 state）；非法值记录 `[ref-rejected]` 日志并回落默认 ref |
| `raw` | `1` | 强制原始字节；文本类（HTML/MD/Text）以 `text/plain; charset=utf-8`；优先于分页（`raw=1` 与页参数同时存在时走 raw） |
| `embed` | `1` | 独立分享页：HTML 原样、图片套 embed 模板、MD/Text 渲染后套 `embed.html`；优先于分页 |
| `preview` | `auto` / `source` | 文本分页/渲染路径选择；`source` 返回原文（小文件直接明文，大文件走分页 JSON 但内容为源码）；`auto` 用于普通预览 |
| `page` | 正整数（默认 1） | 文本分页页码；非数字 400 `{"error":"invalid page"}`；≤0 截为 1，超过总页数截到最后一页 |
| `per_page` | 正整数（默认 1000，最大 5000） | 每页行数；非数字 400 `{"error":"invalid per_page"}`；自动 clamp 到 `[1,5000]` |

**优先级**：`raw=1` / `embed=1` 均不进入分页分支；`preview=source` 走分页路径（对小文件直接返回原文）；普通 MD/Text 在 `preview=auto` 或带 `page`/`per_page` 时按分页路径处理；Markdown/HTML 在 `preview=auto` + 页参数时仍走完整渲染/透传。

### 5.4 错误分类与 HTTP 映射（QEST-275 后的当前契约）

Provider 错误哨兵（`provider.go:22-30`）与 `classifyFetchError`（`errors.go:26-122`）共同决定状态码：

| 错误来源/哨兵 | HTTP 状态 | 消息要点（默认） | 响应头 |
| --- | --- | --- | --- |
| `ErrAuthRequired`（上游 401/403 非限流/无凭据 404/登录重定向） | 401 | `authentication required`（文件路径返回 JSON，触发前端凭据弹窗） | — |
| `ErrNotFound`（带凭据的上游 404） | 404 | `file not found`（文件路径 `error.html`，文本分页为 JSON） | — |
| `ErrHostNotAllowed`（SSRF/allow-deny） | 403 | 含 `target host not allowed (SSRF protection)` 与目标 URL | — |
| `ErrTooLarge`（本地超 `max_size` 或上游 413） | 413 | `file exceeds the configured size limit`（文本页/文件页 HTML；见下） | 上游 413 时当前不设置 UpstreamCode |
| `ErrRateLimited`（本地 host 限流） | 429 | `rate limit exceeded for this host, please try again later` | `Retry-After: 1` |
| `ErrRateLimited`（上游 429） | 429 | `upstream rate limit exceeded (HTTP 429), please retry later` | `Retry-After: 1`、`X-Gitweb-Upstream-Error: 429` |
| `ErrRateLimited`（上游 403 rate limit） | 429 | `upstream API rate limit exceeded (HTTP 403), please retry later` | `Retry-After: 1`、`X-Gitweb-Upstream-Error: 403` |
| `ErrUpstream419` | 502 | `upstream raw service or proxy returned HTTP 419` | `X-Gitweb-Upstream-Error: 419` |
| `ErrUnsupportedEncoding` | 502 | 含 `Content-Encoding=<enc>` 或 gzip 错误 | — |
| `*StatusError{Status:408/504}` | 504 | `upstream <p> timed out (HTTP <code>)` | `X-Gitweb-Upstream-Error: <code>` |
| `*StatusError{Status>=500}` | 502 | `upstream <p> failed with HTTP <code>` | `X-Gitweb-Upstream-Error: <code>` |
| `*StatusError{Status:429}` | 429 | `upstream <p> rate limited the request (HTTP 429), please retry later` | `X-Gitweb-Upstream-Error: 429`；注意 `Retry-After` 只在 `ErrRateLimited` 分支添加，当前 `mapStatus` 对 429 返回 `ErrRateLimited`，此 `StatusError{429}` 分支为兜底 |
| `*StatusError{Status:413}` | 413 | `upstream <p> rejected the file as too large (HTTP 413)` | `X-Gitweb-Upstream-Error: 413` |
| `*StatusError{Status:404}` | 404 | `not found on upstream <p> (HTTP 404)` | `X-Gitweb-Upstream-Error: 404` |
| `*StatusError{其它}` | 502 | `upstream <p> rejected the request with HTTP <code>` | `X-Gitweb-Upstream-Error: <code>` |
| `context.DeadlineExceeded` / `net.Error.Timeout()` | 504 | `upstream download timed out, check fetch.timeout and the repository service` | — |
| `context.Canceled` | 408 | `request canceled by client` | — |
| 传输错误含 `proxyconnect`/`proxy` | 502 | `upstream request via configured proxy failed: ...` | — |
| 其它未分类错误 | 502 | `upstream request failed: <err>` | — |

补充路径差异：

- **文件缓冲/流式响应**由 `serveFetchError` 输出：`ErrAuthRequired` 输出 JSON 401；`ErrRateLimited` 输出 JSON（带 `Retry-After`）；`ErrNotFound`/`ErrTooLarge`/其余 `error.html` HTML 页（状态码来自 classify）；任何 `UpstreamCode != 0` 都加 `X-Gitweb-Upstream-Error` 头。流式响应一旦开始写响应头后发生读取错误，只能中断连接并记日志，不能再改状态码，且不会把半截内容写入缓存。
- **文本分页路径**（`handleTextPage`）所有错误统一输出 JSON `{"error": info.Message}`，状态码用 `textPageErrorInfo`：`cache.ErrTextTooLarge` → 413（消息 `file exceeds the text preview disk limit (128 MiB)`）；`cache.ErrTextBusy` 或分页并发槽位满 → 503（`TextBusy` 带 `Retry-After: 1`）；其余转到 `classifyFetchError`；`ErrRateLimited`/`ErrTextBusy` 加 `Retry-After: 1`；`UpstreamCode != 0` 加 `X-Gitweb-Upstream-Error`。
- **JSON API**（tree/branches/refs）由 `writeProviderJSONError` 输出 `{"error": "<action>: <message>"}`（鉴权错误统一为 `authentication required`），并带 `X-Gitweb-Upstream-Error` / 限流时的 `Retry-After`。
- 上游状态码 419 是特殊契约：HTTP 层状态仍为 502，但必须下发 `X-Gitweb-Upstream-Error: 419`，前端 `viewer.html` 的 `httpErrorMsg` 按该头匹配 419 并显示专门提示（测试 `TestViewerRecognizes419UpstreamHeader` 守卫）。
- 业务错误：站点不存在（文件路径 / 管理 API）→ 404；注册参数非法 → 400；密码锁定 → 429 登录页；未登录 API → 401 JSON；渲染失败 → 500 `error.html`。

### 5.5 分页 JSON 响应契约

`GET /:pathid/<file>?preview=source|auto&page=N&per_page=M`（或直接带页参数）在走文本分页且非小文件快速路径时返回：

- 响应头：`Content-Type: application/json; charset=utf-8`（Gin JSON）、`Cache-Control: private, no-store`、`X-Gitweb-Text-Page: 1`；
- JSON 字段：
  ```json
  {
    "content": "第 start_line..end_line 行的文本（不含行尾换行，按 \\n 连接）",
    "page": 2,
    "per_page": 1000,
    "total_lines": 5000,
    "total_pages": 5,
    "start_line": 1001,
    "end_line": 2000,
    "size": 123456,
    "headings": [{"line": 0, "label": "# 标题"}],
    "truncated": false
  }
  ```
  `start_line`/`end_line` 为 1 基闭区间；`headings.line` 为 0 基行号；`truncated` 表示本页因 2 MiB 预算截断了某些超长行；`size` 是规范化换行后的总字节数。
- 小文件快速路径（`preview != "" && page == 1 && size <= 256 KiB`）不返回 JSON：`preview=source` 直接 `text/plain` 原文；否则返回渲染后的 HTML（`text/html`）。

---

## 6. 凭据与缓存隔离

### 6.1 凭据来源与优先级

`authFromHeader`（`server.go:950-999`）按以下顺序解析本次请求凭据：

1. `Authorization` 头：`Bearer <token>` 或 `token <token>` → `Auth{Type:"token"}`；`Basic <base64(user:pass)>` → `Auth{Type:"basic", Username, Password}`；
2. `PRIVATE-TOKEN` 头 → `Auth{Type:"token"}`；
3. cookie `gitweb_repo_auth_<pathid>`：值为 base64 的 JSON `{type,token,username,password}`，解码失败忽略；
4. 站点预置 `site.Auth`（仅当以上都没有解析出凭据且站点带 Auth；`authOverlay` 在此前已由 registry 按 pathid 生效）。

### 6.2 客户端保存与传输

- 运行时输入默认只存 `sessionStorage`（当前标签页）；勾选持久保存后写 `localStorage` 并带 7 天 `expiresAt`，页面加载时从 `localStorage` 恢复回 `sessionStorage` 并检查过期。
- 同步写 base64 JSON cookie `gitweb_repo_auth_<pathid>`（`path=/`、`SameSite=Lax`、https 时 `Secure`；会话 cookie 4 小时/持久 7 天）以支持浏览器导航、`<img>`、iframe 等无法附加 `Authorization` 头的请求；该 cookie 由 JS 写入，因此**不是 HttpOnly**。
- 每次 `fetch` 由 `authHeader()` 生成 `Authorization: Bearer` 或 `Basic` 头；401 时清除当前 sessionStorage 凭据与兜底 cookie、弹出凭据框，提交新凭据后重试当前请求（`authFetch` 循环；`localStorage` 中的持久记录由弹窗保存/清除流程处理）。
- 服务端：凭据只存在于本次请求的局部变量与 Provider 请求头；不写 state/磁盘/日志/List API；响应/错误文本不回显凭据或完整 URL（`transportError` 只保留底层错误摘要）。注意：`ErrHostNotAllowed` 消息包含目标 URL（但无凭据）。

### 6.3 缓存键与 singleflight 隔离

- 内容缓存的键：
  - 普通/embed：`fmt.Sprintf("%s:%s:%s:%s", pathID, ref, filepath, AuthFingerprint(auth))`；raw 追加 `:raw`；
  - 文本分页磁盘缓存：`fmt.Sprintf("%s:%q:%q:%q:%s", pathID, site.GitURL, ref, filepath, AuthFingerprint(auth))`（quoted 字段避免路径/分隔符歧义）。
- `provider.AuthFingerprint(auth)`（`provider.go:242-256`）：nil auth 返回固定 `"anon"`；否则对 `Type\x00Token\x00Username\x00Password\x00` 做 SHA-256，取十六进制前 16 位。凭据原文既不进缓存键，也不进缓存 value（value 只存文件字节/渲染片段/文本页 JSON）。
- Provider `Fetch` 的 singleflight 键：`providerType:gitURL:ref:filepath:AuthFingerprint(auth)`；相同凭据的并发请求合并，不同凭据/匿名并发互不共享上游结果。`FetchStream` 不使用 singleflight（每个流式请求独立上游连接），但缓存仍按上述键隔离。
- 缓存失效：站点注册/删除/刷新不会在不同凭据间串用；`DELETE` 与 `refresh` 以 `pathid:` 前缀同时清理内存缓存与文本磁盘缓存；`TextStore.Invalidate` 通过 epoch 拒绝跨 refresh 的旧填充结果发布。
- 预置凭据 overlay：`main.go` 用 `buildAuthOverlay` 以 `pathid` 为键构建只读 map，`Registry.Get` 只在站点自身 `Auth==nil` 时返回带 overlay 的副本；overlay 不进 snapshot/state，`SetAuthOverlay` 深拷贝输入；重启后由 config 重新构建。运行时注册的站点永远不写 state 凭据；预置私有站点若未写 `pathid`，首次随机 id 后重启无法匹配 overlay，启动会打 `missingAuthWarnings` 警告。

---

## 7. 安全边界（可核对结论）

| 边界 | 当前实现 | 代码/测试 |
| --- | --- | --- |
| 注册 URL 校验 | http/https、≤2048 字符、无空白/userinfo、host 白名单字符与合法端口；拒绝 `github.com@evil.com` 混淆 | `server.go:1057-1129`、`server_test.go:119-270` |
| pathid/ref 校验 | pathid `[a-zA-Z0-9_-]{1,32}` 且非 `api/static/healthz`；ref 1–200、`[a-zA-Z0-9._/-]`、禁 `..`/`.lock`/首尾点段；`?ref=` 非法回落默认值 | `registry.go:173-390`、`server.go:587-603`、`server_test.go:154-214` |
| SSRF | 每个上游 URL（含探测）先校验 host；deny 优先、allow 通配；私网/环回/链路本地/未指定默认拒绝；域名解析失败拒绝；命中返回 403 + 可操作提示 | `ssrf.go`、`provider.go:111-116,885-908`、`qest275_test.go:282` |
| 文件大小 | 缓冲/文本读取 `LimitReader(maxSize+1)`；流式检查 Content-Length 并解压后 `maxSizeReader`；超限 413，不缓存半截 | `provider.go:119-132,396-464,485-505`、`qest275_test.go:400,428` |
| 编码安全 | 流式只允许 identity/gzip/x-gzip；`gzip` 解压后限长；其他编码 502 | `provider.go:425-463`、`provider_test.go`/`server/qest275_test.go` |
| CSP | 仅 viewer 页面下发，含每请求随机 nonce；`script-src 'self' 'nonce-...'`；禁内联脚本无 nonce，限制 `connect-src 'self'`、`frame-src 'self'` | `server.go:29-45,618-643`、`csp_test.go` |
| HTML 沙箱 | viewer 中用户 `.html` 经 `iframe sandbox="allow-same-origin"`（无 `allow-scripts`）+ `srcdoc` 承载；不把用户 HTML 直接注入主文档 | `viewer.html:1665-1716` |
| Markdown/文本 | 文本转义 `&<>`；Markdown 使用 goldmark，`html.WithUnsafe()` 允许原始 HTML；主文档由 CSP 限制脚本执行，但允许 HTML/CSS | `render.go:80-85,207-212` |
| 密码/会话 | 32 字节随机 token（base64url），内存 `sync.Map`，30 天过期；cookie `HttpOnly` + `SameSite=Lax` + 按 `X-Forwarded-Proto`/TLS 判断 `Secure`；登录失败按 IP 10 次锁 5 分钟；10 分钟清理过期失败记录（1 小时宽限）；POST `/logout` | `server.go:75-114,175-346` |
| 开放重定向 | `/login` 的 `redirect` 仅接受单个 `/` 开头的本地路径，拒绝 `//`、`/\`；base64 解码失败回落 `/` | `server.go:214-225,237-255` |
| 凭据隔离 | 见 §6；缓存/singleflight 键使用指纹，状态文件不含凭据，List API 不含凭据 | `provider.go:242-256`、`server.go:663`、`server_test.go:272-405`、`provider_test.go:301-470` |
| 代理头 | `X-Forwarded-Proto`/`Host` 仅做语法白名单校验后用于生成 URL/判断 Secure；不认证来源 | `server.go:166-171,1032-1129`、`server_test.go:234-270` |
| 自更新 | 仅 HTTPS，API 同源、asset 域名白名单 + 端口 443、跳数上限、token 仅 API 源站、归档/结构/摘要校验、原子替换 | `internal/upgrade/upgrade.go` 及 `*_test.go` |

**需要部署方知晓的边界事实**：

- CSP 只在 viewer 路由下发；直接访问 `/<pathid>/<file>` 返回的 HTML、以及 `?embed=1` 的 HTML 响应没有 CSP/sandbox 头（embed 对 HTML 直接透传原始页面）。viewer 内的 `.html` 才经过 sandbox iframe；不要把不可信仓库的原始 `.html` 直接当作安全页面分享。
- Markdown 的 `html.WithUnsafe()` 允许原始 HTML 进入主文档；CSP 禁止脚本执行（无 nonce 的内联脚本与外部任意源被挡），但样式/DOM/同源网络请求仍需按不可信内容对待；若启用 `script-src 'self'`，同源 `/static/*` 之外的脚本被禁止，静态目录不允许用户写入。
- Provider 出站 HTTP 客户端没有自定义 `CheckRedirect`：Go 默认最多跟随 10 次重定向；SSRF 校验只作用于初始上游 URL，重定向目标不会再过 `checkSSRF`，且域名校验与拨号解析分开（DNS rebinding 理论面）；目前仅通过 `isLoginRedirect` 识别登录页重定向。高安全部署应限制出站网络或后续补 `CheckRedirect`。
- `X-Forwarded-*` 头可被能直连服务的客户端伪造，影响展示 URL 与 cookie `Secure` 标记；应放在可信反代后并剥离外部同名头。
- 全局密码是单一共享密钥；无多用户/角色/审计。会话只在内存，重启后全部失效。
- 仓库凭据 cookie `gitweb_repo_auth_<pathid>` 非 HttpOnly；同源 XSS 或浏览器扩展可读取；不启用“保存到浏览器”时仅 sessionStorage（仍可被同源脚本读取，但 CSP 限制注入脚本）。

---

## 8. 分页与目录规格

### 8.1 服务端长文本分页（`internal/server/pagination.go` + `internal/cache/text.go`）

- **触发**：见 §3.3/§5.3；`raw=1` 与 `embed=1` 优先于分页；`preview=auto` 用于普通文本预览；`preview=source` 用于源码视角。
- **参数与截断**：
  - `page`：缺省 1；`strconv.ParseInt` 失败返回 400；`max(1, min(n, 1<<30))`，之后按 `total=(lines+per_page-1)/per_page` 再 `min(page,total)`；
  - `per_page`：缺省 1000；解析失败 400；`max(1, min(n, 5000))`。
- **磁盘缓存**：首次完整下载后写入临时文件 `gitweb-text-*`（系统临时目录，0600），内存只保留 `TextFile` 元数据：`Size`、`Lines`、每 256 行的 `offsets`、最多 500 个 `Heading{Line,Label}`；`TextStore` 最多保留 8 个文件，单文件硬上限 128 MiB（即使 provider `max_file_size` 配置为 0 也受此限制），最多 4 个并发填充，同一 key 并发填充 singleflight；过期/关闭/淘汰时删除临时文件；`Invalidate` 递增 epoch。请求上下文取消只停止等待，不取消共享下载（下载受 provider `fetch.timeout` 约束）。
- **行索引与标题**：换行归一化（`\r\n`/`\r` → `\n`）；末尾换行不产生幻影空行；空文件按 1 行；标题启发式 `headingPattern`（`text.go:255`）匹配代码声明（`func/class/type/...`）、Markdown `#` 标题、`[label]` 引用行、注释分节/MARK/region、`<h1..6>` 与带 `id=` 的标签行；标题标签截取前 100 字节；最多 500 条。
- **页输出**：`TextFile.Page` 最多输出 `MaxPageBytes = 2 MiB`；超长行按 UTF-8 边界截断并置 `truncated`；`Content` 中行间用 `\n` 连接；非法 UTF-8 替换 `�`。
- **小文件快速路径**：`preview` 非空、`page=1`、`size <= 256 KiB` 时不解分页 JSON，直接返回渲染/原文（见 §5.5）。
- **并发保护**：`handleTextPage` 用 8 槽信号量限制同时分页输出，满则 503 + `Retry-After: 1`；`TextStore` 关闭或填充 busy 返回 503（`ErrTextBusy`）。
- **响应头**：`Cache-Control: private, no-store`、`X-Gitweb-Text-Page: 1`（分页 JSON 时）；不向可能共享缓存发出可缓存指令。

### 8.2 前端分页控件（`viewer.html`）

- 默认每页 1000 行，可在设置 → “每页行数（1–5000）”弹窗 `#page-size-dialog` 修改，保存到 `localStorage('gitweb_lines_per_page')`；范围外/非整数拒绝提交；切换后对当前 `.code-container` 派发 `page-size-change` 重新分页。
- 源码/代码文本渲染为 `.code-container`（带文件标题栏和 `data-line-offset`），页面底部阅读栏 `#reading-bar` 在总页数 >1 时显示 `.reading-controls`：上一页、页码输入/总页数、下一页、折叠按钮；页码输入支持 Enter/blur 校验跳转；折叠后只显示 `⌃ page/total`，`aria-expanded` 同步；翻页后焦点移到代码区且滚动归零。
- 小文件（HTML 片段，含 `<pre><code>` 的文本）在前端按 `linesPerPage` 本地切分，不产生额外网络请求；大文件走服务端分页 JSON，仅按需请求当前页并缓存当前页/首屏快照；服务端 `truncated` 为真时显示“本页预览已截短。请下载文件查看完整内容。”提示。
- 图片/HTML iframe 文件不显示分页控件。

### 8.3 目录（TOC）规格

- 目录只在 `#reading-bar` 存在条目时创建；容器为 `<details class="viewer-toc">`，**默认收起**（`toc.open=false`，`summary` 初始 `aria-expanded="false"`；`toggle` 事件与点击后的 `requestAnimationFrame` 同步 `aria-expanded`）；`<summary>` 文案为 `Contents/目录`。列表 `.viewer-toc-list` 绝对定位在阅读栏上方右侧，宽度 `min(320px, 100% - 安全边距)`，`max-height: min(50dvh, 420px, calc(100dvh - var(--header-h, 56px) - var(--reading-bottom, 0px) - 48px))` 内部滚动，避免顶到页头或底部停靠文件树。
- **Markdown 文档**：从渲染后的 `.markdown-body` 中取 `h1..h6`（过滤空白文本）生成目录；每项显示标题文本；层级通过 CSS 变量 `--toc-depth = tag-1` 缩进；点击后关闭目录并 `focusReadingTarget` 滚动到对应标题（考虑 header 高度 +16px）；`Esc` 在目录打开时关闭并把焦点还给 summary。
- **代码/纯文本与源码模式**：优先使用服务端分页 JSON 返回的 `headings`（大文件），小文件/本地分页用前端启发式按同样规则提取，最多渲染服务端返回的 500 条；每项显示 `标题 · (行号+1)`；点击后若目标行不在当前页，先请求对应页（`floor(line/linesPerPage)+1`），渲染完成后滚动并聚焦到该行（通过字符 offset 的 Range 计算行位置）。
- **无条目**：不创建目录元素，不占位（`#reading-bar` 为空时 CSS 不显示/不占空间）。
- **目录与布局**：目录位于阅读栏 `#reading-bar` 内（`.main-content` 底部正常文档流，`:not(:empty)` 时为 flex 项，带安全区 padding/margin）。只有目录、没有分页 `.reading-controls` 时，阅读栏进入紧凑模式（`:not(:has(.reading-controls))`：`justify-content: flex-end`、`padding-block: 0`、`border-top: 0`，只保留右侧紧凑的“目录”summary 入口，不长期占据整行正文空间）。目录默认收起，打开后的列表通过上述 `max-height` 扣除页头、`--reading-bottom` 与阅读栏高度；停靠底部文件树时 `.main-content` 的 `--reading-bottom` 同时作用于 `#reading-bar` 的 `margin-bottom`，目录入口与弹层均在底部停靠列表上方避让；正文区在存在非空阅读栏时通过 `.content-area:has(+ .reading-bar:not(:empty)) { padding-bottom: 24px }` 留出空间。

---

## 9. 配置参考

### 9.1 YAML 字段

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `base_url` | 无 `-config` 时 `http://localhost:8080`；有 config 且缺省为空 | 用于生成返回链接/回退；请求头合法时 `requestBaseURL` 优先用 `X-Forwarded-Proto/Host` |
| `listen` | `:8080` | HTTP 监听地址 |
| `password` | 空 | 非空启用全局登录；`-password` 可覆盖 |
| `state_file` | 空（未配置，继续继承） | state 文件路径；优先级见 §4.1；空不代表关闭；`-state ""`/`GITWEB_STATE=""` 才是纯内存 |
| `cache.ttl` | `60s` | 内存缓存 TTL 与文本磁盘缓存 TTL；janitor 周期 `min(ttl,1m)` |
| `cache.max_entries` | `2048` | 内存 LRU 条目上限（另有固定 32 MiB 字节上限） |
| `cache.max_file_size` | `52428800`（50 MiB） | Provider 单文件大小上限（缓冲/流式/文本预览）；0 表示不设 provider 限制（文本硬上限 128 MiB 仍生效） |
| `fetch.timeout` | `30s` | `http.Client.Timeout`（含连接/读取） |
| `fetch.http_proxy` / `fetch.https_proxy` | 空 | 显式代理；配置为空时 `config.Load` 回退环境变量 `HTTP_PROXY`/`http_proxy`、`HTTPS_PROXY`/`https_proxy`；`-http-proxy`/`-https-proxy` 覆盖 |
| `fetch.allow_hosts` | `[]` | SSRF 放行名单，支持 `*` 通配；`-allow-host` 追加逗号分隔项 |
| `fetch.deny_hosts` | `[]` | SSRF 拒绝名单（优先级高于 allow） |
| `fetch.rate_limit` | `100` | 每 host 每分钟请求数（实际构造为每秒 `rate/60`、burst=`rate`） |
| `fetch.github_base_url` | 空 | GitHub Enterprise 根（如 `https://ghe.example.com`）；必须 http/https、有 host、无 path/query/fragment；仅对匹配 host 的仓库生效 |
| `render.extra_text_exts` | `[]` | 追加为 `KindText` 的扩展名，可带/不带点、大小写不敏感；默认内置表含 `.ps1/.psm1/.psd1/.bat/.cmd/.reg/.vbs` |
| `sites[]` | `[]` | 预置站点：`git_url`、`pathid`、`ref`（默认 `main`）、`hidden`、`auth{type:token|basic, token, username, password}`；整份 YAML 支持 `${VAR}` 环境变量展开 |

### 9.2 命令行与状态

```
gitweb [-config FILE] [-listen ADDR] [-base-url URL] [-password PW]
       [-http-proxy URL] [-https-proxy URL] [-state PATH]
       [-allow-host HOST[,HOST...]] [-v]
gitweb upgrade [--yes|-y] [--version TAG]
```

- `-v` 打印 `gitweb <version>`（构建时通过 `-ldflags "-X main.version=..."` 注入，未注入时为 `dev`）。
- `gitweb upgrade` 的环境变量：`GITHUB_TOKEN`（可选，只发 API 源站）、`GITWEB_UPGRADE_REPO`（覆盖默认 `fimreal/gitweb`）。非 TTY 且未带 `--yes` 直接拒绝执行；`--version` 显式指向旧版本时走 downgrade 流程（提示 `(downgrade)`，不指定版本时若 latest 更旧则拒绝）。
- 容器环境：`GITWEB_STATE` 可被镜像设为 `/data/gitweb.state.json`，但配置文件中的非空 `state_file` 优先级更高。

---

## 10. 构建、部署与 CI

- **本地构建**：`go build -o gitweb ./cmd/gitweb`；`go test ./...`、`go vet ./...`。
- **单二进制**：`web/embed.go` 通过 `//go:embed templates static` 嵌入；`Dockerfile` 多阶段构建（`golang:1.26-alpine` → `alpine:3.20`），CGO 关闭，最终镜像只含 `/app/gitweb`；`USER app`（uid 10001），`/data` 归 app 所有，`ENV GITWEB_STATE=/data/gitweb.state.json`，`EXPOSE 8080`，默认 `ENTRYPOINT ["/app/gitweb"]`、`CMD ["-listen", ":8080", "-base-url", "http://localhost:8080"]`。
- **Docker 运行注意**：镜像内已有 `GITWEB_STATE`；若挂载配置且写非空 `state_file`，会覆盖该环境变量；要使用命名卷请写 `/data/gitweb.state.json`。
- **CI/发布（截至核对 commit）**：
  - `.github/workflows/docker.yml`：`v*` tag 或 `workflow_dispatch` 触发，构建并推送 linux/amd64 + linux/arm64 镜像到 Docker Hub（secrets 提供凭据）。
  - `.github/workflows/release.yml`：`v*` tag 或 `workflow_dispatch` 触发，构建 linux/darwin × amd64/arm64 单二进制（`-trimpath -ldflags="-s -w -X main.version=${GITHUB_REF_NAME:-dev}"`），打包上传 artifact，并按 conventional commit 生成 release notes 发布 GitHub Release。
  - 当前没有 PR/push 触发的统一测试工作流；本地质量门禁为 `go test ./...` + `go vet ./...` + `gofmt -l .`。
- **反向代理**：建议在可信反代后使用，配置 `base_url` 为外部地址；反代设置 `X-Forwarded-Proto/Host` 时需剥离外部伪造头（语法校验不是身份校验）。

---

## 11. 测试与验证指南

### 11.1 2026-12-25 核对执行结果（commit `d57c203`）

执行：

```bash
go test ./...
go vet ./...
```

结果：所有包测试通过（`cmd/gitweb`、`internal/cache`、`internal/config`、`internal/provider`、`internal/registry`、`internal/render`、`internal/server`、`internal/upgrade`、`web`），`go vet ./...` 无输出。该环境 Go 位于 `/usr/local/go/bin/go`（若 PATH 未包含则使用绝对路径）。

### 11.2 规格到测试的对应（关键结论复现方式）

| 规格结论 | 复现/守卫测试 |
| --- | --- |
| GitHub `.go` 流式预览支持 identity/gzip，不再 502 | `internal/provider/qest275_test.go:TestGitHubGoFileStreamWithRealisticEncodings`、`internal/server/qest275_test.go:TestGitHubGoTextPreviewSucceeds` |
| Gitea 带 token/Basic 时 web raw 401/403/登录重定向/404 回退 API raw | `internal/provider/qest275_test.go:TestGiteaAuthWebRawFallbackToAPIRaw`、`TestGiteaPrivateLoginRedirectWithoutAuth`、`internal/server/qest275_test.go:TestGiteaAuthTextPreviewAndTree` |
| 错误不再统一 502：500/502/503→502、504→504、419→502+header、429→429+Retry-After、403 限流→429、编码错误→502 | `internal/server/qest275_test.go:TestFetchErrorClassification`、`TestServeFetchErrorPaths`、`internal/server/pagination_test.go` |
| SSRF 拒绝返回 403 且带提示 | `internal/server/qest275_test.go:TestSSRFBlockReturns403`、`internal/provider/provider_test.go:TestFetchSSRFBlocked` |
| 上游 tree 带凭据 404 → 404 而非 502 | `internal/server/qest275_test.go:TestTreeUpstream404WithAuthIs404Not502` |
| 文本分页参数/行数/CRLF/超长行截断/小文件快速路径/只下载一次 | `internal/server/pagination_test.go:TestTextPagination`、`TestTextPaginationUpstream`、`internal/cache/text_test.go` |
| gzip 解压后超限返回 413；文本缓存 busy 503+Retry-After | `internal/server/qest275_test.go:TestGzipDecompressedTooLargeReturns413`、`TestTextPageCacheBusySetsRetryAfter` |
| 前端识别 419 响应头 | `internal/server/qest275_test.go:TestViewerRecognizes419UpstreamHeader` |
| 横竖屏/窄屏布局收敛、安全区与底部停靠让位契约（QEST-274） | `internal/server/viewer_orientation_test.go:TestViewerOrientationReflowContracts` |
| 目录默认收起、紧凑入口、弹层扣减阅读栏/底部停靠高度（QEST-276） | 无独立自动化用例；按 §11.3 手工验收并在浏览器复核 CSS/ARIA |
| 凭据隔离缓存/预设凭据回退/缓存失效/并发 singleflight 隔离 | `internal/server/server_test.go:TestSiteFileCacheIsolatedByCredential`、`TestSiteFileCachePresetAuthFallback`、`TestSiteCacheInvalidatedAcrossCredentialRefAndRawKeys`、`internal/provider/provider_test.go:TestFetchConcurrentCredentialIsolation` 等 |
| 流式响应 Content-Length、编码处理、大小限制、透传与缓存 | `internal/provider/stream_test.go`、`internal/server/stream_test.go` |
| 脚本扩展名按文本渲染并转义注入；自定义 `extra_text_exts` 影响树过滤/raw | `internal/server/stream_test.go:TestScriptExtensionsServeAsText`、`TestScriptExtensionsEscapeInjection`、`TestTreeFilterFollowsExtraTextExts`、`TestConfiguredExtraTextExts` |
| 模板骨架、资源清单、CSP nonce、设计变量约束 | `internal/server/assets_test.go`、`csp_test.go`、`design_tokens_test.go`、`template_render_test.go`、`web/embed_test.go` |
| state 持久化探针/round-trip/overlay/路径优先级 | `internal/registry/registry_test.go`、`cmd/gitweb/main_test.go`、`internal/config/config_test.go` |
| 自更新下载/校验/重定向/降级 CLI | `internal/upgrade/*_test.go`、`cmd/gitweb/upgrade_cli_test.go` |

### 11.3 手工浏览器验收清单（前端无浏览器自动化，需人工复核）

- 320px 窄屏与桌面：首页注册、站点列表浮层搜索/翻页；viewer 文件树展开/搜索/拖拽/停靠/缩小、设置菜单与中英/主题切换（宽度 <480px 时应默认底部停靠；首次访问默认迷你浮岛并弹气泡）。
- 横竖屏与窗口 resize：横→竖、竖→横、窗口 resize 后文件树均应可见且可操作；停靠态自动按 `prefersBottomDock()`/`landscapeDockSide` 重排（横→竖改底部、竖→横恢复原侧栏或默认左侧），展开浮窗与迷你浮岛被钳制在可视区且不覆盖用户保存尺寸；停靠底部时正文与阅读栏均被 `--reading-bottom` 让开。
- 文件查看：Markdown 渲染与目录（默认收起、`aria-expanded` 同步、Esc 关闭、点击条目关闭并跳转、弹层顶边不越过页头/底停靠列表）、代码/纯文本大文件分页（每页行数修改、翻页折叠、源码模式）、`.html` 沙箱 iframe（脚本不执行）、图片、CSV/TSV 表格、`?embed=1`、`?raw=1`。
- 私有仓库：点击凭据弹窗 / 401 自动弹窗、token 与 Basic、保存 7 天/仅会话、清除凭据、预置凭据访问。
- 访问密码：未登录跳转登录页、redirect 只回站内、错误密码计数/锁定、登出后不能访问。

---

## 12. 已知限制（截至核对 commit）

1. **单文件模型**：不重写相对链接、不提供目录索引页/静态资源重写；外部图片/脚本相对路径会按当前站点 URL 解析而失效。
2. **Provider 分页/截断**：
   - GitHub tree 请求 `recursive=1` 后忽略 API 的 `truncated` 标志，超大仓库可能只得到部分树；
   - GitLab tree 固定 `per_page=1000` 无翻页；
   - 三平台 branches 列表只取第一页（100 条）；
   - ref 搜索上限 100 条；GitHub `matching-refs` 为前缀匹配，GitLab/Gitea 为关键字匹配；GitHub/GitLab 仅有 `len(result)>=limit` 推断 `truncated`；Gitea 标签扫描最多 3×50 条，超过时 `truncated=true`。
3. **出站重定向/SSRF 边界**：SSRF 只校验初始上游 URL；Go 默认跟随最多 10 次重定向且不重新校验目标 host；见 §7。
4. **缓存边界**：内存缓存单条 >2 MiB 不缓存、总量 32 MiB；文本磁盘缓存最多 8 个文件（临时目录）、单文件 128 MiB 硬上限；进程崩溃可能遗留 `gitweb-text-*` 临时文件；缓存不跨实例共享。
5. **持久化边界**：state 单写者、无文件锁、无 fsync；views 每 5 秒 flush，崩溃可能丢最近 ≤5 秒计数；运行期写 state 失败只记日志不回滚；预置凭据 overlay 依赖显式 `pathid`，空 pathid 预置的重启告警。
6. **会话/密码**：单共享密码；会话仅内存，重启全部失效；`loginFailures` 有 10 分钟清理（1 小时宽限），但会话过期条目只在访问时惰性删除，未做独立会话清理。
7. **前端实现现状**：viewer 仍是 `viewer.html` 内联单脚本（零构建约束）；`2026-08-30` 计划中的脚本文案拆分/视图侧栏阶段未落地。QEST-274/QEST-276 已提供横竖屏/窄屏布局收敛（`reconcileViewportLayout`/`prefersBottomDock`/安全区与 `--reading-*` 让位）和目录默认收起/底部停靠避让，但前端无浏览器自动化，布局回归依赖 `viewer_orientation_test.go` 静态契约 + §11.3 人工验收；目录仅覆盖 Markdown 标题与文本/源码启发式，图片/HTML iframe/二进制无目录。`X-Forwarded-*` 头不做来源认证。
8. **HTML 直出**：`?embed=1` 或直接文件路径的 HTML 响应不带 CSP/sandbox；Markdown `WithUnsafe` 允许原始 HTML；viewer 内 iframe `allow-same-origin` 是当前隔离边界（无 `allow-scripts`）。
9. **外部依赖/网络**：公网 GitHub 依赖 `raw.githubusercontent.com`/`api.github.com` 可达性，网络不可达表现为上游传输错误（502/504 分类消息）；Gitea 自建与 GitHub Enterprise 需正确配置 DNS/SSRF allow/`github_base_url`。
10. **管理 API 公开**：无注册鉴权；启用密码后 `/api/*` 与页面共用单一登录态；未启用时任何能访问服务的人可注册、刷新、改 hidden、删除站点（依赖部署网络边界）。

### 不在本期范围（历史未来扩展，未实现）

- webhook 主动刷新、Redis/外部缓存多实例、stale-while-revalidate（需同时处理凭据隔离）、自定义通用 raw 模板规则（需配合严格 SSRF 白名单）、独立 `gitweb downgrade` 子命令或列出 release 列表（当前用 `upgrade --version` 实现降级）。

---

## 13. 代码对应索引（核对 commit `d57c203`）

| 结论 | 位置 |
| --- | --- |
| 路由与中间件 | `internal/server/server.go:116-146`、`:175-189` |
| viewer CSP/nonce | `internal/server/server.go:29-45`、`:618-643`、`internal/server/csp_test.go` |
| 文件响应分支/缓存键/流式转发 | `internal/server/server.go:605-785`、`:789-886` |
| 分页入口与参数截断 | `internal/server/pagination.go:25-113` |
| 错误分类 | `internal/server/errors.go:26-122`；文件输出 `server.go:888-940` |
| 请求凭据解析 | `internal/server/server.go:950-1021` |
| 注册/校验/请求 URL | `internal/server/server.go:358-419`、`:1032-1129` |
| Provider 错误哨兵与传输错误 | `internal/provider/provider.go:22-59` |
| 状态码映射/鉴权头/单文件获取 | `internal/provider/provider.go:119-225`、`:351-464` |
| 凭据指纹 | `internal/provider/provider.go:242-256` |
| Gitea ref 形式探测与 API raw 回退 | `internal/provider/provider.go:640-780` |
| GitHub 企业版/URL 构造 | `internal/provider/provider.go:64-108`、`:521-586` |
| 平台识别/探测 | `internal/provider/provider.go:812-944` |
| SSRF | `internal/provider/ssrf.go:14-104` |
| tree/branches/过滤 | `internal/provider/tree.go:17-271` |
| ref 搜索 | `internal/provider/refs.go:45-358` |
| 内存缓存 | `internal/cache/cache.go:12-110` |
| 文本磁盘缓存/行索引/标题启发 | `internal/cache/text.go:19-336` |
| 渲染分派/goldmark/CSV/转义 | `internal/render/render.go:27-212` |
| Registry/state/overlay | `internal/registry/registry.go:57-391`、`store.go:11-109` |
| 配置默认值与校验 | `internal/config/config.go:70-145` |
| 启动装配/state 路径/优雅退出/upgrade CLI | `cmd/gitweb/main.go:34-232`、`:234-489` |
| 嵌入模板/静态资源 | `web/embed.go:1-28`、`web/templates/*`、`web/static/*` |
| 前端分页/目录/渲染 | `web/templates/viewer.html:1762-1934`（`createContents`、`renderTextWithPagination`、`renderToc`、`jumpToLine`） |
| 前端文件树/停靠/旋转收敛 | `web/templates/viewer.html:1952-3010`（`POS_KEY`、`initFloatingTree` 2046、`prefersBottomDock` 2087、`clampFloatingWindow` 2152、`clampMinimizedIsland` 2362、`insetHost` 2423、`clampDockSize` 2434、`dockTo` 2452、`defaultDockSideForViewport` 2719、`reconcileViewportLayout` 2774、启动态 2943-3010）；`web/static/css/viewer.css:375-390`（安全区/阅读栏）、`:1149-1236`（阅读栏与目录弹层）、`:851-890`（停靠三侧） |
| 横竖屏/窄屏布局静态契约 | `internal/server/viewer_orientation_test.go:15`（`TestViewerOrientationReflowContracts`） |
| 自更新安全边界 | `internal/upgrade/upgrade.go:1-652`、`version.go:1-134` |

---

## 14. 仍影响当前设计的历史决策（压缩记录）

以下仅保留塑造当前实现的约束；已失效的历史细节已从现行规格删除：

- **path 前缀而非子域名**：单域名单证书即可部署，代价是同源隔离弱（§7 已记录）。
- **不 clone、不重写相对链接、只读**：决定了 Provider 只做单文件 raw/API 拉取，以及非目标列表。
- **公开服务，无注册鉴权**：旧 `admin_token`/注册鉴权已删除；仅保留可选单密码层作为部署侧收紧。
- **私有仓库凭据运行时输入**：不在注册接口接收凭据；浏览器持有、服务端按请求使用；预置私有站点仅通过 config `sites[].auth` + 内存 overlay。
- **HTML 用 sandbox iframe、严格 CSP**：viewer 主文档与不可信仓库 HTML 的隔离边界。
- **缓存键与 singleflight 键混入凭据指纹**：QEST 之前的遗留“缓存按 pathid:filepath 共享”已废弃；当前实现见 §6.3。
- **分页从前端本地切分演进为服务端长文本分页**：小文件仍可前端本地分页，大文件由服务端临时文件缓存按行返回 JSON；`raw=1`/`embed=1` 优先。
- **前端零构建单二进制**：所有模板/CSS/JS 嵌入二进制；`2026-08-30` 前端重构的阶段一（tokens.css + 公共片段 + 守卫测试）已落地，其余阶段见归档文档与 §12。
