// Command seed prepares bot accounts in a dedicated *_loadtest database.
// Set RELICRAID_LOADTEST_DSN and RELICRAID_SEED_PASSWORD before running it.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"relicraid/internal/auth"
)

func main() {
	count := flag.Int("count", 100, "目标账号数，从 bot_0001 开始；不会删除已有账号")
	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*count, os.Getenv("RELICRAID_SEED_PASSWORD"), os.Getenv("RELICRAID_LOADTEST_DSN")); err != nil {
		log.Fatal(err)
	}
}

func run(count int, password, dsn string) error {
	if count <= 0 || !auth.ValidateUsername(fmt.Sprintf("bot_%04d", count)) {
		return errors.New("-count 必须为正，且生成的用户名不能超过 15 字节")
	}
	if !auth.ValidatePassword(password) {
		return errors.New("RELICRAID_SEED_PASSWORD 需要 8–15 个可打印 ASCII 字符，含字母和数字")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil || !strings.HasSuffix(cfg.DBName, "_loadtest") {
		return errors.New("RELICRAID_LOADTEST_DSN 必须指向以 _loadtest 结尾的独立压测库")
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return errors.New("无法初始化 MySQL 连接，请检查 RELICRAID_LOADTEST_DSN")
	}
	db := sql.OpenDB(connector)
	defer db.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var name string
	if err := db.QueryRowContext(check, "SELECT DATABASE()").Scan(&name); err != nil {
		return fmt.Errorf("检查压测库: %w", err)
	}
	if name != cfg.DBName {
		return errors.New("实际数据库与配置不一致，拒绝写入")
	}

	// 仅压测账号共用哈希；登录时仍逐次执行 bcrypt 验证。
	hash, err := auth.HashPassword(password)
	if err != nil {
		return fmt.Errorf("生成测试密码哈希: %w", err)
	}
	created, reused, failed := 0, 0, 0
	defer func() {
		fmt.Printf("目标=%d 新增=%d 复用=%d 失败=%d 未处理=%d\n", count, created, reused, failed, count-created-reused-failed)
	}()
	for i := 1; i <= count; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		username := fmt.Sprintf("bot_%04d", i)
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err := auth.CreateAccount(attempt, db, username, hash)
		cancel()
		switch {
		case err == nil:
			created++
		case errors.Is(err, auth.ErrUserNameTaken):
			reused++
		default:
			failed++
			return fmt.Errorf("创建 %s 失败，已停止，可修复后重跑: %w", username, err)
		}
	}
	return nil
}
