# web-inertia-vue —— 服务后台 UI 脚手架（Inertia.js + Vue 3 + Vite + pf-ui）

给需要 CRUD 管理后台的 PlatFarm 第一方 / 业务服务使用的官方 **Inertia.js + Vue 3 + pf-ui** 前端脚手架，与 Go SDK `github.com/platfarmai/sdk/go/pfinertia` 及 `github.com/platfarmai/sdk/go/pform` 原生配对。

相比传统“手写 REST + 前端状态管理”，Inertia 让 Go 服务端直接向 Vue 页面传递强类型 Props、局部重载（Partial Reloads）、一次性 HttpOnly Flash 消息与 303 重定向，同时复用平台内置 `pf-ui` 设计系统，无需引入 Element Plus / AntDV 等重型组件库，产物仅约 40–80 KB。

## 快速接入步骤（推荐一键生成）

### 方式 A：`pctl new --full` 一条命令生成完整全栈骨架（推荐）

无需手动拷贝替换路径，直接生成包含 `pform` + `migrations/001_init.sql` + `pfinertia` + `Vue 3` + `pf-ui` + SQLite 内存库单测的全栈项目（支持 `--out` 直接生成到外部独立业务仓库）：

```bash
# 1. 生成到外部独立业务仓库（保持底座纯净，作为独立插件挂载）
./tools/pctl/pctl new svc-orders --full --out ../my-project/svc-orders

# 2. 或生成到底座 services/ 目录
./tools/pctl/pctl new svc-orders --full
```

### 方式 B：存量 Go 服务手动补齐管理台

1. 将本目录拷贝至 `services/<svc-id>/web/`，并将 `vite.config.js` 中的 `BASE` 与组件内请求前缀替换为你的服务挂载路径（例如 `/api/grants/console/`）：

```js
// vite.config.js
const BASE = "/api/hello/console/";
export default defineConfig({
  base: BASE,
  build: {
    outDir: "dist",
    emptyOutDir: true,
    manifest: true,
    rollupOptions: { input: "src/main.js" },
  },
  // ...
});
```

> **关键约定**：必须保留 `manifest: true`、`rollupOptions.input: 'src/main.js'` 以及与后端 `BasePath` 对齐的 `base: '/api/<svc>/console/'`，以便 `pfinertia` 自动读取 `.vite/manifest.json` 注入带哈希的静态资源并挂载 `/api/<svc>/console/assets/*`。

### 2. 在 `service.yaml` 声明管理台入口

```yaml
admin_ui:
  path: /console
  embed: true   # 在平台控制台壳里以同源 iframe 嵌入
  title: Hello 管理
```

### 3. Go 服务端配对 `pform` + `pfinertia`

在 `go.mod` 中声明平台第一方 SDK（`pctl new` / `pctl sync` 已自动同步 `./sdk/*`）：

```go
require (
	github.com/gin-gonic/gin v1.10.0
	github.com/platfarmai/sdk/go/pfauth v0.0.0
	github.com/platfarmai/sdk/go/pfinertia v0.0.0
	github.com/platfarmai/sdk/go/pform v0.0.0
)

replace (
	github.com/platfarmai/sdk/go/pfauth => ./sdk/pfauth
	github.com/platfarmai/sdk/go/pfinertia => ./sdk/pfinertia
	github.com/platfarmai/sdk/go/pform => ./sdk/pform
)
```

在 `main.go` 中组合 `pform` 与 `pfinertia`：

```go
//go:embed migrations/*.sql
var migrationsFS embed.FS

//go:embed all:web/dist
var distFS embed.FS

const pfUIHead = `<link rel="stylesheet" href="/platform/ui/v1/pf-ui.css">` +
	`<link rel="stylesheet" href="/platform/ui/v1/tw.css">` +
	`<script type="module" src="/platform/ui/v1/pf-ui.js"></script>`

type Item struct {
	ID        int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	Title     string    `gorm:"not null" json:"title"`
	CreatedAt time.Time `gorm:"autoCreateTime" json:"createdAt"`
}

func main() {
	ormDB, err := pform.Open(os.Getenv("HELLO_DATABASE_URL")) // 支持 postgres:// 与纯 Go sqlite (:memory:)
	if err != nil {
		log.Fatal(err)
	}
	if err := pform.MigrateSQL(ormDB, migrationsFS, "migrations"); err != nil {
		log.Fatal(err)
	}
	repo := pform.NewRepo[Item](ormDB)

	subFS, _ := fs.Sub(distFS, "web/dist")
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "svc-hello 管理台",
		BasePath:  "/api/hello/console",
		DistFS:    subFS,
		EntryName: "src/main.js",
		HeadHTML:  pfUIHead,
	})

	r := gin.New()
	r.Use(gin.Recovery(), inertia.Middleware())
	inertia.MountStatic(r)

	r.GET("/api/hello/console", func(c *gin.Context) {
		inertia.Render(c, "Console/Index", pfinertia.Props{
			"items": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				return repo.All(c.Request.Context())
			}),
		})
	})

	r.POST("/api/hello/console/items", func(c *gin.Context) {
		var in struct {
			Title string `json:"title"`
		}
		if err := c.ShouldBindJSON(&in); err != nil || in.Title == "" {
			inertia.SetValidationErrors(c, map[string]string{"title": "名称不能为空"})
			inertia.Redirect(c, "/api/hello/console")
			return
		}
		_ = repo.Create(c.Request.Context(), &Item{Title: in.Title})
		inertia.SetFlash(c, "success", "已保存")
		inertia.Redirect(c, "/api/hello/console") // 303 See Other
	})

	_ = r.Run(":8080")
}
```

### 4. Dockerfile 多阶段构建

```dockerfile
FROM node:22-alpine AS web
WORKDIR /web
COPY web/package.json ./
RUN npm install --no-audit --no-fund --registry=https://registry.npmmirror.com
COPY web/ ./
RUN npm run build

FROM golang:1.26.10-alpine AS build
WORKDIR /src
ENV GOPROXY="https://goproxy.cn|https://proxy.golang.org|direct"
ENV GOTOOLCHAIN=auto
COPY . .
COPY --from=web /web/dist ./web/dist
RUN go mod tidy && CGO_ENABLED=0 go build -o /out/server .
```

## 平台 UI 约定速查

- **只用 `pf-ui` 一套设计系统**：通过 `HeadHTML` 加载 `/platform/ui/v1/pf-ui.{css,js}` 与 `/platform/ui/v1/tw.css`，禁止打包 Element Plus / AntDV / Naive UI。
- **自定义元素**：`pf-*` 是原生 Web Components，已在 `vite.config.js` 配置 `isCustomElement: (tag) => tag.startsWith('pf-')`。
- **局部刷新**：列表过滤、Tab 切换优先使用 `router.reload({ only: ['items'] })` 配合后端 `pfinertia.LazyOnVisit(...)`，只查需要的表。
