package main

import (
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
)

type Claims = pfauth.Claims

func mustLoadPub() { pfauth.Load() }

func identity(c *gin.Context) (*Claims, error) {
	authHeader := c.GetHeader("Authorization")
	if authHeader == "" {
		if ck, err := c.Cookie("pf_access"); err == nil && strings.TrimSpace(ck) != "" {
			authHeader = "Bearer " + strings.TrimSpace(ck)
		}
	}
	return pfauth.Identity(authHeader, c.GetHeader("X-PF-User-Token"))
}

// consoleClaims resolves optional login claims for Inertia console rendering without aborting.
func consoleClaims(c *gin.Context) *Claims {
	claims, err := identity(c)
	if err != nil {
		return nil
	}
	return claims
}
