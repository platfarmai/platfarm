// svc-openapi — open-platform admin console (specs/010).
// Proxies the auth internal apps API (service token + admin OBO) and serves an
// Inertia.js + Vue 3 console under /api/openapi/console via sdk/go/pfinertia. Admin-only.
package main

import (
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfinertia"
)

//go:embed all:web/dist
var distFS embed.FS

const consolePrefix = "/api/openapi/console"

const pfUIHeadHTML = `<link rel="stylesheet" href="/platform/ui/v1/pf-ui.css">` + "\n  " +
	`<link rel="stylesheet" href="/platform/ui/v1/tw.css">` + "\n  " +
	`<script src="/platform/ui/v1/pf-ui.js" defer></script>`

func buildRouter(ac *authClient) *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())

	r.GET("/healthz", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	r.GET("/readyz", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

	mountConsole(r, ac)

	api := r.Group("/api/openapi", requireAdmin)
	api.GET("/scopes", func(c *gin.Context) { c.JSON(http.StatusOK, scopeCatalog()) })
	api.GET("/apps", proxyList(ac))
	api.POST("/apps", proxyBody(ac, http.MethodPost, func(c *gin.Context) string { return "/internal/auth/apps" }))
	api.PATCH("/apps/:key", proxyBody(ac, http.MethodPatch, func(c *gin.Context) string {
		return "/internal/auth/apps/" + c.Param("key")
	}))
	api.POST("/apps/:key/rotate", proxyBody(ac, http.MethodPost, func(c *gin.Context) string {
		return "/internal/auth/apps/" + c.Param("key") + "/rotate"
	}))
	api.GET("/usage", handleUsage) // 用量视图（specs/013）

	return r
}

func main() {
	mustLoadPub()
	ac := newAuthClient()

	gin.SetMode(gin.ReleaseMode)
	r := buildRouter(ac)

	log.Println("svc-openapi listening on :8080")
	log.Fatal(r.Run(":8080"))
}

func proxyList(ac *authClient) gin.HandlerFunc {
	return func(c *gin.Context) {
		status, out, err := ac.call(http.MethodGet, "/internal/auth/apps", c.GetString("userToken"), nil)
		writeProxy(c, status, out, err)
	}
}

func proxyBody(ac *authClient, method string, path func(*gin.Context) string) gin.HandlerFunc {
	return func(c *gin.Context) {
		body, _ := io.ReadAll(io.LimitReader(c.Request.Body, 8192))
		status, out, err := ac.call(method, path(c), c.GetString("userToken"), body)
		writeProxy(c, status, out, err)
	}
}

func writeProxy(c *gin.Context, status int, out []byte, err error) {
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.Data(status, "application/json", out)
}

// scopeEntry 一个可授权给 app 的 scope：来自哪个服务、放行哪些开放路由。
type scopeEntry struct {
	Service string   `json:"service"`
	Name    string   `json:"name"`
	Desc    string   `json:"desc"`
	Routes  []string `json:"routes"`
}

// scopeCatalog 可授权的 scope 目录。pctl sync 把所有启用服务清单里
// 被 open_api 路由引用的 scope 汇总成 JSON，经 PF_SCOPE_CATALOG 注入：
// 服务上下线、增删开放路由后重新 sync 即可，不用改本服务。
func scopeCatalog() []scopeEntry {
	return parseScopeCatalog(os.Getenv("PF_SCOPE_CATALOG"))
}

func parseScopeCatalog(raw string) []scopeEntry {
	out := []scopeEntry{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		log.Printf("PF_SCOPE_CATALOG 不是合法 JSON，scope 目录为空: %v", err)
		return []scopeEntry{}
	}
	for i := range out {
		if out[i].Routes == nil {
			out[i].Routes = []string{}
		}
	}
	return out
}

// ── Inertia.js Console ───────────────────────────────────────

func mountConsole(r *gin.Engine, ac *authClient) {
	sub, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}

	engine := pfinertia.New(pfinertia.Config{
		RootTitle: "PlatFarm Open API",
		BasePath:  consolePrefix,
		DistFS:    sub,
		EntryName: "index.html",
		HeadHTML:  pfUIHeadHTML,
	})
	engine.MountStatic(r)

	renderConsole := func(c *gin.Context) {
		rawTok, claims, authErr := extractAdmin(c)
		window := c.DefaultQuery("window", "24h")

		var authProp any
		if authErr == nil && claims != nil {
			authProp = gin.H{
				"userId":   claims.UserId,
				"username": claims.Username,
				"role":     claims.Role,
			}
		}

		engine.Render(c, "Console", pfinertia.Props{
			"auth":   authProp,
			"scopes": scopeCatalog(),
			"apps": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				if authErr != nil || ac == nil {
					return []any{}, nil
				}
				status, out, callErr := ac.call(http.MethodGet, "/internal/auth/apps", rawTok, nil)
				if callErr != nil || status < 200 || status >= 300 {
					return []any{}, nil
				}
				var apps []any
				if err := json.Unmarshal(out, &apps); err != nil || apps == nil {
					return []any{}, nil
				}
				return apps, nil
			}),
			"usage": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				_, payload := queryUsage(window)
				return payload, nil
			}),
			"quota": pfinertia.LazyOnVisit(func(ctx *gin.Context) (any, error) {
				return gin.H{
					"defaultRatePerMin": 60,
					"window":            window,
					"lokiEnabled":       lokiURL() != "",
				}, nil
			}),
		})
	}

	consoleMW := engine.Middleware()
	r.GET(consolePrefix, requireAdmin, consoleMW, renderConsole)
	r.GET(consolePrefix+"/", requireAdmin, consoleMW, renderConsole)
	r.NoRoute(func(c *gin.Context) {
		if (c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead) &&
			strings.HasPrefix(c.Request.URL.Path, consolePrefix+"/") &&
			!strings.HasPrefix(c.Request.URL.Path, consolePrefix+"/assets/") {
			requireAdmin(c)
			if c.IsAborted() {
				return
			}
			consoleMW(c)
			if !c.IsAborted() {
				renderConsole(c)
			}
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
	})
}

// ── tiny JSON helpers (avoid a struct just to read one field) ──

func extractJSONString(raw []byte, key string) string {
	s := string(raw)
	needle := `"` + key + `":"`
	i := strings.Index(s, needle)
	if i < 0 {
		return ""
	}
	rest := s[i+len(needle):]
	j := strings.IndexByte(rest, '"')
	if j < 0 {
		return ""
	}
	return rest[:j]
}

func errFromBody(raw []byte) error {
	if e := extractJSONString(raw, "error"); e != "" {
		return errors.New(e)
	}
	return errors.New("service-token request failed")
}
