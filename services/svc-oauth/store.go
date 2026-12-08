package main

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	stateTTL = 600 * time.Second
	codeTTL  = 30 * time.Second
)

type stateMeta struct {
	Provider     string `json:"provider,omitempty"`
	ReturnTo     string `json:"returnTo,omitempty"`
	ReturnOrigin string `json:"returnOrigin,omitempty"`
	ClientID     string `json:"clientId,omitempty"`
	RedirectURI  string `json:"redirectUri,omitempty"`
	ExtState     string `json:"extState,omitempty"`
	Delivery     string `json:"delivery,omitempty"` // payload | ticket
	CodeVerifier string `json:"codeVerifier,omitempty"`
}

// store 保存 CSRF state 与一次性兑换码：
//   1. 配置了 PF_REDIS_URL 时优先走 Redis（原子 GETDEL）；
//   2. 未配 Redis 时走数据库 oauth_tickets 表（多机多副本无状态安全）；
//   3. 仅当 db 也为空（纯单测裸调）时回退进程内存。
type store struct {
	rdb    *redis.Client
	db     *gorm.DB
	mu     sync.Mutex
	states map[string]memState
	codes  map[string]codeEntry
}

type memState struct {
	exp  time.Time
	meta stateMeta
}

type codeEntry struct {
	exp    time.Time
	tokens map[string]any
}

func newStore(db *gorm.DB) *store {
	s := &store{
		db:     db,
		states: map[string]memState{},
		codes:  map[string]codeEntry{},
	}
	url := envOrEmpty("PF_REDIS_URL")
	if url == "" {
		return s
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		return s
	}
	c := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Ping(ctx).Err(); err != nil {
		return s
	}
	s.rdb = c
	return s
}

func (s *store) putState(state string) {
	s.putStateMeta(state, stateMeta{})
}

func (s *store) putStateMeta(state string, meta stateMeta) {
	if state == "" {
		return
	}
	raw, _ := json.Marshal(meta)
	if s.rdb != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.rdb.Set(ctx, "pf:oauth:state:"+state, string(raw), stateTTL).Err()
		return
	}
	if s.db != nil {
		now := time.Now().Unix()
		_ = s.db.Where("expires_at < ?", now).Delete(&OAuthTicketRow{}).Error
		row := OAuthTicketRow{
			TicketKey: "state:" + state,
			Payload:   string(raw),
			ExpiresAt: time.Now().Add(stateTTL).Unix(),
		}
		_ = s.db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error
		return
	}
	s.mu.Lock()
	s.states[state] = memState{exp: time.Now().Add(stateTTL), meta: meta}
	s.mu.Unlock()
}

func (s *store) takeState(state string) bool {
	_, ok := s.takeStateMeta(state)
	return ok
}

func (s *store) takeStateMeta(state string) (stateMeta, bool) {
	var meta stateMeta
	if state == "" {
		return meta, false
	}
	if s.rdb != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		raw, err := s.rdb.GetDel(ctx, "pf:oauth:state:"+state).Result()
		if err != nil || raw == "" {
			return meta, false
		}
		_ = json.Unmarshal([]byte(raw), &meta)
		return meta, true
	}
	if s.db != nil {
		key := "state:" + state
		now := time.Now().Unix()
		var row OAuthTicketRow
		consumed := false
		_ = s.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("ticket_key = ?", key).First(&row).Error; err != nil {
				return err
			}
			res := tx.Where("ticket_key = ?", key).Delete(&OAuthTicketRow{})
			if res.Error == nil && res.RowsAffected > 0 && row.ExpiresAt >= now {
				consumed = true
			}
			return nil
		})
		if !consumed {
			return meta, false
		}
		_ = json.Unmarshal([]byte(row.Payload), &meta)
		return meta, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.states[state]
	delete(s.states, state)
	if !ok || time.Now().After(e.exp) {
		return meta, false
	}
	return e.meta, true
}

func (s *store) putCode(code string, tokens map[string]any) {
	s.putCodeTTL(code, tokens, codeTTL)
}

func (s *store) putCodeTTL(code string, tokens map[string]any, ttl time.Duration) {
	if code == "" {
		return
	}
	if ttl <= 0 {
		ttl = codeTTL
	}
	raw, _ := json.Marshal(tokens)
	if s.rdb != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.rdb.Set(ctx, "pf:oauth:code:"+code, raw, ttl).Err()
		return
	}
	if s.db != nil {
		row := OAuthTicketRow{
			TicketKey: "code:" + code,
			Payload:   string(raw),
			ExpiresAt: time.Now().Add(ttl).Unix(),
		}
		_ = s.db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error
		return
	}
	s.mu.Lock()
	s.codes[code] = codeEntry{exp: time.Now().Add(ttl), tokens: tokens}
	s.mu.Unlock()
}

func (s *store) takeCode(code string) map[string]any {
	if code == "" {
		return nil
	}
	if s.rdb != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		raw, err := s.rdb.GetDel(ctx, "pf:oauth:code:"+code).Result()
		if err != nil || raw == "" {
			return nil
		}
		var tokens map[string]any
		if json.Unmarshal([]byte(raw), &tokens) != nil {
			return nil
		}
		return tokens
	}
	if s.db != nil {
		key := "code:" + code
		now := time.Now().Unix()
		var row OAuthTicketRow
		consumed := false
		_ = s.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("ticket_key = ?", key).First(&row).Error; err != nil {
				return err
			}
			res := tx.Where("ticket_key = ?", key).Delete(&OAuthTicketRow{})
			if res.Error == nil && res.RowsAffected > 0 && row.ExpiresAt >= now {
				consumed = true
			}
			return nil
		})
		if !consumed {
			return nil
		}
		var tokens map[string]any
		if json.Unmarshal([]byte(row.Payload), &tokens) != nil {
			return nil
		}
		return tokens
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.codes[code]
	delete(s.codes, code)
	if !ok || time.Now().After(e.exp) {
		return nil
	}
	return e.tokens
}
