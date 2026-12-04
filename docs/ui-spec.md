# Platfarm UI 规范（specs/028）

平台所有管理界面（首方 console、账号中心、管理壳，以及自愿接入的第三方插件 console）共用一套设计令牌与组件库 **pf-ui**。

## 1. 引入方式（唯一正确姿势）

```html
<link rel="stylesheet" href="/platform/ui/v1/pf-ui.css">
<link rel="stylesheet" href="/platform/ui/v1/tw.css">
<script type="module" src="/platform/ui/v1/pf-ui.js"></script>
```

- 经网关同源提供（公开路由，无需 token），所有 console、Inertia 页面（通过 `pfinertia.Config.HeadHTML`）与静态页统一引入。
- `tw.css` 为基于 `--pf-*` 令牌预编译的 Tailwind 工具类层（位于 `@layer`，用于排版布局，不会覆盖 `pf-ui.css` 组件样式）。
- **禁止**复制 pf-ui 文件进服务目录（会产生漂移）；禁止引外部 CDN 字体/图标/框架。
- Vue / Inertia SPA 同样引入上述三行，模板直接写 `<pf-button>` 等自定义元素；Vite 需配置 `isCustomElement: tag => tag.startsWith('pf-')`。

## 2. 设计令牌（取值铁律）

任何颜色、字号、圆角、阴影、间距**必须**取自令牌，禁止硬编码：

| 类别 | 令牌 |
|---|---|
| 色彩 | `--pf-accent / --pf-accent-fg / --pf-accent-weak / --pf-success / --pf-danger / --pf-warning / --pf-bg / --pf-surface / --pf-surface-2 / --pf-border / --pf-text / --pf-text-muted` |
| 字体 | `--pf-font`（系统无衬线栈）/ `--pf-font-mono`；字号 `--pf-fs-12/13/14/16/20` |
| 形状 | shadcn-zinc 中性风格：`--pf-radius`(8px) / `--pf-radius-lg`(12px)；阴影 `--pf-shadow-1/2` |
| 间距 | 4px 网格（所有 padding/margin 为 4 的倍数） |

主题：支持 **跟随系统 / 亮色 / 暗色** 三态循环并跨同源页面实时同步（`localStorage("pf-theme")` + `<html data-pf-theme="dark">`），顶栏可直接放置 `<pf-theme-toggle>` 组件。

## 3. 组件清单

**元素**（Web Components，浅 DOM，零依赖）：
`pf-button`（variant/size/loading）、`pf-badge`（tone）、`pf-alert`（tone/closable）、`pf-tabs`+`pf-tab`（active/hash 同步）、`pf-dialog`（.show/.close）、`pf-secret`（一次性凭据展示+复制）、`pf-pager`（total/limit/offset，`pf-change` 事件）、`pf-empty`、`pf-spinner`、`pf-topbar`、`pf-theme-toggle`。
**全局助手**：`pfToast(msg, tone)`、`pfConfirm(msg, {danger}) → Promise<boolean>`、`window.pfTheme.get()/set(mode)`。
**样式类**：`.pf-shell / .pf-side / .pf-nav / .pf-main / .pf-card / .pf-container / .pf-table / .pf-form / .pf-field / .pf-toolbar / .pf-muted / .pf-code / .pf-kv / .pf-dot / .pf-link / .pf-log`。

活样例（即视觉验收标准）：`/platform/ui/v1/demo.html`。

## 4. 升级策略

- 版本化目录：破坏性变更发 `/platform/ui/v2/`，各面按节奏迁移，v1 保留到全部迁完。
- 非破坏性修补直接改 v1（同源缓存 1h）。
- 组件契约（元素名/属性/事件）变更必须走 specs 提案。

## 5. 接入要求

- 新建 console（`pctl new` 起步或手写）：**必须**引 pf-ui，禁止自带全局样式表（组件内局部样式除外）。
- 第三方插件 console：文档引导、不强制（沙箱内自担风格一致性）。
- 文案 zh-CN、不用 emoji、可交互元素必须有 `:focus-visible` 可见焦点（pf-ui 自带）。
