package main

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
)

type Claims = pfauth.Claims

func mustLoadPub() { pfauth.Load() }

func extractUserToken(c *gin.Context) string {
	h := c.GetHeader("Authorization")
	if strings.HasPrefix(h, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
		return strings.TrimSpace(ck)
	}
	return ""
}

func identity(c *gin.Context) (*Claims, error) {
	authHeader := c.GetHeader("Authorization")
	if authHeader == "" {
		if raw := extractUserToken(c); raw != "" {
			authHeader = "Bearer " + raw
		}
	}
	return pfauth.Identity(authHeader, c.GetHeader("X-PF-User-Token"))
}

// consoleClaims resolves optional login claims + raw token for Inertia console rendering.
func consoleClaims(c *gin.Context) (*Claims, string) {
	raw := extractUserToken(c)
	if raw == "" {
		return nil, ""
	}
	claims, err := pfauth.Verify(raw)
	if err != nil {
		return nil, ""
	}
	return claims, raw
}

// requireAdmin: platform-admin only; stores the raw user token for OBO forwarding.
func requireAdmin(c *gin.Context) {
	raw := extractUserToken(c)
	if raw == "" {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing bearer token"})
		return
	}
	claims, err := pfauth.Verify(raw)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		return
	}
	if claims.Role != "admin" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "platform admin required"})
		return
	}
	c.Set("userToken", raw)
	c.Next()
}
