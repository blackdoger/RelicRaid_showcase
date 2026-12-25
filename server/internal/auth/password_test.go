package auth

import (
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestPassword(t *testing.T) {
	password := strings.Repeat("密", 24) // UTF-8 恰好 72 字节
	hash, err := HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	if cost, err := bcrypt.Cost([]byte(hash)); err != nil || cost != bcrypt.DefaultCost {
		t.Fatalf("cost=%d err=%v", cost, err)
	}
	if err := VerifyPassword(hash, password); err != nil {
		t.Fatalf("正确密码被拒绝: %v", err)
	}
	if err := VerifyPassword(hash, "wrong"); !errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
		t.Fatalf("密码不匹配时返回了 %v", err)
	}
	other, err := HashPassword(password)
	if err != nil || other == hash {
		t.Fatalf("再次哈希应使用新盐: err=%v", err)
	}
}

func TestPasswordTooLong(t *testing.T) {
	hash, err := HashPassword(strings.Repeat("密", 24) + "a")
	if hash != "" || !errors.Is(err, bcrypt.ErrPasswordTooLong) {
		t.Fatalf("73 字节应返回空哈希和 ErrPasswordTooLong，实际 err=%v", err)
	}
}

func TestVerifyMalformedHash(t *testing.T) {
	if err := VerifyPassword("bad", "example"); !errors.Is(err, bcrypt.ErrHashTooShort) {
		t.Fatalf("过短哈希应返回 ErrHashTooShort，实际 err=%v", err)
	}
}
