// svc-pay — 微信/支付宝支付服务商系统（specs/030）。
// M1：商户体系、微信普通服务商 JSAPI/Native 支付、退款、渠道回调、下游通知。
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	_ "platfarm/svc-pay/channel/alipay" // 注册 alipay_zft
	"platfarm/svc-pay/channel/sandbox"
	_ "platfarm/svc-pay/channel/wxpay" // 注册 wxpay_partner、wxpay_ecommerce
)

const mount = "/api/pay"

var (
	db       *pgxpool.Pool
	rdb      *redis.Client
	draining atomic.Bool
)

func main() {
	mustLoadPub()
	mustInitSecret()
	if os.Getenv("PAY_SANDBOX") == "on" {
		sandbox.Enable()
		log.Println("sandbox 渠道已启用（PAY_SANDBOX=on）")
	}
	ctx := context.Background()

	pool, err := pgxpool.New(ctx, mustEnv("PAY_DATABASE_URL"))
	if err != nil {
		log.Fatalf("db: %v", err)
	}
	db = pool
	waitDB(ctx)
	if err := runMigrations(ctx, db); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	rdb = dialRedis()

	wctx, wcancel := context.WithCancel(ctx)
	go notifyWorker(wctx)
	go reconcileWorker(wctx)
	go refundWorker(wctx)
	go applymentWorker(wctx)
	go divisionWorker(wctx)
	go withdrawalWorker(wctx)

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery())
	r.GET("/healthz", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.GET("/readyz", func(c *gin.Context) {
		if draining.Load() {
			c.JSON(503, gin.H{"error": "draining"})
			return
		}
		c.JSON(200, gin.H{"ok": true})
	})

	// 渠道回调：网关按 public_routes 放行，验签在适配器内。
	r.POST(mount+"/notify/:ifCode/*orderId", handleChannelNotify)

	r.GET(mount+"/me", func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.JSON(401, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"service": "svc-pay", "userId": claims.UserId,
			"username": claims.Username, "role": claims.Role, "tenantId": claims.TenantId})
	})

	// 开放 API：网关已验 app token 与 scope，这里再验商户签名。
	registerOpenRoutes(r.Group(mount + "/v1"))

	// 内部回调：svc-jobs cron（服务 token）触发每日对账。
	r.POST(mount+"/internal/recon/daily", handleDailyRecon)

	// 管理接口与商户中心：平台 JWT。
	withClaims := func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.AbortWithStatusJSON(401, gin.H{"error": err.Error()})
			return
		}
		c.Set("claims", claims)
	}
	registerAdminRoutes(r.Group(mount+"/admin", withClaims))
	registerPortalRoutes(r.Group(mount+"/portal", withClaims))
	mountConsole(r)

	srv := &http.Server{Addr: ":8080", Handler: r}
	go func() {
		log.Println("svc-pay listening on :8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	draining.Store(true)
	wcancel()
	sctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
}

func claimsOf(c *gin.Context) *Claims { return c.MustGet("claims").(*Claims) }

// registerOpenRoutes 商户开放 API 全集。对外经网关（app token + scope），
// 商户中心的调试工具在进程内直接走同一组处理函数（playground.go）。
func registerOpenRoutes(v1 *gin.RouterGroup) {
	v1.POST("/orders", handleCreateOrder)
	v1.GET("/orders/:mchOrderNo", handleQueryOrder)
	v1.POST("/orders/:mchOrderNo/close", handleCloseOrder)
	v1.POST("/orders/:mchOrderNo/mock", handleMockOrder)
	v1.POST("/refunds", handleCreateRefund)
	v1.GET("/refunds/:mchRefundNo", handleQueryRefund)
	v1.POST("/divisions", handleCreateDivision)
	v1.GET("/divisions/:mchOrderNo", handleQueryDivision)
	v1.POST("/orders/:mchOrderNo/settle", handleSettleOrder)
	v1.POST("/withdrawals", handleCreateWithdrawal)
	v1.GET("/withdrawals/:mchWithdrawNo", handleQueryWithdrawal)
	v1.GET("/balance", handleBalance)
	v1.GET("/bills/transactions", handleBillTransactions)
	v1.GET("/bills/summary", handleBillSummary)
}

// registerAdminRoutes 管理接口全集；测试用自定义身份中间件挂同一组路由。
func registerAdminRoutes(admin *gin.RouterGroup) {
	admin.POST("/isv", handleCreateISV)
	admin.GET("/isv", handleListISVs)
	admin.POST("/merchants", handleCreateMerchant)
	admin.GET("/merchants", handleListMerchants)
	admin.PUT("/merchants/:mchNo", handleUpdateMerchant)
	admin.PUT("/merchants/:mchNo/rebate", handleSetMerchantRebate)
	admin.POST("/merchants/:mchNo/portal", handleProvisionPortal)
	admin.POST("/merchants/:mchNo/portal/password", handleResetPortalPassword)
	admin.POST("/merchants/:mchNo/portal/app-secret", handleResetPortalAppSecret)
	admin.PUT("/merchants/:mchNo/portal/state", handleSetPortalState)
	admin.POST("/apps", handleCreateApp)
	admin.GET("/apps", handleListApps)
	admin.POST("/apps/:appId/secret", handleRotateAppSecret)
	admin.PUT("/apps/:appId/state", handleSetAppState)
	admin.GET("/channels", handleListChannels)
	admin.GET("/channel-config", handleGetChannelConfig)
	admin.PUT("/channel-config", handlePutChannelConfig)
	admin.POST("/channel-config/wxpay/platform-cert", handleSyncPlatformCert)
	admin.PUT("/passages", handlePutPassage)
	admin.DELETE("/passages", handleDisablePassage)
	admin.GET("/orders", handleListOrders)
	admin.GET("/orders/:payOrderId/refunds", handleAdminListRefunds)
	admin.POST("/orders/:payOrderId/refund", handleAdminCreateRefund)
	registerApplymentRoutes(admin)
	registerDivisionReconRoutes(admin)
	registerControlledRoutes(admin)
	registerAgentRoutes(admin)
}

// dialRedis 防重放随机串的存储。PF_REDIS_URL 为空时返回 nil，随机串改用进程内缓存（只对单副本有效）。
func dialRedis() *redis.Client {
	addr := os.Getenv("PF_REDIS_URL")
	if addr == "" {
		log.Println("PF_REDIS_URL 未配置：请求随机串防重放仅在本进程内生效（多副本部署必须配置 Redis）")
		return nil
	}
	opt, err := redis.ParseURL(addr)
	if err != nil {
		log.Fatalf("PF_REDIS_URL: %v", err)
	}
	client := redis.NewClient(opt)
	pctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(pctx).Err(); err != nil {
		log.Fatalf("redis: %v", err)
	}
	return client
}

func waitDB(ctx context.Context) {
	for i := 0; i < 30; i++ {
		if err := db.Ping(ctx); err == nil {
			return
		}
		log.Printf("waiting for database (%d/30)", i+1)
		time.Sleep(2 * time.Second)
	}
	log.Fatal("database unreachable")
}

func mustEnv(name string) string {
	v := os.Getenv(name)
	if v == "" {
		log.Fatalf("%s is required", name)
	}
	return v
}
