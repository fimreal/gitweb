# 质量门禁与验证说明

本文记录 gitweb 的本地/CI 质量检查、门禁失败处理、覆盖率现状与前端人工验收清单。
自动化入口是 `.github/workflows/ci.yml`（push 与 pull_request 触发）。

## 本地验证

在仓库根目录依次执行，结果应与 CI 一致：

```bash
go vet ./...
go build ./...
go test -race -count=1 ./...
go test -count=1 -cover ./...
```

只跑静态资源/模板/设计变量/前端布局契约测试：

```bash
go test -count=1 ./internal/server ./web -run 'Test(PageResourceManifest|LoginPageResourceManifest|EveryPageIncludesSharedHead|ViewerCSPHasNonceAndSelfScriptSrc|NoRawColorOutsideTokens|NoGlassmorphism|NoPerThemeDoubleWrite|NoAbsoluteFontSizes|EveryConsumedTokenIsDefined|ColorTokensHaveDarkValues|TemplateNamesDoNotCollide|LoadTemplatesFindsPartials|ViewerOrientationReflowContracts|ViewerContentsAndPaginationContracts|ViewerMergedOutlineModeContracts|ThemeContrastAndControlAffordances|ThemeReviewStateAffordances|DarkThemeSoftGraphiteTokens)$'
```

说明：`internal/upgrade` 的 `-race` 测试在本机约需 1 分钟，全量 `go test -race ./...` 约 1~2 分钟；CI 单 job 超时设为 20 分钟。

## CI 检查项

`.github/workflows/ci.yml` 在 push（所有分支）和 pull_request 上运行一个 `Go quality gate` job：

1. `go vet ./...`
2. `go build ./...`
3. `go test -race -count=1 ./...`（包含 `cmd/gitweb`、`internal/*`、`web` 与 `internal/server` 下的静态资源、CSP、模板渲染、设计变量、横竖屏布局、目录/分页契约测试）
4. 显式重跑静态资源/模板/设计变量/前端契约测试，确保这些检查在日志中单独可见

Go 版本使用 `go.mod` 声明（`go-version-file: go.mod`），与 `release.yml` 保持一致。

## 门禁失败处理

- 先在本地执行与失败步骤相同的命令复现，不要跳过或弱化断言。
- `go test -race` 报 DATA RACE 时按真实竞态修复（例如共享通道/字段的并发读写改为加锁或通过参数传递），不得用 `-race` 关闭或跳过测试绕过。
- 修复后重跑 `go vet ./...`、`go build ./...`、`go test -race -count=1 ./...` 全绿再提交。
- 平台侧需把该 workflow/job 配置为受保护分支的必需检查，才能让失败的 PR 无法合并；Gitea 与 GitHub 镜像若分别承载 PR 与 Actions，需要确认触发链路实际覆盖到 PR 事件。
- 紧急豁免必须在 PR 描述写明原因与后续补齐 issue，不在主分支长期保留失败或跳过状态。

## 覆盖率现状（2026-12-25，main d57c203 + 本 PR 新增测试）

`go test -cover ./...` 结果：

| 包 | 覆盖率 |
| --- | --- |
| `cmd/gitweb` | 41.0% |
| `internal/cache` | 73.7% |
| `internal/config` | 88.1% |
| `internal/provider` | 76.8% |
| `internal/registry` | 86.9% |
| `internal/render` | 96.9% |
| `internal/server` | 65.2% |
| `internal/upgrade` | 84.7% |
| `web` | 50.0% |

暂不设置覆盖率阈值：前端交互与内联模板脚本无法由 Go 语句覆盖率体现（改由静态契约测试 + 人工验收清单覆盖）；当前 `cmd/gitweb`、`web`、`internal/server` 基线偏低，硬阈值要么让无关 PR 失败，要么诱导写无意义断言。后续先观察趋势，待稳定后再按包设置只降不升的阈值。

## 回归测试覆盖

- **provider 状态码映射与 auth 头透传**：`internal/provider/qest275_test.go`（`TestMapStatusClassifiesUpstreamStatuses`、`TestFetchStreamStatusParity` 等）、`internal/provider/auth_contract_test.go`（`TestApplyAuthHeaderMatrix`、`TestMapStatusOKReturnsNilAndRedactsCredential`）。
- **server 错误分类**：`internal/server/errors_test.go`（`TestClassifyFetchErrorContract`、`TestTextPageErrorInfoKeepsTextCacheSemantics`）与 `internal/server/qest275_test.go` 的 HTTP 集成用例。
- **缓存键凭据隔离**：`internal/server/server_test.go`（`TestSiteFileCacheIsolatedByCredential`、`TestSiteFileCachePresetAuthFallback`、`TestSiteCacheInvalidatedAcrossCredentialRefAndRawKeys`）、`internal/server/pagination_test.go`（文本分页缓存的匿名/其他凭据 401）、`internal/provider/provider_test.go`（singleflight 凭据隔离与 `TestAuthFingerprint`）。
- **分页参数校验**：`internal/server/pagination_validation_test.go`（`TestPaginationValueContract`、`TestTextPaginationParameterValidationHTTP`）与 `internal/server/pagination_test.go`。
- **前端布局/目录/翻页静态契约**：`internal/server/viewer_orientation_test.go`（QEST-274 旋转/重排）、`internal/server/viewer_ui_contracts_test.go`（双 Tab、分页边界、320px 窄屏与安全区样式）。

## 浏览器人工验收清单

改动 `web/templates/viewer.html` 或 `web/static/css/viewer.css` 时，在本机启动 gitweb 并对桌面与移动视口逐项核对（移动端可用 DevTools 设备模拟 + 旋转按钮）：

1. **320px 窄屏**：文件列表浮窗/停靠不溢出屏幕，标题栏只留图标；阅读栏分页控件不换行溢出，上一页/下一页/页码输入均可点击。
2. **竖屏（≤768px 宽）**：双击文件名或标题栏进入底部停靠，列表可见且可点开文件；大纲只在面板中显示。
3. **横屏**：文件列表可停靠右侧/左侧；悬浮分页居中避让侧栏；大纲条目可跳转。
4. **横→竖旋转**：停靠列表自动切到底部且保留在视口内；无残留 `top/left/width/transform` 导致元素跑出屏幕。
5. **竖→横旋转**：停靠列表切回侧边或保持可用；`--reading-left/right/bottom` 让阅读栏同步让位。
6. **文件列表 / 大纲视图**：左右方向键、Home/End 切换并同步焦点、aria-selected 和面板可见性；无标题显示空态。
7. **分页位置**：仅多页显示；切到大纲时同一个分页节点迁入底栏，正文不留分页缓冲；返回文件或最小化时恢复悬浮，末行可滚出。
8. **文本分页**：多页文件上一页/下一页禁用边界正确；输入页码跳转与非法输入回退当前页；设置每页行数（1~5000）后重新分页并保持当前行附近位置。
9. **目录跳转跨页**：点击不在当前页的目录条目会自动翻到目标页并定位到对应行。
10. **安全区**：带刘海/底部指示条的设备上，停靠列表、阅读栏、大纲内容不被安全区遮挡。
11. **主题与焦点**：柔纸面 / 深石墨，auto/light/dark 切换和刷新无白闪；首页 URL 与搜索、登录栏聚焦仅一圈，切到提交按钮时胶囊不同时点亮。
