package main

import (
	"github.com/gin-gonic/gin"
	"github.com/platfarmai/sdk/go/pfauth"
)

type Claims = pfauth.Claims

func mustLoadPub() { pfauth.Load() }

func pfauthIdentity(authz, userTok string) (*Claims, error) {
	return pfauth.Identity(authz, userTok)
}

func identity(c *gin.Context) (*Claims, error) {
	return pfauth.Identity(c.GetHeader("Authorization"), c.GetHeader("X-PF-User-Token"))
}
