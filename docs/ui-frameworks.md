# 服务 UI 用 Vue / React 的约定

结论：完全可行且已全面落地。第一方 Go 服务管理后台首选 **Inertia.js + Vue 3 + Vite + `pf-ui`**（服务端配对 `sdk/go/pfinertia` 与 `sdk/go/pform`，`svc-ai`、`svc-grants`、`svc-jobs`、`svc-notify`、`svc-openapi`、`svc-users`、`svc-gitpulse` 均已迁移）。平台只认 HTTP + 同源 Cookie + `service.yaml`，前端框架是服务容器内部的实现细节。本文约定"用的时候守住哪几条线"。

## 硬约束（框架无关，违反即打回）

1. **同源分发**。构建产物由服务自己的容器、在自己的挂载路径下提供（如 `/api/users/console/`）。SSO 依赖 `pf_access` Cookie 同源自动携带、Kong 补 Bearer，前端代码永远不碰 token。禁止把前端单独部署到别的域/端口——那会立刻引入 CORS 和 token 管理。
2. **构建期编译，运行期纯静态**。多阶段 Dockerfile：node 阶段 `vite build`，产物 COPY 进最终镜像，容器内不留 Node 运行时。不做 SSR（后台无 SEO 需求，SSR 只换来常驻 Node 进程和故障面）。
3. **设计系统只有一份**。页面 `<link>` 平台分发的 `/platform/ui/v1/pf-ui.css + tw.css + pf-ui.js`，不把 pf-ui 打进 bundle（会双份加载、版本漂移）。组件内部样式用 `var(--pf-*)` 或 tw 工具类。主题免费：pf-ui.js 管 `<html data-pf-theme>`，CSS 变量天然穿透框架组件树。
4. **路由用 hash**（`createWebHashHistory` / `HashRouter`）。browser history 需要服务端 SPA fallback 和网关配合，后台场景不值得。

## 反模式（首方服务禁止）

- 引入第二套组件库（Element / AntD / MUI 等）——会带来第二套设计令牌。
- SSR、CDN 依赖、独立前端域名。
- React 18 及以下：pf-* 自定义元素的 CustomEvent（如 `pf-change`）要手写 ref + addEventListener，成本高。要用 React 必须 ≥19（原生支持 custom elements）。

## 框架与官方模板适配

- **Inertia.js + Vue 3（Go 服务 CRUD 后台首推）**：直接拷贝 [`templates/web-inertia-vue/`](../templates/web-inertia-vue/README.md) 至 `services/<id>/web/`，服务端使用 `sdk/go/pfinertia` 直接渲染 Vue 组件 Props、局部重载（Partial Reload）与一次性 HttpOnly Flash，免去手写冗余 REST 状态同步代码。
- **Vue 3 纯 SPA（备选）**：参考 [`templates/web-vue/`](../templates/web-vue/README.md)，已预置 `isCustomElement: tag => tag.startsWith("pf-")`、挂载子路径 `base` 与 `credentials: "same-origin"` 请求封装。
- **React ≥19**：custom elements 属性/事件原生可用；建议为 `pf-change` 类事件封一个几行的 hook。

## 已评估：fast-crud（2026-10，v1.29.0，结论=暂不引入）

CRUD 框架 [fast-crud](https://github.com/fast-crud/fast-crud) 结构上必须四选一 UI 适配器（ui-element / ui-antdv / ui-antdv4 / ui-naive），分别绑死 Element Plus / AntDV / Naive UI；无 headless 模式，主题透传底层库、不吃 pf 令牌——引入即违反"第二套组件库"反模式。自写 pf-ui 适配器需实现 `UiInterface` 约 55 个组件绑定（Element 参考实现 1100+ 行），且 pf-ui 缺 datePicker/cascader/upload 等组件，成本多周级，不值。

例外通道：将来出现重表单或复杂多媒体大后台，可在**单个服务内封闭**引入第三方组件库（如存量移植的 `svc-vision` 视频监控服务在内部封闭使用了 Element Plus + ECharts），并在该服务内自担样式边界；禁止扩散到其他首方通用服务。

## 什么时候不用框架

1–2 屏的页面（账号中心、svc-demo 后台这类）用 vanilla + pf-ui 组件：没有构建链、改完即生效。经验阈值：有列表 + 表单 + 多视图状态流转的 CRUD 后台才值得上 Vue；一屏静态内容上框架是负资产。

## 已落地的脚手架与开发体验

- **双前端模板已就绪**：[`templates/web-inertia-vue/`](../templates/web-inertia-vue/README.md)（Inertia + Vue 3 全栈模板）与 [`templates/web-vue/`](../templates/web-vue/README.md)（纯 Vue 3 SPA 模板）均已内置 `pf-ui` 引入与 Vite 配置。
- **本地开发热更新代理**：模板 `vite.config.js` 已预配 `server.proxy` 将 `/api`、`/auth`、`/platform` 转发至 `http://localhost:18000`，本地登录一次网关即可直接享受 Vite HMR 热更新，无需反复重打容器镜像。
- **第三方插件政策不变**：不强制 `pf-ui`，但文档引导可直接同源引用 `/platform/ui/v1/*`；其 UI 同样必须从插件自身容器、自身挂载路径下发。
