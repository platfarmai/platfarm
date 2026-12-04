package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pform"
)

func TestFullStackMigrationsRepoAndInertiaConsole(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Pure-Go SQLite (:memory:), zero CGO and zero external Postgres needed for unit tests.
	db, err := pform.Open(":memory:")
	if err != nil {
		t.Fatalf("pform.Open(:memory:): %v", err)
	}
	if err := pform.MigrateSQL(db, migrationsFS, "migrations"); err != nil {
		t.Fatalf("pform.MigrateSQL: %v", err)
	}

	repo := pform.NewRepo[Item](db)
	if err := repo.Create(context.Background(), &Item{Title: "First Item", CreatedBy: "admin"}); err != nil {
		t.Fatalf("repo.Create: %v", err)
	}

	r := newRouter(db)

	// 1. Initial browser visit renders HTML shell with pf-ui + escaped data-page
	reqHTML := httptest.NewRequest(http.MethodGet, consolePrefix, nil)
	wHTML := httptest.NewRecorder()
	r.ServeHTTP(wHTML, reqHTML)
	if wHTML.Code != http.StatusOK || !strings.Contains(wHTML.Body.String(), "First Item") {
		t.Fatalf("expected 200 HTML containing seeded item, got status=%d body=%s", wHTML.Code, wHTML.Body.String())
	}

	// 2. X-Inertia partial reload returns JSON props directly
	reqJSON := httptest.NewRequest(http.MethodGet, consolePrefix, nil)
	reqJSON.Header.Set("X-Inertia", "true")
	wJSON := httptest.NewRecorder()
	r.ServeHTTP(wJSON, reqJSON)
	if wJSON.Code != http.StatusOK || !strings.Contains(wJSON.Body.String(), `"component":"Console/Index"`) {
		t.Fatalf("expected 200 Inertia JSON, got status=%d body=%s", wJSON.Code, wJSON.Body.String())
	}
}
