package raid

// 只在测试时编译：把包内测试辅助函数导出给 package raid_test（claim_db_e2e_test.go）。
// 那两个集成测试要 import store 拿真结算，而 store → raid，raid 自己的测试（package raid）import store 会成环；
// raid_test 是另一个包，可以同时 import raid 与 store。这里导出的名字不进 go doc，也不编进服务器。

import (
	"relicraid/internal/protocol"
	"testing"
	"time"
)

// ClaimRunID、ClaimSeed 是 StartClaimRoom 房间的 run_id 与种子，测试按它们查库、算期望遗物。
const ClaimRunID = 7001

var ClaimSeed = testSeed

// StartClaimRoom 启动一个已在领奖阶段的房间 G（见 startClaimRoom），players 全部在线，玩家 p 用连接 p；
// 结算换成 settle，开战/击杀时刻设为 fixedNow 前 2 分钟/10 秒（dungeon_runs 的 started_at/finished_at 要有值）。
func StartClaimRoom(t *testing.T, players []int, settle SettleFunc) (*Room, map[int]chan protocol.ResponseJson) {
	t.Helper()
	return startClaimRoom(t, players, players, newFakeSettle(), func(r *Room) {
		r.settle = settle
		r.runID = ClaimRunID
		r.fightStartedAt = fixedNow.Add(-2 * time.Minute)
		r.clearedAt = fixedNow.Add(-10 * time.Second)
	})
}

var (
	Claim          = claim
	NextClaimReply = nextClaimReply
	StopAsync      = stopAsync
)
