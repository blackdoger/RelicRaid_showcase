package auth

import (
	"encoding/hex"
	"errors"
	"testing"
)

func TestGenerateTokenFormat(t *testing.T) {
	token := generateToken()
	if len(token) != 64 {
		t.Fatalf("token length = %d, want 64", len(token))
	}
	decoded, err := hex.DecodeString(token)
	if err != nil {
		t.Fatal("token is not hexadecimal")
	}
	if hex.EncodeToString(decoded) != token {
		t.Fatal("token must use lowercase hex")
	}
}

func TestGenerateTokenDifferent(t *testing.T) {
	token1 := generateToken()
	token2 := generateToken()
	if token1 == token2 {
		t.Fatal("tokens must be different")
	}
}

func TestTokenDigestKnownValue(t *testing.T) {
	// SHA-256 of the text "abc", without a trailing newline.
	const want = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got := tokenDigest("abc"); got != want {
		t.Fatalf("tokenDigest(abc) = %q, want %q", got, want)
	}
}
func TestTokenDigestDeterministic(t *testing.T) {
	token := generateToken()
	sum1 := tokenDigest(token)
	sum2 := tokenDigest(token)
	if sum1 != sum2 {
		t.Fatalf("sum of token must be the same")
	}
}

func TestIssueTokenInvalidatesOldToken(t *testing.T) {
	ctx := t.Context()
	rdb := newTestRedis(t)
	const playerID int64 = 1001

	first, err := IssueToken(ctx, playerID, rdb)
	if err != nil {
		t.Fatalf("first issue: %v", err)
	}
	if err := VerifyToken(ctx, first, rdb, playerID); err != nil {
		t.Fatalf("first token before reissue: %v", err)
	}

	second, err := IssueToken(ctx, playerID, rdb)
	if err != nil {
		t.Fatalf("second issue: %v", err)
	}
	if err := VerifyToken(ctx, first, rdb, playerID); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("first token after reissue: got %v, want ErrInvalidToken", err)
	}
	if err := VerifyToken(ctx, second, rdb, playerID); err != nil {
		t.Fatalf("second token after reissue: %v", err)
	}
}
