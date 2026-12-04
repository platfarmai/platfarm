package main

import (
	"os"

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

func identity(c *gin.Context) (*Claims, error) {
	return pfauth.Identity(c.GetHeader("Authorization"), c.GetHeader("X-PF-User-Token"))
}
