package crypto

import (
	"encoding/base64"
	"strings"
	"testing"
)

// testKey 恰好 26 位英文字母，符合主密钥格式。
const testKey = "abcdefghijklmnopqrstuvwxyz"

func TestCipherAvailable(t *testing.T) {
	if !NewCipher(testKey).Available() {
		t.Fatal("有效主密钥应可用")
	}
	if NewCipher("").Available() {
		t.Fatal("空主密钥必须不可用（解密导出禁用前提）")
	}
	var nilCipher *Cipher
	if nilCipher.Available() {
		t.Fatal("nil Cipher 必须不可用")
	}
}

func TestCipherRoundTrip(t *testing.T) {
	c := NewCipher(testKey)
	plain := "密码Secret123!@#"
	ct1, err := c.Encrypt(plain)
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	ct2, _ := c.Encrypt(plain)
	if ct1 == ct2 {
		t.Fatal("两次加密应使用不同随机 nonce，密文不应相同")
	}
	got, err := c.Decrypt(ct1)
	if err != nil {
		t.Fatalf("解密失败: %v", err)
	}
	if got != plain {
		t.Fatalf("解密结果不匹配: got %q want %q", got, plain)
	}
}

func TestCipherWrongKey(t *testing.T) {
	ct, err := NewCipher(testKey).Encrypt("secret123")
	if err != nil {
		t.Fatal(err)
	}
	other := NewCipher("ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	if _, err := other.Decrypt(ct); err == nil {
		t.Fatal("错误主密钥解密必须失败（GCM 认证）")
	}
}

func TestCipherTamperAndBadInput(t *testing.T) {
	c := NewCipher(testKey)
	ct, err := c.Encrypt("secret123")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(ct)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 0xFF // 篡改认证标签
	if _, err := c.Decrypt(base64.StdEncoding.EncodeToString(raw)); err == nil {
		t.Fatal("篡改密文必须解密失败")
	}
	if _, err := c.Decrypt("!!!不是base64!!!"); err == nil {
		t.Fatal("非法 base64 必须报错")
	}
	if _, err := c.Decrypt("AAAA"); err == nil {
		t.Fatal("过短密文必须报错")
	}
}

func TestCipherUnavailableErrors(t *testing.T) {
	c := NewCipher("")
	if _, err := c.Encrypt("x"); err == nil {
		t.Fatal("密钥缺失时加密必须报错")
	}
	if _, err := c.Decrypt("AAAA"); err == nil {
		t.Fatal("密钥缺失时解密必须报错")
	}
}

func TestBcryptHashAndCheck(t *testing.T) {
	h, err := HashPassword("secret123")
	if err != nil {
		t.Fatalf("哈希失败: %v", err)
	}
	if !IsBcryptHash(h) {
		t.Fatalf("生成的哈希应符合 bcrypt 格式: %s", h)
	}
	if !strings.HasPrefix(h, "$2a$12$") {
		t.Fatalf("应使用 cost=12 的 bcrypt: %s", h)
	}
	if !CheckPassword(h, "secret123") {
		t.Fatal("正确密码应校验通过")
	}
	if CheckPassword(h, "wrong-password") {
		t.Fatal("错误密码必须校验失败")
	}
	if CheckPassword("", "secret123") || CheckPassword(h, "") {
		t.Fatal("空哈希/空密码必须校验失败")
	}
}

func TestValidatePasswordBounds(t *testing.T) {
	cases := []struct {
		pw   string
		want bool // true=应通过
	}{
		{"", false},
		{"12345", false},
		{"123456", true},
		{strings.Repeat("a", 72), true},
		{strings.Repeat("a", 73), false},
	}
	for _, c := range cases {
		err := ValidatePassword(c.pw)
		if (err == nil) != c.want {
			t.Fatalf("ValidatePassword(%d字节) = %v, want ok=%v", len(c.pw), err, c.want)
		}
	}
}

func TestIsBcryptHash(t *testing.T) {
	// 合法格式样例（cost=10，53 位摘要）
	valid := "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
	if !IsBcryptHash(valid) {
		t.Fatal("合法 bcrypt 哈希应通过格式校验")
	}
	bad := []string{
		"",
		"plaintext-password",
		"$2a$10$tooshort",
		"$2x$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy",
		valid + "extra",
	}
	for _, s := range bad {
		if IsBcryptHash(s) {
			t.Fatalf("非法哈希不应通过: %q", s)
		}
	}
}
