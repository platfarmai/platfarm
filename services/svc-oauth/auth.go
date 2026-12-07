package main

import (
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
)

type Claims = pfauth.Claims

func tryLoadPub() {
	path := os.Getenv("JWT_PUBLIC_KEY_FILE")
	if path == "" {
		path = "/pf/jwt.pub"
	}
	if _, err := os.Stat(path); err == nil {
		pfauth.Load()
	}
}

// identity 同时支持 Authorization: Bearer 头与同源管理壳携带的 pf_access HttpOnly Cookie。
func identity(c *gin.Context) (*Claims, error) {
	authz := strings.TrimSpace(c.GetHeader("Authorization"))
	if authz == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authz = "Bearer " + strings.TrimSpace(ck)
		}
	}
	return pfauth.Identity(authz, c.GetHeader("X-PF-User-Token"))
}

func requireAdmin(c *gin.Context) (*Claims, bool) {
	claims, err := identity(c)
	if err != nil || claims == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
		return nil, false
	}
	if !claims.IsSuperAdmin() {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "platform superadmin required"})
		return nil, false
	}
	return claims, true
}
