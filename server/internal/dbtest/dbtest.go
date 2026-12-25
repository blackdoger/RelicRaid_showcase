// Package dbtest 是数据库测试共用的辅助函数，只给测试 import（store 的测试、raid 的集成测试）。
// 不放进 _test.go：别的包看不到 _test.go 文件（与 net/http/httptest 同理）。
// 不 import store：store 自己的测试也用它，会成环；解析连接串的函数由调用方传入（Open 的 parse）。
package dbtest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"os"
	"path/filepath"
	"relicraid/internal/drop"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// lockName 是测试库的全局锁。go test ./... 会让多个包的测试进程同时跑，
// 它们共用一个测试库、每次都清表，不排队就会互相删数据。
const lockName = "relicraid_test_db"

// Open 连上 RELICRAID_TEST_DSN 指向的测试库：拿到测试库全局锁，按 db/schema.sql 建表（IF NOT EXISTS），再清空四张表。
// 变量没设时跳过。parse 传 store.DBConfig，与生产同一份超时设置。只用于测试库：每次调用都会删光数据。
// 锁在测试结束（t.Cleanup）时释放，所以同一时刻全机器只有一个测试在用测试库。
func Open(t testing.TB, parse func(dsn string) (*mysql.Config, error)) *sql.DB {
	t.Helper()
	dsn := os.Getenv("RELICRAID_TEST_DSN")
	if dsn == "" {
		t.Skip("RELICRAID_TEST_DSN 未设置，跳过（需要 MySQL 测试库）")
	}
	cfg, err := parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(connector)
	t.Cleanup(func() { db.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("连不上测试库: %v", err)
	}
	var name string
	if err := db.QueryRow("SELECT DATABASE()").Scan(&name); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(name, "_test") {
		t.Fatalf("RELICRAID_TEST_DSN 指向的库是 %q，不是测试库（库名应以 _test 结尾）；拒绝清表", name)
	}
	lock(t, connector)
	schema, err := os.ReadFile(schemaPath(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range strings.Split(string(schema), ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("执行 schema.sql 出错: %v\n语句：%s", err, stmt)
		}
	}
	for _, table := range []string{"relics", "claims", "players", "dungeon_runs"} {
		if _, err := db.Exec("TRUNCATE TABLE " + table); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

// lock 用 MySQL 的 GET_LOCK 拿测试库全局锁。GET_LOCK 属于会话（连接），所以占住一条连接直到测试结束。
// 这条连接来自单独的连接池，不占调用方 db 的名额（有测试把 db 限成 1 条连接）。
func lock(t testing.TB, connector driver.Connector) {
	t.Helper()
	pool := sql.OpenDB(connector)
	t.Cleanup(func() { pool.Close() })
	conn, err := pool.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got sql.NullInt64
	if err := conn.QueryRowContext(context.Background(), "SELECT GET_LOCK(?, 60)", lockName).Scan(&got); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	if !got.Valid || got.Int64 != 1 {
		conn.Close()
		t.Fatalf("60 秒内没拿到测试库锁 %q（别的测试进程一直占着？）", lockName)
	}
	t.Cleanup(func() {
		conn.ExecContext(context.Background(), "SELECT RELEASE_LOCK(?)", lockName)
		conn.Close()
	})
}

// schemaPath 按本文件的位置找仓库根目录的 db/schema.sql，与调用方测试在哪个目录无关。
func schemaPath(t testing.TB) string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller 拿不到 dbtest.go 的路径")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "db", "schema.sql")
}

// Count 执行一条 SELECT COUNT(*) 并返回结果。
func Count(t testing.TB, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// Pity 读 players 表里这个玩家的保底计数。
func Pity(t testing.TB, db *sql.DB, playerID int) int {
	t.Helper()
	var pity int
	if err := db.QueryRow("SELECT pity FROM players WHERE player_id = ?", playerID).Scan(&pity); err != nil {
		t.Fatalf("读 players(%d).pity: %v", playerID, err)
	}
	return pity
}

// ExpectedClaim 按掉落规则从 pity 起连抽 3 件：金清零、否则 +1。返回 3 件与抽完后的 pity。
// 测试用它独立算出"应该得到什么"，再与结算写进库里的对照。
func ExpectedClaim(seed [16]byte, playerID, pity int) ([]drop.Relic, int) {
	relics := make([]drop.Relic, 0, drop.RelicsPerClaim)
	for i := 0; i < drop.RelicsPerClaim; i++ {
		r := drop.Draw(seed, playerID, drop.RuleVersion, i, pity)
		if r.Quality == drop.QualityGold {
			pity = 0
		} else {
			pity++
		}
		relics = append(relics, r)
	}
	return relics, pity
}
