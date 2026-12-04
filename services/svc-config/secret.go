// svc-config 密钥保护：secret 类型的配置项以 AES-256-GCM 密文存储。
// 多机无状态保证：优先读取环境变量 CONFIG_SECRET_KEY（64 位十六进制），
// 未配置时在共享数据库 _pf_cluster_kv 中原子自举一次主密钥，所有副本共享同一密钥。
package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"log"
	"os"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type secretBox struct {
	key []byte
}

func mustInitSecretBox(ormDB *gorm.DB) *secretBox {
	raw := strings.TrimSpace(os.Getenv("CONFIG_SECRET_KEY"))
	if raw == "" {
		raw = bootstrapClusterSecret(ormDB)
	}
	key, err := hex.DecodeString(raw)
	if err != nil || len(key) != 32 {
		log.Fatal("CONFIG_SECRET_KEY must be 32 bytes hex (64 chars)")
	}
	return &secretBox{key: key}
}

func bootstrapClusterSecret(ormDB *gorm.DB) string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		log.Fatalf("rand: %v", err)
	}
	candidate := hex.EncodeToString(buf)
	if ormDB == nil {
		return candidate
	}
	_ = ormDB.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "k"}},
		DoNothing: true,
	}).Create(&clusterKV{K: "config_secret_key", V: candidate}).Error

	var row clusterKV
	if err := ormDB.Where("k = ?", "config_secret_key").First(&row).Error; err != nil {
		log.Fatalf("load config_secret_key: %v", err)
	}
	return strings.TrimSpace(row.V)
}

func (b *secretBox) seal(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	block, err := aes.NewCipher(b.key)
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

func (b *secretBox) open(sealed string) string {
	if sealed == "" {
		return ""
	}
	raw, err := hex.DecodeString(sealed)
	if err != nil {
		return sealed
	}
	block, err := aes.NewCipher(b.key)
	if err != nil {
		return sealed
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || len(raw) < gcm.NonceSize() {
		return sealed
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return sealed
	}
	return string(plain)
}
