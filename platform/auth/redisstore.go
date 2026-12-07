package main

import (
	"context"
	"log"
	"os"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

func openRedis() *redis.Client {
	url := os.Getenv("PF_REDIS_URL")
	if url == "" {
		return nil
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		log.Fatalf("PF_REDIS_URL: %v", err)
	}
	c := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Ping(ctx).Err(); err != nil {
		log.Fatalf("redis ping: %v", err)
	}
	log.Println("token revocation using redis")
	return c
}

func (s *server) revoke(c *Claims) {
	if c == nil || c.ExpiresAt == nil {
		return
	}
	ttl := time.Until(c.ExpiresAt.Time)
	if ttl <= 0 {
		return
	}
	if s.rdb != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.rdb.Set(ctx, "pf:revoke:"+c.TokenId, "1", ttl).Err()
		return
	}
	s.mu.Lock()
	if s.revoked == nil {
		s.revoked = map[string]time.Time{}
	}
	s.revoked[c.TokenId] = c.ExpiresAt.Time
	s.mu.Unlock()
}

func (s *server) isRevoked(tokenID string) bool {
	if tokenID == "" {
		return false
	}
	if s.rdb != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		n, err := s.rdb.Exists(ctx, "pf:revoke:"+tokenID).Result()
		return err == nil && n > 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.revoked == nil {
		return false
	}
	_, ok := s.revoked[tokenID]
	return ok
}

// revokeUserTokens 记录用户级吊销截止（specs/011）：同一秒及之前签发的 access/refresh token 全部作废。
// 使用 Unix 秒上界（now.Unix()+1，且严格单调递增），既兼容网关 Lua 的 `claims.iat < tonumber(cut)`，
// 又能配合 signUser 对齐新签发 token 的 iat，避免同秒内改密后旧 token 漏网或新登录 token 误杀。
func (s *server) revokeUserTokens(userID int) {
	cutoffSec := time.Now().Unix() + 1
	if prev := s.userKilledBefore(userID); !prev.IsZero() && prev.Unix() >= cutoffSec {
		cutoffSec = prev.Unix() + 1
	}
	cutoff := time.Unix(cutoffSec, 0)
	if s.rdb != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.rdb.Set(ctx, "pf:userkill:"+strconv.Itoa(userID),
			strconv.FormatInt(cutoffSec, 10), refreshTTL).Err()
		return
	}
	s.mu.Lock()
	if s.userKill == nil {
		s.userKill = map[int]time.Time{}
	}
	s.userKill[userID] = cutoff
	s.mu.Unlock()
}

// userKilledBefore 返回该用户的吊销截止时间（零值表示无）。
func (s *server) userKilledBefore(userID int) time.Time {
	if s.rdb != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		v, err := s.rdb.Get(ctx, "pf:userkill:"+strconv.Itoa(userID)).Result()
		if err != nil {
			return time.Time{}
		}
		sec, _ := strconv.ParseInt(v, 10, 64)
		return time.Unix(sec, 0)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.userKill == nil {
		return time.Time{}
	}
	return s.userKill[userID]
}

// consumeTOTPStep 原子登记 (userID, secret, step)，90s 内已使用过则返回 false 防重放。
func (s *server) consumeTOTPStep(userID int, secret string, step uint64, ttl time.Duration) bool {
	key := totpReplayKey(userID, secret, step)
	if s.rdb != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		ok, err := s.rdb.SetNX(ctx, "pf:totpused:"+key, "1", ttl).Result()
		if err == nil {
			return ok
		}
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.totpUsed == nil {
		s.totpUsed = map[string]time.Time{}
	}
	if exp, exists := s.totpUsed[key]; exists && now.Before(exp) {
		return false
	}
	s.totpUsed[key] = now.Add(ttl)
	return true
}

func (s *server) janitor() {
	if s.rdb != nil {
		return
	}
	for range time.Tick(10 * time.Minute) {
		now := time.Now()
		s.mu.Lock()
		for id, exp := range s.revoked {
			if now.After(exp) {
				delete(s.revoked, id)
			}
		}
		for k, exp := range s.totpUsed {
			if now.After(exp) {
				delete(s.totpUsed, k)
			}
		}
		s.mu.Unlock()
	}
}
