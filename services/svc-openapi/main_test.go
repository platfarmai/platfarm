package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/platfarmai/sdk/go/pfinertia"
)

func setupTestAuth(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	pubFile := filepath.Join(t.TempDir(), "jwt.pub")
	if err := os.WriteFile(pubFile, pubPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JWT_PUBLIC_KEY_FILE", pubFile)
	mustLoadPub()
	return priv
}

func signToken(t *testing.T, priv *rsa.PrivateKey, role string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":       "pf-auth",
		"tokenType": "access",
		"userId":    1,
		"username":  "admin",
		"role":      role,
		"exp":       time.Now().Add(time.Hour).Unix(),
	})
	s, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestOpenAPIConsoleInertiaAndREST(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv := setupTestAuth(t)
	adminToken := signToken(t, priv, "admin")

	mockAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/service-token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accessToken":"svc-tok"}`))
		case "/internal/auth/apps":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"appKey":"partner-a","name":"Partner A","scopes":["data.orders.read"],"ratePerMin":120,"status":1}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockAuth.Close()

	t.Setenv("AUTH_URL", mockAuth.URL)
	t.Setenv("OPENAPI_CLIENT_ID", "svc-openapi")
	t.Setenv("OPENAPI_CLIENT_SECRET", "secret")

	r := buildRouter(newAuthClient())

	// 页面现在携带服务端数据，HTML 与局部刷新都必须执行管理员鉴权。
	for _, path := range []string{"/api/openapi/console", "/api/openapi/console/", "/api/openapi/console/nested"} {
		for _, tc := range []struct {
			token string
			want  int
		}{
			{"", http.StatusUnauthorized},
			{signToken(t, priv, "user"), http.StatusForbidden},
		} {
			denied := httptest.NewRequest(http.MethodGet, path, nil)
			denied.Header.Set(pfinertia.HeaderInertia, "true")
			if tc.token != "" {
				denied.Header.Set("Authorization", "Bearer "+tc.token)
			}
			out := httptest.NewRecorder()
			r.ServeHTTP(out, denied)
			if out.Code != tc.want {
				t.Fatalf("console access %s: got %d, want %d", path, out.Code, tc.want)
			}
		}
	}

	// 1. Initial HTML shell on /api/openapi/console
	req := httptest.NewRequest(http.MethodGet, "/api/openapi/console", nil)
	req.Header.Set("Authorization", "Bearer "+adminToken)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/openapi/console status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `data-page=`) || !strings.Contains(body, `partner-a`) {
		t.Fatalf("expected Inertia HTML with hydrated partner-a app prop, got:\n%s", body)
	}
	if !strings.Contains(body, `/api/openapi/console/assets/`) {
		t.Fatalf("expected Vite manifest asset script tag in HTML, got:\n%s", body)
	}

	// 2. X-Inertia JSON visit + partial reload
	ireq := httptest.NewRequest(http.MethodGet, "/api/openapi/console?window=1h", nil)
	ireq.Header.Set("Authorization", "Bearer "+adminToken)
	ireq.Header.Set(pfinertia.HeaderInertia, "true")
	ireq.Header.Set(pfinertia.HeaderPartialComponent, "Console")
	ireq.Header.Set(pfinertia.HeaderPartialData, "apps,quota")
	irec := httptest.NewRecorder()
	r.ServeHTTP(irec, ireq)
	if irec.Code != http.StatusOK {
		t.Fatalf("X-Inertia GET status = %d", irec.Code)
	}
	var page pfinertia.Page
	if err := json.Unmarshal(irec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode Inertia page: %v", err)
	}
	if page.Component != "Console" {
		t.Fatalf("component = %q, want Console", page.Component)
	}
	if _, hasScopes := page.Props["scopes"]; hasScopes {
		t.Fatalf("partial reload should exclude unrequested scopes prop: %+v", page.Props)
	}
	apps, ok := page.Props["apps"].([]any)
	if !ok || len(apps) != 1 {
		t.Fatalf("expected 1 app in partial reload, got %#v", page.Props["apps"])
	}

	// 3. Existing REST endpoint /api/openapi/apps still works
	areq := httptest.NewRequest(http.MethodGet, "/api/openapi/apps", nil)
	areq.Header.Set("Authorization", "Bearer "+adminToken)
	arec := httptest.NewRecorder()
	r.ServeHTTP(arec, areq)
	if arec.Code != http.StatusOK || !strings.Contains(arec.Body.String(), "partner-a") {
		t.Fatalf("REST GET /api/openapi/apps = %d %s", arec.Code, arec.Body.String())
	}
}

func TestParseScopeCatalog(t *testing.T) {
	got := parseScopeCatalog(`[{"service":"svc-pay","name":"pay.order.create","desc":"创建订单","routes":["POST /api/pay/v1/orders"]},
		{"service":"svc-pay","name":"pay.order.query","desc":"查询订单"}]`)
	if len(got) != 2 || got[0].Service != "svc-pay" || got[0].Name != "pay.order.create" || got[0].Routes[0] != "POST /api/pay/v1/orders" {
		t.Fatalf("got %+v", got)
	}
	if got[1].Routes == nil {
		t.Fatal("routes must serialize as [] rather than null")
	}
}

// 没注入或内容损坏时给空目录，而不是让控制台起不来。
func TestParseScopeCatalog_whenMissingOrBroken_thenEmpty(t *testing.T) {
	for _, raw := range []string{"", "  ", "{not json"} {
		if got := parseScopeCatalog(raw); got == nil || len(got) != 0 {
			t.Errorf("%q: got %+v", raw, got)
		}
	}
}
