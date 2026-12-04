package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"sync"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type clusterKV struct {
	K string `gorm:"column:k;primaryKey"`
	V string `gorm:"column:v;not null"`
}

func (clusterKV) TableName() string { return "_pf_cluster_kv" }

var (
	secretMu  sync.Mutex
	cachedKey []byte
)

func resolveMasterKey(db *gorm.DB) ([]byte, error) {
	secretMu.Lock()
	defer secretMu.Unlock()
	if len(cachedKey) == 32 {
		return cachedKey, nil
	}
	if raw := strings.TrimSpace(os.Getenv("OAUTH_SECRET_KEY")); raw != "" {
		if decoded, err := hex.DecodeString(raw); err == nil && len(decoded) == 32 {
			cachedKey = decoded
			return cachedKey, nil
		}
		sum := sha256.Sum256([]byte(raw))
		cachedKey = sum[:]
		return cachedKey, nil
	}
	if db == nil {
		sum := sha256.Sum256([]byte("platfarm-oauth-ephemeral-dev-key"))
		cachedKey = sum[:]
		return cachedKey, nil
	}

	buf := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return nil, err
	}
	candidateHex := hex.EncodeToString(buf)
	row := clusterKV{K: "oauth_master_key_v1", V: candidateHex}
	_ = db.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "k"}}, DoNothing: true}).Create(&row).Error

	var stored clusterKV
	if err := db.Where("k = ?", "oauth_master_key_v1").First(&stored).Error; err != nil {
		return nil, err
	}
	decoded, err := hex.DecodeString(strings.TrimSpace(stored.V))
	if err != nil || len(decoded) != 32 {
		sum := sha256.Sum256([]byte(stored.V))
		cachedKey = sum[:]
		return cachedKey, nil
	}
	cachedKey = decoded
	return cachedKey, nil
}

func encryptSecret(db *gorm.DB, plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	key, err := resolveMasterKey(db)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return "enc:v1:" + base64.StdEncoding.EncodeToString(ct), nil
}

func decryptSecret(db *gorm.DB, cipherText string) (string, error) {
	if cipherText == "" {
		return "", nil
	}
	if !strings.HasPrefix(cipherText, "enc:v1:") {
		return cipherText, nil
	}
	key, err := resolveMasterKey(db)
	if err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(cipherText, "enc:v1:"))
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns {
		return "", errors.New("ciphertext too short")
	}
	plain, err := gcm.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}
