# 历史归档：gitweb 前端重构设计（2026-08-30，已归档）

> **归档说明（2026-12-24）**：本文件记录 2026-08-30 的前端重构计划，原状态“已批准，进行中”已过时。当前实现以 [2026-06-15-gitweb-design.md](2026-06-15-gitweb-design.md)（最后核对 `main` @ `b426346`）为准；本文件只保留仍影响当前设计的约束与历史决策。

## 仍影响当前前端的约束（保留）

- **零构建、单二进制**：不引入 `package.json`、打包器、CDN、前端框架；模板/CSS/JS 通过 `//go:embed` 进入二进制。修改模板/CSS/JS 必须重新编译并重启（或运行测试）才能生效。
- **设计变量单一真源**：`web/static/css/tokens.css` 唯一定义颜色/圆角/阴影/字体 token；其余 CSS 只消费不定义；UI 基准字号 1rem = 14px；暗色只保留 `[data-theme="dark"]` 机制，删除毛玻璃/`backdrop-filter`/`--glass-*` 与按主题双写。
- **模板骨架**：`web/templates/partials/head.html` 统一 charset、`viewport-fit=cover`、`tokens.css`、`theme.js`；`controls.html` 供首页/登录页复用；`web.LoadTemplates()` 是唯一装配入口，模板名不得跨目录重名。
- **以 Go 测试守门替代前端构建测试**：`design_tokens_test.go` 守 token/字号/毛玻璃/暗色双写/变量定义，`assets_test.go` 守每页资源清单与静态资源可访问，`csp_test.go` 守 viewer CSP nonce，`template_render_test.go` 守模板片段与关键控件，`web/embed_test.go` 守模板名不冲突、片段可加载。

## 历史计划的落地情况（截至核对 commit）

- **阶段一（设计变量 + 模板骨架 + 守卫测试）**：已落地（`tokens.css`、`partials/head.html`、`partials/controls.html`、相关守门测试）。
- **阶段二（拆分 `viewer.html` 内联脚本到 `static/js/viewer/`）**：未落地；当前 viewer 仍为单个内联脚本（`web/templates/viewer.html`）。
- **阶段三（集中 i18n 字典）**：未落地；当前仍以 `data-en`/`data-zh` 与前端三元表达式为主。
- **阶段四（视觉重绘）**：未完整落地；当前样式仍以 `viewer.css`/`style.css` 实际内容为准。
- **阶段五（文件树固定侧栏开关）**：未落地；当前支持浮窗/左·右·底停靠/缩小浮岛三种形态。

## 历史决策记录

- 不在同一 `html/template` set 中做整页 base 继承：模板名取自文件名，跨目录重名会静默覆盖；只抽公共片段。
- 首页与 viewer 共用 `theme.js`/`lang` 本地存储键；错误页不强制加载 `toast.js`（`app.js` 在错误页无 toast 路径）。
- 早期阶段做过的手工验收（主题/语言切换、文件树拖拽/停靠、凭据弹窗、分页/目录）已并入现行 SDD §11 的验证清单；当前前端布局验收以现行 SDD 与代码为准。
