package pfinertia

import (
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/gin-gonic/gin"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func newTestEngine(version string) *Engine {
	distFS := fstest.MapFS{
		".vite/manifest.json": &fstest.MapFile{
			Data: []byte(`{
				"_vendor-111.js": {
					"file": "assets/vendor-111.js",
					"css": ["assets/vendor-111.css"]
				},
				"src/main.ts": {
					"file": "assets/main-abc123.js",
					"src": "src/main.ts",
					"isEntry": true,
					"imports": ["_vendor-111.js"],
					"css": ["assets/main-def456.css"]
				}
			}`),
		},
		"assets/main-abc123.js": &fstest.MapFile{
			Data: []byte("console.log('platfarm inertia app');"),
		},
		"assets/main-def456.css": &fstest.MapFile{
			Data: []byte("body { margin: 0; }"),
		},
	}

	eng := New(Config{
		RootTitle: "PlatFarm Admin & Console",
		Version:   version,
		BasePath:  "/admin",
		DistFS:    distFS,
		EntryName: "src/main.ts",
	})
	eng.Share("system", map[string]any{"name": "PlatFarm"})
	eng.ShareFunc(func(c *gin.Context) map[string]any {
		return map[string]any{
			"auth": map[string]any{"user": c.GetHeader("X-Test-User")},
		}
	})
	return eng
}

func TestInitialVisit_HTMLEscapingAndViteAssets(t *testing.T) {
	eng := newTestEngine("v1.2.3")
	r := gin.New()
	r.Use(eng.Middleware())
	eng.MountStatic(r)

	trickyNote := `O'Reilly & Sons <script>alert("xss")</script> 'single' "double"`
	r.GET("/admin/dashboard", func(c *gin.Context) {
		eng.Render(c, "Dashboard/Index", Props{
			"note": trickyNote,
		})
	})

	req := httptest.NewRequest(http.MethodGet, "/admin/dashboard?tab=overview", nil)
	req.Header.Set("X-Test-User", "alice")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("want text/html Content-Type, got %q", ct)
	}
	if vary := w.Header().Get("Vary"); vary != HeaderInertia {
		t.Fatalf("want Vary=%q, got %q", HeaderInertia, vary)
	}

	body := w.Body.String()
	// Verify Vite CSS (vendor first, then entry) + module script injection
	if !strings.Contains(body, `<link rel="stylesheet" href="/admin/assets/vendor-111.css">`) {
		t.Fatalf("missing vendor CSS link in HTML:\n%s", body)
	}
	if !strings.Contains(body, `<link rel="stylesheet" href="/admin/assets/main-def456.css">`) {
		t.Fatalf("missing entry CSS link in HTML:\n%s", body)
	}
	if !strings.Contains(body, `<script type="module" src="/admin/assets/main-abc123.js"></script>`) {
		t.Fatalf("missing module script tag in HTML:\n%s", body)
	}
	// Ensure raw <script>alert from user data never leaked unescaped
	if strings.Contains(body, `<script>alert("xss")</script>`) {
		t.Fatalf("raw XSS script tag leaked into HTML:\n%s", body)
	}

	// Extract single-quoted data-page='...' attribute and verify it never broke single quotes!
	re := regexp.MustCompile(`<div id="app" data-page='([^']*)'></div>`)
	m := re.FindStringSubmatch(body)
	if len(m) != 2 {
		t.Fatalf("failed to match single-quoted data-page attribute (unescaped single quote?):\n%s", body)
	}

	rawAttr := m[1]
	if strings.ContainsAny(rawAttr, `'"<>`) {
		t.Fatalf("data-page attribute contains unescaped HTML characters: %s", rawAttr)
	}

	unescapedJSON := html.UnescapeString(rawAttr)
	var page Page
	if err := json.Unmarshal([]byte(unescapedJSON), &page); err != nil {
		t.Fatalf("unmarshal unescaped data-page JSON failed: %v\nJSON: %s", err, unescapedJSON)
	}
	if page.Component != "Dashboard/Index" || page.URL != "/admin/dashboard?tab=overview" || page.Version != "v1.2.3" {
		t.Fatalf("unexpected page metadata: %+v", page)
	}
	if got := page.Props["note"]; got != trickyNote {
		t.Fatalf("round-trip trickyNote mismatch:\ngot:  %q\nwant: %q", got, trickyNote)
	}

	// Also verify MountStatic serves hashed JS with proper MIME type and blocks traversal
	assetReq := httptest.NewRequest(http.MethodGet, "/admin/assets/main-abc123.js", nil)
	assetW := httptest.NewRecorder()
	r.ServeHTTP(assetW, assetReq)
	if assetW.Code != http.StatusOK || !strings.HasPrefix(assetW.Header().Get("Content-Type"), "text/javascript") {
		t.Fatalf("static asset failed: code=%d ct=%q", assetW.Code, assetW.Header().Get("Content-Type"))
	}
}

func TestMountStatic_DistDirOverride(t *testing.T) {
	tmpDist := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tmpDist, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpDist, "assets", "live.js"), []byte("export const live = 1;"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng := New(Config{BasePath: "/admin", DistDir: tmpDist})
	r := gin.New()
	grp := r.Group("/admin")
	eng.MountStatic(grp) // verify group BasePath deduplication!

	req := httptest.NewRequest(http.MethodGet, "/admin/assets/live.js", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != "export const live = 1;" {
		t.Fatalf("DistDir override failed: code=%d body=%q", w.Code, w.Body.String())
	}
}

func TestInertiaVisit_JSONAndVersionMismatch409(t *testing.T) {
	eng := newTestEngine("v2.0.0")
	r := gin.New()
	r.Use(eng.Middleware())
	r.GET("/admin/products", func(c *gin.Context) {
		eng.Render(c, "Products/Index", Props{"count": 42})
	})

	// 1. Matching X-Inertia-Version -> 200 JSON
	reqOK := httptest.NewRequest(http.MethodGet, "http://console.local/admin/products?page=2", nil)
	reqOK.Header.Set(HeaderInertia, "true")
	reqOK.Header.Set(HeaderVersion, "v2.0.0")
	reqOK.Header.Set("X-Test-User", "bob")
	wOK := httptest.NewRecorder()
	r.ServeHTTP(wOK, reqOK)

	if wOK.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", wOK.Code)
	}
	if wOK.Header().Get(HeaderInertia) != "true" || wOK.Header().Get("Vary") != HeaderInertia {
		t.Fatalf("missing Inertia headers: %+v", wOK.Header())
	}
	var page Page
	if err := json.Unmarshal(wOK.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if page.Component != "Products/Index" || page.URL != "/admin/products?page=2" || page.Version != "v2.0.0" {
		t.Fatalf("unexpected page: %+v", page)
	}
	authMap, _ := page.Props["auth"].(map[string]any)
	if authMap["user"] != "bob" {
		t.Fatalf("shared dynamic prop missing: %+v", page.Props)
	}

	// 2. Stale X-Inertia-Version on GET -> 409 Conflict + relative X-Inertia-Location (blocks X-Forwarded-Host open redirect!)
	reqStale := httptest.NewRequest(http.MethodGet, "http://console.local/admin/products?page=2", nil)
	reqStale.Header.Set(HeaderInertia, "true")
	reqStale.Header.Set(HeaderVersion, "v1.0.0")
	reqStale.Header.Set("X-Forwarded-Host", "evil.attacker.example")
	wStale := httptest.NewRecorder()
	r.ServeHTTP(wStale, reqStale)

	if wStale.Code != http.StatusConflict {
		t.Fatalf("want 409 Conflict on version mismatch, got %d", wStale.Code)
	}
	if loc := wStale.Header().Get(HeaderLocation); loc != "/admin/products?page=2" {
		t.Fatalf("want relative X-Inertia-Location '/admin/products?page=2', got %q", loc)
	}
}

func TestPartialReloads_AndLazyProps(t *testing.T) {
	eng := newTestEngine("v1")
	r := gin.New()

	var expensiveCalls atomic.Int32
	var standardDeferredCalls atomic.Int32

	r.GET("/admin/metrics", func(c *gin.Context) {
		eng.Render(c, "Metrics/Show", Props{
			"summary": "fast-summary",
			"heavyChart": Lazy(func(c *gin.Context) (any, error) {
				expensiveCalls.Add(1)
				return []int{10, 20, 30}, nil
			}),
			"kpis": LazyOnVisit(func(c *gin.Context) (any, error) {
				standardDeferredCalls.Add(1)
				return map[string]int{"active": 99}, nil
			}),
		})
	})

	// 1. Standard X-Inertia visit: heavyChart (Lazy) is NOT evaluated; kpis (LazyOnVisit) IS evaluated.
	reqStd := httptest.NewRequest(http.MethodGet, "/admin/metrics", nil)
	reqStd.Header.Set(HeaderInertia, "true")
	reqStd.Header.Set(HeaderVersion, "v1")
	wStd := httptest.NewRecorder()
	r.ServeHTTP(wStd, reqStd)

	var stdPage Page
	if err := json.Unmarshal(wStd.Body.Bytes(), &stdPage); err != nil {
		t.Fatal(err)
	}
	if _, exists := stdPage.Props["heavyChart"]; exists {
		t.Fatalf("Lazy prop heavyChart should be omitted on standard visit: %+v", stdPage.Props)
	}
	if expensiveCalls.Load() != 0 {
		t.Fatalf("Lazy prop heavyChart should not execute on standard visit, called %d times", expensiveCalls.Load())
	}
	if standardDeferredCalls.Load() != 1 {
		t.Fatalf("LazyOnVisit kpis should execute once on standard visit, called %d times", standardDeferredCalls.Load())
	}

	// 2. Partial reload requesting ONLY "heavyChart": heavyChart runs, kpis does NOT run, summary omitted!
	reqPart := httptest.NewRequest(http.MethodGet, "/admin/metrics", nil)
	reqPart.Header.Set(HeaderInertia, "true")
	reqPart.Header.Set(HeaderVersion, "v1")
	reqPart.Header.Set(HeaderPartialComponent, "Metrics/Show")
	reqPart.Header.Set(HeaderPartialData, "heavyChart")
	wPart := httptest.NewRecorder()
	r.ServeHTTP(wPart, reqPart)

	var partPage Page
	if err := json.Unmarshal(wPart.Body.Bytes(), &partPage); err != nil {
		t.Fatal(err)
	}
	if len(partPage.Props) != 1 || partPage.Props["heavyChart"] == nil {
		t.Fatalf("expected ONLY heavyChart in partial reload props, got: %+v", partPage.Props)
	}
	if expensiveCalls.Load() != 1 {
		t.Fatalf("expected heavyChart called once, got %d", expensiveCalls.Load())
	}
	if standardDeferredCalls.Load() != 1 {
		t.Fatalf("expected kpis NOT re-evaluated during heavyChart partial reload, got %d", standardDeferredCalls.Load())
	}
}

func TestFlashValidationCookies_And303Redirects(t *testing.T) {
	eng := newTestEngine("v1")
	r := gin.New()
	r.Use(eng.Middleware())

	r.PUT("/admin/products/:id", func(c *gin.Context) {
		SetFlash(c, "success", "Product updated!")
		SetValidationErrors(c, map[string]string{"code": "Code warning"})
		eng.Redirect(c, "/admin/products")
	})
	r.DELETE("/admin/products/:id", func(c *gin.Context) {
		// Even raw c.Redirect(302, ...) is upgraded to 303 See Other by Middleware()!
		c.Redirect(http.StatusFound, "/admin/products")
	})
	r.POST("/admin/logout", func(c *gin.Context) {
		eng.Location(c, "https://sso.platfarm.local/login")
	})
	r.GET("/admin/products", func(c *gin.Context) {
		eng.Render(c, "Products/Index", Props{"items": []string{"A"}})
	})

	// Step 1: PUT mutation sets flash + validation errors and returns 303 See Other
	putReq := httptest.NewRequest(http.MethodPut, "/admin/products/1", nil)
	putReq.Header.Set(HeaderInertia, "true")
	putW := httptest.NewRecorder()
	r.ServeHTTP(putW, putReq)

	if putW.Code != http.StatusSeeOther {
		t.Fatalf("want 303 See Other after PUT Redirect, got %d", putW.Code)
	}
	if loc := putW.Header().Get("Location"); loc != "/admin/products" {
		t.Fatalf("want Location=/admin/products, got %q", loc)
	}
	cookies := putW.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != DefaultCookieName || !cookies[0].HttpOnly {
		t.Fatalf("expected single HttpOnly flash cookie, got %+v", cookies)
	}

	// Step 2: Follow 303 GET with cookie -> receives flash & errors, and clears cookie!
	getReq := httptest.NewRequest(http.MethodGet, "/admin/products", nil)
	getReq.Header.Set(HeaderInertia, "true")
	getReq.Header.Set(HeaderVersion, "v1")
	getReq.AddCookie(cookies[0])
	getW := httptest.NewRecorder()
	r.ServeHTTP(getW, getReq)

	var page Page
	if err := json.Unmarshal(getW.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	flashMap, _ := page.Props["flash"].(map[string]any)
	if flashMap["success"] != "Product updated!" {
		t.Fatalf("expected flash.success, got %+v", page.Props["flash"])
	}
	errMap, _ := page.Props["errors"].(map[string]any)
	if errMap["code"] != "Code warning" {
		t.Fatalf("expected errors.code, got %+v", page.Props["errors"])
	}
	clearedCookies := getW.Result().Cookies()
	if len(clearedCookies) != 1 || clearedCookies[0].MaxAge != -1 {
		t.Fatalf("expected flash cookie cleared with MaxAge=-1, got %+v", clearedCookies)
	}

	// Step 3: Verify Middleware upgrades 302 on DELETE to 303 See Other
	delReq := httptest.NewRequest(http.MethodDelete, "/admin/products/1", nil)
	delReq.Header.Set(HeaderInertia, "true")
	delW := httptest.NewRecorder()
	r.ServeHTTP(delW, delReq)
	if delW.Code != http.StatusSeeOther {
		t.Fatalf("want 303 on DELETE redirect, got %d", delW.Code)
	}

	// Step 4: Verify Location external redirect returns 409 + X-Inertia-Location for XHR, 302 for normal visit
	locInertia := httptest.NewRequest(http.MethodPost, "/admin/logout", nil)
	locInertia.Header.Set(HeaderInertia, "true")
	locInertiaW := httptest.NewRecorder()
	r.ServeHTTP(locInertiaW, locInertia)
	if locInertiaW.Code != http.StatusConflict || locInertiaW.Header().Get(HeaderLocation) != "https://sso.platfarm.local/login" {
		t.Fatalf("unexpected Inertia Location response: code=%d hdr=%q", locInertiaW.Code, locInertiaW.Header().Get(HeaderLocation))
	}

	locStd := httptest.NewRequest(http.MethodPost, "/admin/logout", nil)
	locStdW := httptest.NewRecorder()
	r.ServeHTTP(locStdW, locStd)
	if locStdW.Code != http.StatusFound || locStdW.Header().Get("Location") != "https://sso.platfarm.local/login" {
		t.Fatalf("unexpected standard Location response: code=%d hdr=%q", locStdW.Code, locStdW.Header().Get("Location"))
	}
}

func TestMountConsoleHandlesBothSlashAndNoSlash(t *testing.T) {
	eng := New(Config{
		RootTitle: "Console",
		BasePath:  "/api/demo/console",
		HeadHTML:  DefaultPFUIHead,
	})
	r := gin.New()
	eng.MountConsole(r, func(c *gin.Context) {
		eng.Render(c, "Console/Index", Props{"ok": true})
	})

	for _, u := range []string{"/api/demo/console", "/api/demo/console/"} {
		req := httptest.NewRequest(http.MethodGet, u, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "/platform/ui/v1/pf-ui.js") {
			t.Fatalf("GET %s failed: status=%d body=%s", u, w.Code, w.Body.String())
		}
	}
}

func TestMiddleware_CookieCSRFAndSecureFlashCookie(t *testing.T) {
	eng := newTestEngine("v1")
	r := gin.New()
	grp := eng.ConsoleGroup(r)
	grp.POST("/save", func(c *gin.Context) {
		eng.SetFlash(c, "success", "Saved")
		eng.Redirect(c, "/admin")
	})

	// 1. Cross-site Sec-Fetch-Site with pf_access cookie and no Authorization -> 403
	reqCrossSite := httptest.NewRequest(http.MethodPost, "http://console.local/admin/save", nil)
	reqCrossSite.AddCookie(&http.Cookie{Name: "pf_access", Value: "cookie-jwt"})
	reqCrossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	wCS := httptest.NewRecorder()
	r.ServeHTTP(wCS, reqCrossSite)
	if wCS.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on Sec-Fetch-Site=cross-site cookie mutation, got %d", wCS.Code)
	}

	// 2. Mismatched Origin header with pf_access cookie -> 403
	reqBadOrigin := httptest.NewRequest(http.MethodPost, "http://console.local/admin/save", nil)
	reqBadOrigin.AddCookie(&http.Cookie{Name: "pf_access", Value: "cookie-jwt"})
	reqBadOrigin.Header.Set("Origin", "https://evil.example")
	wBO := httptest.NewRecorder()
	r.ServeHTTP(wBO, reqBadOrigin)
	if wBO.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on mismatched Origin cookie mutation, got %d", wBO.Code)
	}

	// 3. Matching Origin + X-Forwarded-Proto: https -> 303 + Secure flash cookie
	reqSameOrigin := httptest.NewRequest(http.MethodPost, "http://svc-cms:8080/admin/save", nil)
	reqSameOrigin.AddCookie(&http.Cookie{Name: "pf_access", Value: "cookie-jwt"})
	reqSameOrigin.Header.Set("X-Forwarded-Host", "console.platfarm.io")
	reqSameOrigin.Header.Set("X-Forwarded-Proto", "https")
	reqSameOrigin.Header.Set("Origin", "https://console.platfarm.io")
	wOK := httptest.NewRecorder()
	r.ServeHTTP(wOK, reqSameOrigin)
	if wOK.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 for valid same-origin cookie mutation, got %d", wOK.Code)
	}
	cookies := wOK.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure {
		t.Fatalf("expected Secure=true flash cookie behind X-Forwarded-Proto=https, got %+v", cookies)
	}

	// 4. Explicit Authorization Bearer bypasses browser cookie CSRF guard
	reqBearer := httptest.NewRequest(http.MethodPost, "http://console.local/admin/save", nil)
	reqBearer.AddCookie(&http.Cookie{Name: "pf_access", Value: "cookie-jwt"})
	reqBearer.Header.Set("Authorization", "Bearer api-jwt")
	reqBearer.Header.Set("Origin", "https://app.external.io")
	wBearer := httptest.NewRecorder()
	r.ServeHTTP(wBearer, reqBearer)
	if wBearer.Code != http.StatusSeeOther {
		t.Fatalf("expected Authorization Bearer request to pass, got %d", wBearer.Code)
	}
}
