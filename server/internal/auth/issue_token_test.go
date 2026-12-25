package auth

import (
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// Each test owns a Redis process; never write to the developer's database.
func newTestRedis(t *testing.T) *redis.Client {
	t.Helper()
	bin, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server not installed")
	}
	dir := t.TempDir()
	socket := filepath.Join(dir, "redis.sock")
	cmd := exec.Command(bin, "--port", "0", "--unixsocket", socket, "--save", "", "--appendonly", "no")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	rdb := redis.NewClient(&redis.Options{Network: "unix", Addr: socket, MaxRetries: -1})
	t.Cleanup(func() { _ = rdb.Close() })
	deadline := time.Now().Add(3 * time.Second)
	for {
		if err := rdb.Ping(t.Context()).Err(); err == nil {
			return rdb
		} else if time.Now().After(deadline) {
			t.Fatalf("starting test Redis: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestIssueTokenReplacesDigestWithExpiry(t *testing.T) {
	rdb := newTestRedis(t)
	ctx := t.Context()
	const key = "auth:token:4294967297"
	var previous string
	for i := 1; i <= 2; i++ {
		start := time.Now()
		token, err := IssueToken(ctx, 4294967297, rdb)
		if err != nil {
			t.Fatal(err)
		}
		if len(token) != 64 || token == previous {
			t.Fatalf("issue %d: expected a fresh 64-character token", i)
		}
		got, err := rdb.Get(ctx, key).Result()
		if err != nil {
			t.Fatal(err)
		}
		if got != tokenDigest(token) {
			t.Fatalf("issue %d: Redis must store the current token's digest", i)
		}
		ttl, err := rdb.PTTL(ctx, key).Result()
		if err != nil {
			t.Fatal(err)
		}
		if ttl > 24*time.Hour || ttl < 24*time.Hour-time.Since(start)-time.Second {
			t.Fatalf("issue %d: TTL = %v, want 24h", i, ttl)
		}
		if i == 1 {
			if err := rdb.Expire(ctx, key, time.Minute).Err(); err != nil {
				t.Fatal(err)
			}
		}
		previous = token
	}
}

func TestIssueTokenWriteFailure(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Network: "unix", Addr: filepath.Join(t.TempDir(), "missing.sock"), MaxRetries: -1})
	t.Cleanup(func() { _ = rdb.Close() })
	token, err := IssueToken(t.Context(), 1001, rdb)
	if err == nil || token != "" {
		t.Fatal("failed Redis write must return an empty token and an error")
	}
}
