// svc-data 密钥保护：webhook / 通知密钥以 AES-256-GCM 密文落库。
// 多机部署优先级：
//   1. 环境变量 DATA_SECRET_KEY（32 字节 hex，64 字符）—— 推荐生产配置，密钥与数据库分离；
//   2. 未配置环境变量时，在共享 Postgres 的 _pf_cluster_kv 表中原子自举一次主密钥，
//      确保多机多副本读取完全一致的密钥，彻底消除旧版容器本地 /data/secret.key 造成的多实例密钥分裂。
package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"log"
	"os"
	"strings"
	"time"
)

var secretKey []byte

func mustInitSecret() {
	raw := strings.TrimSpace(os.Getenv("DATA_SECRET_KEY"))
	if raw == "" {
		raw = loadOrBootstrapClusterKey()
	}
	key, err := hex.DecodeString(raw)
	if err != nil || len(key) != 32 {
		log.Fatal("DATA_SECRET_KEY must be 32 bytes hex (64 chars)")
	}
	secretKey = key
}

func loadOrBootstrapClusterKey() string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		log.Fatalf("rand: %v", err)
	}
	candidate := hex.EncodeToString(buf)
	if db == nil {
		return candidate
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := db.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS _pf_cluster_kv (
			k          TEXT PRIMARY KEY,
			v          TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`); err != nil {
		log.Fatalf("init _pf_cluster_kv: %v", err)
	}
	if _, err := db.Exec(ctx, `
		INSERT INTO _pf_cluster_kv (k, v) VALUES ('data_secret_key', $1)
		ON CONFLICT (k) DO NOTHING`, candidate); err != nil {
		log.Fatalf("bootstrap data_secret_key: %v", err)
	}
	var stored string
	if err := db.QueryRow(ctx, `SELECT v FROM _pf_cluster_kv WHERE k = 'data_secret_key'`).Scan(&stored); err != nil {
		log.Fatalf("load data_secret_key: %v", err)
	}
	return strings.TrimSpace(stored)
}

// seal 加密；空串原样返回（未配置的可选密钥）。
func seal(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	block, err := aes.NewCipher(secretKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return hex.EncodeToString(gcm.Seal(nonce, nonce, []byte(plain), nil)), nil
}

// open 解密；兼容升级前的明文存量（非合法密文时原样返回）。
func open(sealed string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	raw, err := hex.DecodeString(sealed)
	if err != nil {
		return sealed, nil // 存量明文
	}
	block, err := aes.NewCipher(secretKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return sealed, nil
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return sealed, nil // 非本密钥所加密文（如存量明文恰好是十六进制）按明文兼容
	}
	return string(plain), nil
}
