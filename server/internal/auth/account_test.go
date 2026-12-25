package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// 只操作本次生成的账号，不清空其他测试的游戏数据。
func accountFixture(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dsn := os.Getenv("RELICRAID_TEST_DSN")
	if dsn == "" {
		t.Skip("未设置 RELICRAID_TEST_DSN")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil || !strings.HasSuffix(cfg.DBName, "_test") {
		t.Fatal("需要有效的 _test 测试库连接")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	name := "auth_" + rand.Text()[:10]
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		if _, err := db.ExecContext(cleanup, "DELETE FROM accounts WHERE username = ?", name); err != nil {
			t.Errorf("清理测试账号: %v", err)
		}
	})
	return db, name
}

func TestCreateAccount(t *testing.T) {
	db, name := accountFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	hash := strings.Repeat("a", 60)
	id, err := CreateAccount(ctx, db, name, hash)
	if err != nil || id < 100000 {
		t.Fatalf("注册: id=%d err=%v", id, err)
	}
	duplicate, err := CreateAccount(ctx, db, name, strings.Repeat("b", 60))
	if duplicate != 0 || !errors.Is(err, ErrUserNameTaken) {
		t.Fatalf("重复注册: id=%d err=%v，期望 0 和 ErrUserNameTaken", duplicate, err)
	}
	t.Run("并发重复注册", func(t *testing.T) {
		var wg sync.WaitGroup
		defer wg.Wait()
		start := make(chan struct{})
		for range 8 {
			wg.Go(func() {
				<-start
				id, err := CreateAccount(ctx, db, name, hash)
				if id != 0 || !errors.Is(err, ErrUserNameTaken) {
					t.Errorf("并发重复注册: id=%d err=%v", id, err)
				}
			})
		}
		close(start)
	})
	var storedID int64
	var storedHash string
	if err := db.QueryRowContext(ctx, "SELECT player_id, password_hash FROM accounts WHERE username = ?", name).Scan(&storedID, &storedHash); err != nil {
		t.Fatal(err)
	}
	if storedID != id || storedHash != hash {
		t.Fatal("返回 ID 与落库值不符，或原密码哈希未保留")
	}
}

func TestCreateAccountCanceled(t *testing.T) {
	db, err := sql.Open("mysql", "unix(/dev/null)/unused_test")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if id, err := CreateAccount(ctx, db, "unused", "unused"); id != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("请求已取消: id=%d err=%v", id, err)
	}
}
