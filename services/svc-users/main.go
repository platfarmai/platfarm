// svc-users — platform user management console (specs/011).
// Proxies the auth internal users API (service token + admin OBO) and passes
// through self change-password. Embedded Inertia + Vue 3 SPA under /api/users/console.
package main

import (
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfinertia"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

//go:embed all:web/dist
var distFS embed.FS

const (
	consolePrefix = "/api/users/console"
	pfUIHead      = `<link rel="stylesheet" href="/platform/ui/v1/pf-ui.css"><link rel="stylesheet" href="/platform/ui/v1/tw.css"><script type="module" src="/platform/ui/v1/pf-ui.js"></script>`
)

func main() {
	mustLoadPub()
	ac := newAuthClient()
	ormDB := openUsersDB()

	gin.SetMode(gin.ReleaseMode)
	r, _ := newRouter(ac, ormDB)

	log.Println("svc-users listening on :8080")
	log.Fatal(r.Run(":8080"))
}

func newRouter(ac *authClient, ormDB *gorm.DB) (*gin.Engine, *pfinertia.Engine) {
	subFS, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		panic(err)
	}
	inertia := pfinertia.New(pfinertia.Config{
		RootTitle: "PlatFarm Users",
		BasePath:  consolePrefix,
		DistFS:    subFS,
		EntryName: "src/main.js",
		HeadHTML:  pfUIHead,
	})

	var resetRepo *pform.Repo[ResetCode]
	if ormDB != nil {
		resetRepo = pform.NewRepo[ResetCode](ormDB)
	}

	r := gin.New()
	r.Use(gin.Recovery(), inertia.Middleware())

	r.GET("/healthz", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.GET("/readyz", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })

	mountConsole(r, inertia, ac)
	mountAccount(r)                 // 账号自助页面（specs/021）：公开静态页
	initReset(r, ac, resetRepo)     // 找回密码流（specs/018）：公开 forgot/reset + pf_svc_users 库
	initVerify(r, ac, resetRepo)    // 邮箱验证流（specs/021）

	// self change-password: any logged-in user; proxy straight to auth with the user's own token
	r.POST("/api/users/change-password", func(c *gin.Context) {
		rawTok := extractUserToken(c)
		if rawTok == "" {
			c.JSON(401, gin.H{"error": "missing bearer token"})
			return
		}
		body, _ := io.ReadAll(io.LimitReader(c.Request.Body, 8192))
		status, out, err := ac.callUser(http.MethodPost, "/auth/change-password", rawTok, body)
		if pfinertia.IsInertia(c) {
			respondInertiaMutation(c, inertia, status, out, err, "密码已修改", false)
			return
		}
		writeProxy(c, status, out, err)
	})

	// admin user management
	api := r.Group("/api/users", requireAdmin)
	api.GET("", proxyList(ac))
	api.POST("", proxyBody(ac, inertia, http.MethodPost, "用户已创建", true, func(c *gin.Context) string {
		return "/internal/auth/users"
	}))
	api.PATCH("/:id", proxyBody(ac, inertia, http.MethodPatch, "用户信息已更新", false, func(c *gin.Context) string {
		return "/internal/auth/users/" + url.PathEscape(c.Param("id"))
	}))
	api.POST("/:id/reset-password", proxyBody(ac, inertia, http.MethodPost, "密码已重置", true, func(c *gin.Context) string {
		return "/internal/auth/users/" + url.PathEscape(c.Param("id")) + "/reset-password"
	}))

	return r, inertia
}

func proxyList(ac *authClient) gin.HandlerFunc {
	return func(c *gin.Context) {
		path := "/internal/auth/users"
		if rq := c.Request.URL.RawQuery; rq != "" { // 透传 limit/offset/q（specs/014）
			path += "?" + rq
		}
		status, out, err := ac.call(http.MethodGet, path, c.GetString("userToken"), nil)
		writeProxy(c, status, out, err)
	}
}

func proxyBody(ac *authClient, inertia *pfinertia.Engine, method, okMsg string, captureCred bool, path func(*gin.Context) string) gin.HandlerFunc {
	return func(c *gin.Context) {
		body, _ := io.ReadAll(io.LimitReader(c.Request.Body, 8192))
		status, out, err := ac.call(method, path(c), c.GetString("userToken"), body)
		if pfinertia.IsInertia(c) {
			respondInertiaMutation(c, inertia, status, out, err, okMsg, captureCred)
			return
		}
		writeProxy(c, status, out, err)
	}
}

func respondInertiaMutation(c *gin.Context, inertia *pfinertia.Engine, status int, out []byte, err error, okMsg string, captureCred bool) {
	target := usersConsoleBackURL(c)
	if err != nil {
		inertia.SetFlash(c, "error", err.Error())
		inertia.Redirect(c, target)
		return
	}
	if status < 200 || status >= 300 {
		msg := extractJSONString(out, "error")
		if msg == "" {
			msg = "请求失败（HTTP " + strconv.Itoa(status) + "）"
		}
		inertia.SetFlash(c, "error", msg)
		inertia.Redirect(c, target)
		return
	}
	if captureCred {
		var cred map[string]any
		if json.Unmarshal(out, &cred) == nil && cred["password"] != nil {
			inertia.SetFlash(c, "newCred", cred)
		}
	}
	if okMsg != "" {
		inertia.SetFlash(c, "success", okMsg)
	}
	inertia.Redirect(c, target)
}

func usersConsoleBackURL(c *gin.Context) string {
	ref := strings.TrimSpace(c.GetHeader("Referer"))
	if idx := strings.Index(ref, consolePrefix); idx >= 0 {
		return ref[idx:]
	}
	return consolePrefix
}

func writeProxy(c *gin.Context, status int, out []byte, err error) {
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.Data(status, "application/json", out)
}

// ── Inertia Console ──────────────────────────────────────────

func mountConsole(r *gin.Engine, inertia *pfinertia.Engine, ac *authClient) {
	inertia.MountStatic(r)

	renderConsole := func(c *gin.Context) {
		claims, rawToken := consoleClaims(c)
		isAdmin := claims != nil && claims.Role == "admin"

		q := strings.TrimSpace(c.Query("q"))
		limit, err := strconv.Atoi(c.DefaultQuery("limit", "20"))
		if err != nil || limit <= 0 || limit > 200 {
			limit = 20
		}
		offset, err := strconv.Atoi(c.DefaultQuery("offset", "0"))
		if err != nil || offset < 0 {
			offset = 0
		}

		authProp := gin.H{
			"authenticated": claims != nil,
			"isAdmin":       isAdmin,
		}
		if claims != nil {
			authProp["userId"] = claims.UserId
			authProp["username"] = claims.Username
			authProp["role"] = claims.Role
			authProp["tenantId"] = claims.TenantId
		}

		var fetchedUsers []any
		var fetchedTotal int
		var loadedOnce bool
		loadUsers := func() {
			if loadedOnce {
				return
			}
			loadedOnce = true
			fetchedUsers = []any{}
			if !isAdmin || ac == nil || rawToken == "" {
				return
			}
			qs := url.Values{}
			qs.Set("limit", strconv.Itoa(limit))
			qs.Set("offset", strconv.Itoa(offset))
			if q != "" {
				qs.Set("q", q)
			}
			status, out, callErr := ac.call(http.MethodGet, "/internal/auth/users?"+qs.Encode(), rawToken, nil)
			if callErr != nil || status != http.StatusOK {
				return
			}
			var parsed struct {
				Items []any `json:"items"`
				Total int   `json:"total"`
			}
			if json.Unmarshal(out, &parsed) == nil && parsed.Items != nil {
				fetchedUsers = parsed.Items
				fetchedTotal = parsed.Total
			}
		}

		inertia.Render(c, "Console/Index", pfinertia.Props{
			"auth": authProp,
			"filters": gin.H{
				"q":      q,
				"limit":  limit,
				"offset": offset,
			},
			"users": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				loadUsers()
				return fetchedUsers, nil
			}),
			"total": pfinertia.LazyOnVisit(func(c *gin.Context) (any, error) {
				loadUsers()
				return fetchedTotal, nil
			}),
		})
	}

	r.GET(consolePrefix, renderConsole)
	r.GET(consolePrefix+"/", renderConsole)
}

// ── tiny JSON helpers ──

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
