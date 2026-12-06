// svc-file — Platfarm 文件能力服务（specs/016，架构 §5 参考实现）。
// 职责：元数据 + 归属判定（L3）+ 预签名 URL；字节流走浏览器 ↔ MinIO 直连。
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/platfarmai/sdk/go/pform"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"gorm.io/gorm"
)

const (
	mount      = "/api/file"
	presignTTL = 15 * time.Minute
	maxSize    = int64(1 << 30) // 1 GiB 单文件上限
)

var (
	httpRequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "http_requests_total", Help: "HTTP requests handled.",
	}, []string{"service", "method", "code"})
	httpRequestDurationSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "http_request_duration_seconds", Help: "HTTP request duration.",
		Buckets: prometheus.DefBuckets,
	}, []string{"service", "method", "code"})

	ormDB    *gorm.DB
	fileRepo *pform.Repo[FileObject]
	s3       *minio.Client // 内网端点：bucket 管理、删除对象
	s3Sign   *minio.Client // 公网端点：预签名（浏览器可达的 host 才能通过签名校验）
	bucket   string
	draining atomic.Bool
)

// FileObject 对应 files 元数据表（pform GORM 模型）。
type FileObject struct {
	ID          int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	OwnerID     int       `gorm:"column:owner_id;not null;index" json:"ownerId"`
	TenantID    int       `gorm:"column:tenant_id;not null;default:0" json:"tenantId"`
	Visibility  string    `gorm:"column:visibility;not null;default:'private'" json:"visibility"`
	Filename    string    `gorm:"column:filename;not null" json:"filename"`
	Mime        string    `gorm:"column:mime;not null;default:''" json:"mime"`
	Size        int64     `gorm:"column:size;not null;default:0" json:"size"`
	StorageKey  string    `gorm:"column:storage_key;not null;uniqueIndex" json:"-"`
	PublicToken string    `gorm:"column:public_token;not null;default:''" json:"-"`
	CreatedAt   time.Time `gorm:"column:created_at;autoCreateTime" json:"-"`
}

func (FileObject) TableName() string {
	return pform.TableName("files")
}

type fileRow struct {
	ID         int64  `json:"id"`
	OwnerID    int    `json:"ownerId"`
	TenantID   int    `json:"tenantId"`
	Visibility string `json:"visibility"`
	Filename   string `json:"filename"`
	Mime       string `json:"mime"`
	Size       int64  `json:"size"`
	CreatedAt  string `json:"createdAt"`
}

func (f FileObject) toRow() fileRow {
	created := ""
	if !f.CreatedAt.IsZero() {
		created = f.CreatedAt.UTC().Format(time.RFC3339)
	}
	return fileRow{
		ID:         f.ID,
		OwnerID:    f.OwnerID,
		TenantID:   f.TenantID,
		Visibility: f.Visibility,
		Filename:   f.Filename,
		Mime:       f.Mime,
		Size:       f.Size,
		CreatedAt:  created,
	}
}

func mustS3Client(endpoint string) *minio.Client {
	u, err := url.Parse(endpoint)
	if err != nil {
		log.Fatalf("bad S3 endpoint %q: %v", endpoint, err)
	}
	c, err := minio.New(u.Host, &minio.Options{
		Creds:  credentials.NewStaticV4(os.Getenv("S3_ACCESS_KEY"), os.Getenv("S3_SECRET_KEY"), ""),
		Secure: u.Scheme == "https",
		Region: envOr("S3_REGION", "us-east-1"), // 固定 region：签名客户端指向公网端点，不能探测 bucket location
	})
	if err != nil {
		log.Fatalf("s3 client: %v", err)
	}
	return c
}

func initStore(db *gorm.DB) {
	ormDB = db
	fileRepo = pform.NewRepo[FileObject](db)
}

func buildRouter() *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery(), metricsMiddleware("svc-file"))
	r.GET("/metrics", gin.WrapH(promhttp.Handler()))
	r.GET("/healthz", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	r.GET("/readyz", func(c *gin.Context) {
		if draining.Load() {
			c.JSON(503, gin.H{"error": "draining"})
			return
		}
		c.JSON(200, gin.H{"ok": true})
	})

	r.GET(mount+"/me", func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.JSON(401, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"service": "svc-file", "userId": claims.UserId,
			"username": claims.Username, "role": claims.Role, "tenantId": claims.TenantId})
	})

	api := r.Group(mount, func(c *gin.Context) {
		claims, err := identity(c)
		if err != nil {
			c.AbortWithStatusJSON(401, gin.H{"error": err.Error()})
			return
		}
		c.Set("claims", claims)
	})
	api.POST("/upload-url", handleUploadURL)
	api.GET("/:id/download-url", handleDownloadURL)
	api.DELETE("/:id", handleDelete)
	api.GET("/mine", handleMine)
	return r
}

func main() {
	mustLoadPub()
	ctx := context.Background()

	db := openDBWithRetry(ctx, pform.MustEnvDSN("FILE_DATABASE_URL"))
	initStore(db)
	if err := runMigrations(ctx, ormDB); err != nil {
		log.Fatalf("migrate: %v", err)
	}

	bucket = envOr("S3_BUCKET", "pf-files")
	s3 = mustS3Client(mustEnv("S3_ENDPOINT"))
	s3Sign = mustS3Client(envOr("S3_PUBLIC_ENDPOINT", mustEnv("S3_ENDPOINT")))
	ensureBucket(ctx)

	sctx0, scancel := context.WithCancel(ctx)
	defer scancel()
	go orphanSweeper(sctx0) // specs/021：预签未上传的孤儿元数据回收

	r := buildRouter()
	srv := &http.Server{Addr: ":8080", Handler: r}
	go func() {
		log.Println("svc-file listening on :8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	draining.Store(true)
	sctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
}

func claimsOf(c *gin.Context) *Claims { return c.MustGet("claims").(*Claims) }

// metricsMiddleware 记录 http_requests_total / http_request_duration_seconds（sdk/go/metrics 同名指标）。
func metricsMiddleware(service string) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		code := strconv.Itoa(c.Writer.Status())
		httpRequestsTotal.WithLabelValues(service, c.Request.Method, code).Inc()
		httpRequestDurationSeconds.WithLabelValues(service, c.Request.Method, code).Observe(time.Since(start).Seconds())
	}
}

// handleUploadURL 建元数据行 + 预签名 PUT（15min）；storage_key 归属前缀防越权覆盖。
func handleUploadURL(c *gin.Context) {
	claims := claimsOf(c)
	var in struct {
		Filename   string `json:"filename"`
		Mime       string `json:"mime"`
		Size       int64  `json:"size"`
		Visibility string `json:"visibility"`
	}
	if c.ShouldBindJSON(&in) != nil || in.Filename == "" {
		c.JSON(400, gin.H{"error": "filename required"})
		return
	}
	if in.Size < 0 || in.Size > maxSize {
		c.JSON(400, gin.H{"error": "size out of range (max 1GiB)"})
		return
	}
	if in.Visibility == "" {
		in.Visibility = "private"
	}
	if in.Visibility != "private" && in.Visibility != "public" {
		c.JSON(400, gin.H{"error": "visibility must be private|public"})
		return
	}
	key := "u" + strconv.Itoa(claims.UserId) + "/" + randomHex(16) + "_" + path.Base(in.Filename)
	token := ""
	if in.Visibility == "public" {
		token = randomHex(16) // 公开链接不可按自增 id 枚举
	}
	obj := &FileObject{
		OwnerID:     claims.UserId,
		TenantID:    claims.TenantId,
		Visibility:  in.Visibility,
		Filename:    path.Base(in.Filename),
		Mime:        in.Mime,
		Size:        in.Size,
		StorageKey:  key,
		PublicToken: token,
	}
	if err := fileRepo.Create(c.Request.Context(), obj); err != nil {
		c.JSON(500, gin.H{"error": "insert failed"})
		return
	}
	u, err := s3Sign.PresignedPutObject(c.Request.Context(), bucket, key, presignTTL)
	if err != nil {
		c.JSON(502, gin.H{"error": "presign failed"})
		return
	}
	out := gin.H{"fileId": obj.ID, "uploadUrl": u.String(), "expiresIn": int(presignTTL.Seconds())}
	if token != "" {
		out["publicToken"] = token
	}
	c.JSON(200, out)
}

func loadFile(c *gin.Context) (fileRow, string, bool) {
	ref := c.Param("id")
	var (
		obj *FileObject
		err error
	)
	if id, perr := strconv.ParseInt(ref, 10, 64); perr == nil {
		obj, err = fileRepo.Find(c.Request.Context(), id)
	} else {
		obj, err = fileRepo.FirstWhere(c.Request.Context(), "public_token = ? AND public_token <> ''", ref)
	}
	if pform.IsNotFound(err) {
		c.JSON(404, gin.H{"error": "file not found"})
		return fileRow{}, "", false
	}
	if err != nil || obj == nil {
		c.JSON(500, gin.H{"error": "query failed"})
		return fileRow{}, "", false
	}
	return obj.toRow(), obj.StorageKey, true
}

// sameTenant 多租户隔离参考（specs/022）：tenant 0 视为未分租户，不额外隔离；
// 非 0 租户只能碰本租户的行。平台 admin 跨租户。
func sameTenant(f fileRow, claims *Claims) bool {
	if claims.Role == "admin" || claims.TenantId == 0 || f.TenantID == 0 {
		return true
	}
	return f.TenantID == claims.TenantId
}

// L3 归属判定（架构 §5）：private 仅 owner；admin 或授权 service token 放行；public 任意登录者可读。
func canRead(f fileRow, claims *Claims) bool {
	if !sameTenant(f, claims) {
		return false
	}
	if claims.TokenType == "service" {
		return true
	}
	return f.Visibility == "public" || f.OwnerID == claims.UserId || claims.Role == "admin"
}
func canWrite(f fileRow, claims *Claims) bool {
	if !sameTenant(f, claims) {
		return false
	}
	return f.OwnerID == claims.UserId || claims.Role == "admin"
}

func handleDownloadURL(c *gin.Context) {
	f, key, ok := loadFile(c)
	if !ok {
		return
	}
	if !canRead(f, claimsOf(c)) {
		c.JSON(403, gin.H{"error": "forbidden"})
		return
	}
	params := url.Values{"response-content-disposition": {`attachment; filename="` + f.Filename + `"`}}
	u, err := s3Sign.PresignedGetObject(c.Request.Context(), bucket, key, presignTTL, params)
	if err != nil {
		c.JSON(502, gin.H{"error": "presign failed"})
		return
	}
	c.JSON(200, gin.H{"downloadUrl": u.String(), "expiresIn": int(presignTTL.Seconds()), "file": f})
}

func handleDelete(c *gin.Context) {
	f, key, ok := loadFile(c)
	if !ok {
		return
	}
	if !canWrite(f, claimsOf(c)) {
		c.JSON(403, gin.H{"error": "forbidden"})
		return
	}
	if s3 != nil {
		if err := s3.RemoveObject(c.Request.Context(), bucket, key, minio.RemoveObjectOptions{}); err != nil {
			log.Printf("remove object %s: %v", key, err) // 对象可能从未上传；元数据删除继续
		}
	}
	if err := fileRepo.Delete(c.Request.Context(), f.ID); err != nil {
		c.JSON(500, gin.H{"error": "delete failed"})
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

func handleMine(c *gin.Context) {
	claims := claimsOf(c)
	objs, err := fileRepo.All(c.Request.Context(), func(q *gorm.DB) *gorm.DB {
		q = q.Where("owner_id = ?", claims.UserId)
		if claims.TenantId != 0 {
			q = q.Where("(tenant_id = ? OR tenant_id = 0)", claims.TenantId)
		}
		return q.Order("id DESC").Limit(200)
	})
	if err != nil {
		c.JSON(500, gin.H{"error": "query failed"})
		return
	}
	items := make([]fileRow, 0, len(objs))
	for _, o := range objs {
		items = append(items, o.toRow())
	}
	c.JSON(200, gin.H{"items": items})
}

// ── infra helpers ────────────────────────────────────────────

func ensureBucket(ctx context.Context) {
	for i := 0; i < 30; i++ {
		exists, err := s3.BucketExists(ctx, bucket)
		if err == nil {
			if !exists {
				err = s3.MakeBucket(ctx, bucket, minio.MakeBucketOptions{})
			}
			if err == nil {
				return
			}
		}
		log.Printf("waiting for object store (%d/30): %v", i+1, err)
		time.Sleep(2 * time.Second)
	}
	log.Fatal("object store unreachable")
}

func openDBWithRetry(ctx context.Context, dsn string) *gorm.DB {
	var lastErr error
	for i := 0; i < 30; i++ {
		db, err := pform.Open(dsn)
		if err == nil {
			if sqlDB, sErr := db.DB(); sErr == nil && sqlDB.PingContext(ctx) == nil {
				return db
			} else if sErr != nil {
				err = sErr
			}
		}
		lastErr = err
		log.Printf("waiting for database (%d/30): %v", i+1, err)
		time.Sleep(2 * time.Second)
	}
	log.Fatalf("database unreachable: %v", lastErr)
	return nil
}

func mustEnv(name string) string {
	v := os.Getenv(name)
	if v == "" {
		log.Fatalf("%s is required", name)
	}
	return v
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
