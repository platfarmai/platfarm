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
	h := c.GetHeader("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return "", nil, errors.New("missing bearer token")
	}
	raw := strings.TrimPrefix(h, "Bearer ")
	claims, err := pfauth.Verify(raw)
	if err != nil {
		return "", nil, err
	}
	if claims.TokenType != "access" {
		return "", nil, errors.New("access token required")
	}
	if claims.Role != "admin" {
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
