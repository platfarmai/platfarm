module platfarm/__SVC_ID__

go 1.25.0

require (
	github.com/gin-gonic/gin v1.10.0
	github.com/platfarmai/sdk/go/pfauth v0.0.0
)

// 平台第一方 Go SDK（pctl new / pctl sync 自动将 sdk/go/* 同步至 ./sdk/*）：
replace (
	github.com/platfarmai/sdk/go/pfauth => ./sdk/pfauth
	github.com/platfarmai/sdk/go/pfclient => ./sdk/pfclient
	github.com/platfarmai/sdk/go/pfcrypto => ./sdk/pfcrypto
	github.com/platfarmai/sdk/go/pfinertia => ./sdk/pfinertia
	github.com/platfarmai/sdk/go/pform => ./sdk/pform
	github.com/platfarmai/sdk/go/pfnet => ./sdk/pfnet
	platfarm/sdk/go/metrics => ./sdk/metrics
	platfarm/sdk/go/otelx => ./sdk/otelx
)
