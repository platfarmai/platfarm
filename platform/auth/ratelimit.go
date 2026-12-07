package main

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// 注册按来源 IP 限流：共享的网关 60/min 挡不住邮箱枚举和灌库。
// 多副本/多机部署时优先走 Redis 原子计数，单机无 Redis 时回退内存滑窗。
const (
	registerWindow = time.Hour
	registerMax    = 10
)

type registerLimiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

func newRegisterLimiter() *registerLimiter {
	return &registerLimiter{hits: map[string][]time.Time{}}
}

func (l *registerLimiter) allow(ip string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	cut := now.Add(-registerWindow)
	kept := l.hits[ip][:0]
	for _, t := range l.hits[ip] {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= registerMax {
		l.hits[ip] = kept
		return false
	}
	l.hits[ip] = append(kept, now)
	return true
}

func (s *server) allowRegister(ip string) bool {
	if s.rdb != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		key := "pf:reglimit:" + ip
		n, err := s.rdb.Incr(ctx, key).Result()
		if err == nil {
			if n == 1 {
				_ = s.rdb.Expire(ctx, key, registerWindow).Err()
			}
			return n <= registerMax
		}
	}
	if s.regLimit == nil {
		return true
	}
	return s.regLimit.allow(ip)
}

// clientIP 提取真实客户端 IP：auth 仅处于 core-net 内网、由 Kong 网关反代访问。
// 当 X-Forwarded-For 含多跳（a, b, c）时取最后一个非空 IP（由 Kong 根据 TCP 连接追加），防止客户端伪造首跳绕过限流。
func clientIP(r *http.Request) string {
	if vals := r.Header.Values("X-Forwarded-For"); len(vals) > 0 {
		parts := strings.Split(strings.Join(vals, ","), ",")
		for i := len(parts) - 1; i >= 0; i-- {
			if ip := strings.TrimSpace(parts[i]); ip != "" {
				return ip
			}
		}
	}
	if xrip := strings.TrimSpace(r.Header.Get("X-Real-IP")); xrip != "" {
		return xrip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
