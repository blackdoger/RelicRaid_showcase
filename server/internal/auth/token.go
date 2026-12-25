package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

var ErrInvalidToken = errors.New("invalid token")

func tokenKey(playerID int64) string {
	return "auth:token:" + strconv.FormatInt(playerID, 10)
}
func generateToken() string {
	token := make([]byte, 32)
	rand.Read(token)
	return hex.EncodeToString(token)
}
func tokenDigest(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

func IssueToken(ctx context.Context, playerID int64, rdb *redis.Client) (string, error) {
	token := generateToken()
	sum := tokenDigest(token)
	err := rdb.Set(ctx, tokenKey(playerID), sum, 24*time.Hour).Err()
	if err != nil {
		log.Printf("redis set: %v", err)
		return "", err
	}
	return token, nil
}
func VerifyToken(ctx context.Context, token string, rdb *redis.Client, playerID int64) error {
	sum := tokenDigest(token)
	result, err := rdb.Get(ctx, tokenKey(playerID)).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return ErrInvalidToken
		}
		log.Printf("redis get: %v", err)
		return err
	}
	if sum != result {
		return ErrInvalidToken
	}
	return nil
}
func ParseCredentials(r *http.Request) (int64, string, error) {
	playerID := r.Header.Get("X-Player-ID")
	if playerID == "" {
		return 0, "", ErrInvalidToken
	}
	id, err := strconv.ParseInt(playerID, 10, 64)
	if err != nil || id <= 0 {
		return 0, "", ErrInvalidToken
	}
	token := r.Header.Get("Authorization")
	token, found := strings.CutPrefix(token, "Bearer ")
	if token == "" {
		return 0, "", ErrInvalidToken
	}
	if !found {
		return 0, "", ErrInvalidToken
	}
	return id, token, nil
}
