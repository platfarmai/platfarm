module platfarm/__SVC_ID__

go 1.25.0

require (
	github.com/gin-gonic/gin v1.10.0
	github.com/platfarmai/sdk/go/pfauth v0.0.0
)

// 平台第一方 Go SDK（pctl new / pctl sync 自动将 sdk/go/* 同步至 ./sdk/*）：
//   - github.com/platfarmai/sdk/go/pfauth    JWT 验签与 OBO 身份提取
//   - github.com/platfarmai/sdk/go/pform     GORM ORM + SQL/AutoMigrate 双轨迁移 + Repo[T] 泛型仓储
//   - github.com/platfarmai/sdk/go/pfinertia Gin + Inertia.js v1/v2 管理后台服务端适配器
replace (
	github.com/platfarmai/sdk/go/pfauth => ./sdk/pfauth
	github.com/platfarmai/sdk/go/pform => ./sdk/pform
	github.com/platfarmai/sdk/go/pfinertia => ./sdk/pfinertia
)
