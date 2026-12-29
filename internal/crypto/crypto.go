// Package crypto 提供面板密码安全原语：
//   - bcrypt 单向哈希（local_password_hash，登录唯一凭证）；
//   - AES-256-GCM 加密（encrypted_password，仅用于迁移导出，绝不参与登录）；
//   - 主密钥派生：SHA-256(26 位字母主密钥) → 32 字节 AES 密钥。
//
// 明文密码只在激活/重置/导入/解密导出的瞬间短暂驻留内存，绝不裸落存储。
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"

	"golang.org/x/crypto/bcrypt"
)

// bcryptCost 哈希代价因子。12 在安全性与登录延迟之间取得平衡。
const bcryptCost = 12

// bcryptRe 匹配合法 bcrypt 哈希（$2a$/$2b$/$2y$，代价 2 位，53 位摘要）。
var bcryptRe = regexp.MustCompile(`^\$2[aby]\$\d{2}\$[./A-Za-z0-9]{53}$`)

// Cipher 基于主密钥的 AES-GCM 加解密器。主密钥缺失时 Available()==false，
// 解密导出功能必须禁用。
type Cipher struct {
	key       [32]byte
	available bool
}

// NewCipher 由主密钥派生 AES-256 密钥。masterKey 为空表示密钥缺失。
func NewCipher(masterKey string) *Cipher {
	if masterKey == "" {
		return &Cipher{}
	}
	return &Cipher{key: sha256.Sum256([]byte(masterKey)), available: true}
}

// Available 报告主密钥是否可用。
func (c *Cipher) Available() bool { return c != nil && c.available }

// Fingerprint 返回主密钥派生密钥的 SHA-256 指纹前 8 位 hex（L13）：
// 供管理员核对当前密钥与备份是否一致；不可用返回空串。不泄露密钥本身。
func (c *Cipher) Fingerprint() string {
	if !c.Available() {
		return ""
	}
	sum := sha256.Sum256(c.key[:])
	return hex.EncodeToString(sum[:])[:8]
}

// Encrypt 使用 AES-256-GCM 加密明文，输出 base64(nonce||ciphertext||tag)。
// 每次加密使用全新随机 nonce，认证标签防篡改。
func (c *Cipher) Encrypt(plaintext string) (string, error) {
	if !c.Available() {
		return "", errors.New("主密钥缺失，无法加密")
	}
	block, err := aes.NewCipher(c.key[:])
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
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt 解密 base64 密文。密钥缺失、格式损坏、认证失败均返回错误，
// 调用方（导出）应将该单元格填写为 [无法解密]。
func (c *Cipher) Decrypt(encoded string) (string, error) {
	if !c.Available() {
		return "", errors.New("主密钥缺失，无法解密")
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("密文格式非法: %w", err)
	}
	block, err := aes.NewCipher(c.key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns+gcm.Overhead() {
		return "", errors.New("密文长度非法")
	}
	plain, err := gcm.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", errors.New("解密失败：主密钥不匹配或密文已损坏")
	}
	return string(plain), nil
}

// HashPassword 生成 bcrypt 哈希（登录唯一凭证）。
func HashPassword(pw string) (string, error) {
	if err := ValidatePassword(pw); err != nil {
		return "", err
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcryptCost)
	if err != nil {
		return "", err
	}
	return string(h), nil
}

// CheckPassword 常量时间比较 bcrypt 哈希。登录只走这里，绝不读取 encrypted_password。
func CheckPassword(hash, pw string) bool {
	if hash == "" || pw == "" {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) == nil
}

// IsBcryptHash 校验字符串是否为合法 bcrypt 哈希（CSV 导入校验用）。
func IsBcryptHash(s string) bool { return bcryptRe.MatchString(s) }

// ValidatePassword 密码策略：6~72 字节（bcrypt 输入上限 72 字节）。
func ValidatePassword(pw string) error {
	if len(pw) < 6 {
		return errors.New("密码长度至少 6 位")
	}
	if len(pw) > 72 {
		return errors.New("密码长度不能超过 72 字节")
	}
	return nil
}
