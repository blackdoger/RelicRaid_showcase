package store

import (
	"context"
	"database/sql"
	"relicraid/internal/drop"
	"relicraid/internal/raid"
	"time"

	"github.com/go-sql-driver/mysql"
)

// sqlTimeout 只兜 ctx 管不到的读写（如已发出的 COMMIT），必须比每次尝试的超时（defaultRetry.timeout）长。
const sqlTimeout = 4 * time.Second

// DBConfig 解析连接串，保留其中的部署信息（地址、账号、库名），读写超时由代码设为 sqlTimeout，
// 连接串里写了别的值也覆盖。连接串格式错时返回错误。
func DBConfig(dsn string) (*mysql.Config, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, err
	}
	cfg.ReadTimeout = sqlTimeout
	cfg.WriteTimeout = sqlTimeout
	return cfg, nil
}

// DBSettle 返回注入给房间的结算函数：把一次领奖写进 db，同一 run_id 与玩家重复结算返回已有遗物（幂等）；
// 失败按 defaultRetry 重试，全部失败返回包着 errClaimUnconfirmed 的错误。
// stopCtx 取消（停服）时，正在进行的尝试与重试等待立刻停止。
func DBSettle(stopCtx context.Context, db *sql.DB) raid.SettleFunc {
	settle := func(request raid.ClaimRequest) ([]drop.Relic, error) {
		attempt := func(ctx context.Context) ([]drop.Relic, error) {
			return settleOnce(ctx, db, request)
		}
		return settleWithRetry(stopCtx, defaultRetry, attempt)
	}
	return settle
}
