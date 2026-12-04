// 孤儿元数据清理（specs/021）：upload-url 建行后浏览器可能从未 PUT——
// 每小时扫一批"建行超 1 小时且对象不存在"的元数据行并删除。
// 多机多副本部署时通过 Postgres 非阻塞咨询锁（pg_try_advisory_lock）保证每轮仅单副本执行，避免重复 S3 StatObject 请求。
package main

import (
	"context"
	"log"
	"time"

	"github.com/minio/minio-go/v7"
	"gorm.io/gorm"
)

const (
	sweepInterval = 1 * time.Hour
	sweepMinAge   = 1 * time.Hour
	sweepBatch    = 200
)

func orphanSweeper(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(sweepInterval):
		}
		if n, err := sweepOrphans(ctx); err != nil {
			log.Printf("sweeper: %v", err)
		} else if n > 0 {
			log.Printf("sweeper: removed %d orphan rows", n)
		}
	}
}

func sweepOrphans(ctx context.Context) (int, error) {
	if ormDB != nil && ormDB.Dialector != nil && ormDB.Dialector.Name() == "postgres" {
		if sqlDB, err := ormDB.DB(); err == nil {
			lockConn, cerr := sqlDB.Conn(ctx)
			if cerr == nil {
				var acquired bool
				if qerr := lockConn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtext('svc_file_orphan_sweeper'))`).Scan(&acquired); qerr == nil && !acquired {
					_ = lockConn.Close()
					return 0, nil // 另一台机器的副本正在执行本轮清理
				}
				defer func() {
					unlockCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					_, _ = lockConn.ExecContext(unlockCtx, `SELECT pg_advisory_unlock(hashtext('svc_file_orphan_sweeper'))`)
					_ = lockConn.Close()
				}()
			}
		}
	}

	cutoff := time.Now().Add(-sweepMinAge)
	cands, err := fileRepo.All(ctx, func(q *gorm.DB) *gorm.DB {
		return q.Where("created_at < ?", cutoff).Order("id ASC").Limit(sweepBatch)
	})
	if err != nil {
		return 0, err
	}

	removed := 0
	for _, c := range cands {
		if s3 != nil {
			if _, err := s3.StatObject(ctx, bucket, c.StorageKey, minio.StatObjectOptions{}); err == nil {
				continue // 对象存在，正常文件
			} else if resp := minio.ToErrorResponse(err); resp.Code != "NoSuchKey" && resp.StatusCode != 404 {
				continue // 存储不可用等非缺失错误：跳过，下轮再看
			}
		}
		if err := fileRepo.Delete(ctx, c.ID); err == nil {
			removed++
		}
	}
	return removed, nil
}
