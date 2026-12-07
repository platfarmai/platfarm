package main

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
)

func mustLoadPub() {
	pfauth.Load()
}

func extractAdmin(c *gin.Context) (string, *pfauth.Claims, error) {
	raw := ""
	h := c.GetHeader("Authorization")
	if strings.HasPrefix(h, "Bearer ") {
		raw = strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	} else if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
		raw = strings.TrimSpace(ck)
	}
	if raw == "" {
		return "", nil, errors.New("missing bearer token")
	}
	claims, err := pfauth.Verify(raw)
	if err != nil {
		return "", nil, err
	}
	if claims.TokenType != "access" {
		return "", nil, errors.New("access token required")
	}
	if !claims.IsSuperAdmin() {
		return "", nil, errAdminRequired
	}
	return raw, claims, nil
}

var errAdminRequired = errors.New("platform admin required")

// requireAdmin: platform-admin only; stores the raw user token for OBO forwarding.
func requireAdmin(c *gin.Context) {
	raw, claims, err := extractAdmin(c)
	if err != nil {
		if errors.Is(err, errAdminRequired) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": err.Error()})
			return
		}
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}
	c.Set("userToken", raw)
	c.Set("claims", claims)
	c.Next()
}
