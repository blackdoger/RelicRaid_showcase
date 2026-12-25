package store

import (
	"context"
	"database/sql"
	"errors"
	"relicraid/internal/dbtest"
	"relicraid/internal/drop"
	"relicraid/internal/raid"
	"slices"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// settleClaimTx 在调用方给的事务里做 ⓪–⑥，不 Begin、不 Commit、不 Rollback。
// 时间都用 UTC、精确到毫秒：DATETIME(3) 只存毫秒，驱动 parseTime=true 时按 UTC 读写。
var (
	settleStart  = time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	settleFinish = time.Date(2026, 11, 18, 12, 2, 30, 500_000_000, time.UTC)
	settleClaim  = time.Date(2026, 11, 18, 12, 2, 41, 123_000_000, time.UTC)
)

func newClaimRequest(runID int64, playerID int, seed [16]byte) raid.ClaimRequest {
	return raid.ClaimRequest{
		RunID:      runID,
		RoomID:     "room_7",
		Seed:       seed,
		PlayerID:   playerID,
		StartedAt:  settleStart,
		FinishedAt: settleFinish,
		ClaimedAt:  settleClaim,
	}
}

// settleCommitted 开事务、调 settleClaimTx、出错回滚、成功提交。测试用，不用于生产环境。
func settleCommitted(t *testing.T, db *sql.DB, req raid.ClaimRequest) ([]drop.Relic, error) {
	t.Helper()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	relics, err := settleClaimTx(ctx, tx, req)
	if err != nil {
		tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	return relics, nil
}

func testErrIs1062(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1062
}

// 新玩家（库里没有 players 行）第一次领奖：四张表各写什么。
func TestSettleClaimNewPlayer(t *testing.T) {
	db := dbtest.Open(t, DBConfig)
	req := newClaimRequest(7001, 1001, testSeed)
	got, err := settleCommitted(t, db, req)
	if err != nil {
		t.Fatalf("settleClaimTx: %v", err)
	}
	want, wantPity := dbtest.ExpectedClaim(testSeed, 1001, 0)
	if !slices.Equal(got, want) {
		t.Fatalf("返回的圣遗物 %v，want %v（从 pity 0 起连抽 3 件）", got, want)
	}

	if p := dbtest.Pity(t, db, 1001); p != wantPity {
		t.Errorf("players.pity = %d，want %d", p, wantPity)
	}

	var pityBefore int
	var claimedAt time.Time
	err = db.QueryRow("SELECT pity_before, claimed_at FROM claims WHERE run_id = ? AND player_id = ?", 7001, 1001).Scan(&pityBefore, &claimedAt)
	if err != nil {
		t.Fatalf("读 claims: %v", err)
	}
	if pityBefore != 0 {
		t.Errorf("claims.pity_before = %d，want 0", pityBefore)
	}
	if !claimedAt.Equal(settleClaim) {
		t.Errorf("claims.claimed_at = %v，want %v（用请求里的 claimedAt，不用 NOW()）", claimedAt, settleClaim)
	}

	var roomID, result string
	var seed []byte
	var ruleVersion int
	var startedAt, finishedAt time.Time
	err = db.QueryRow("SELECT room_id, seed, rule_version, started_at, finished_at, result FROM dungeon_runs WHERE run_id = ?", 7001).
		Scan(&roomID, &seed, &ruleVersion, &startedAt, &finishedAt, &result)
	if err != nil {
		t.Fatalf("读 dungeon_runs: %v", err)
	}
	if roomID != "room_7" || !slices.Equal(seed, testSeed[:]) || ruleVersion != drop.RuleVersion || result != "cleared" {
		t.Errorf("dungeon_runs = (%q, %x, %d, %q)，want (room_7, %x, %d, cleared)", roomID, seed, ruleVersion, result, testSeed, drop.RuleVersion)
	}
	if !startedAt.Equal(settleStart) || !finishedAt.Equal(settleFinish) {
		t.Errorf("dungeon_runs started_at/finished_at = %v / %v，want %v / %v", startedAt, finishedAt, settleStart, settleFinish)
	}

	rows, err := db.Query("SELECT idx, quality, part FROM relics WHERE run_id = ? AND player_id = ? ORDER BY idx", 7001, 1001)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var idx int
		var quality, part string
		if err := rows.Scan(&idx, &quality, &part); err != nil {
			t.Fatal(err)
		}
		if n >= len(want) {
			t.Fatalf("relics 多于 %d 行", len(want))
		}
		if idx != n {
			t.Errorf("relics 第 %d 行 idx = %d，want %d（idx 就是 drop.Draw 的 index，从 0 起；重放时拿它重算这一件）", n, idx, n)
		}
		if quality != drop.QualityName(want[n].Quality) || part != drop.PartName(want[n].Part) {
			t.Errorf("relics 第 %d 行 = (%q, %q)，want (%q, %q)（存协议名，不存数字）",
				n, quality, part, drop.QualityName(want[n].Quality), drop.PartName(want[n].Part))
		}
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n != drop.RelicsPerClaim {
		t.Errorf("relics 有 %d 行，want %d", n, drop.RelicsPerClaim)
	}
}

// 老玩家：pity 从库里读，不是从 0 起。28 → 第 1 件（idx 0）不强制；没出金则第 2 件是第 30 件，必金。
func TestSettleClaimUsesStoredPity(t *testing.T) {
	db := dbtest.Open(t, DBConfig)
	if _, err := db.Exec("INSERT INTO players (player_id, pity) VALUES (1001, 28)"); err != nil {
		t.Fatal(err)
	}
	got, err := settleCommitted(t, db, newClaimRequest(7001, 1001, testSeed))
	if err != nil {
		t.Fatalf("settleClaimTx: %v", err)
	}
	want, wantPity := dbtest.ExpectedClaim(testSeed, 1001, 28)
	if !slices.Equal(got, want) {
		t.Fatalf("返回的圣遗物 %v，want %v（从库里的 pity 28 起抽）", got, want)
	}
	if got[0].Quality != drop.QualityGold && got[1].Quality != drop.QualityGold {
		t.Fatalf("pity 28 起抽，前两件里必有金；得到 %v", got)
	}
	if p := dbtest.Pity(t, db, 1001); p != wantPity {
		t.Errorf("players.pity = %d，want %d", p, wantPity)
	}
	if pb := dbtest.Count(t, db, "SELECT pity_before FROM claims WHERE run_id = 7001 AND player_id = 1001"); pb != 28 {
		t.Errorf("claims.pity_before = %d，want 28（这次结算开始时读到的值）", pb)
	}
}

// 同一局两个玩家：dungeon_runs 只有一行，第二个人不能因为它报错。
func TestSettleClaimTwoPlayersSameRun(t *testing.T) {
	db := dbtest.Open(t, DBConfig)
	if _, err := settleCommitted(t, db, newClaimRequest(7001, 1001, testSeed)); err != nil {
		t.Fatalf("玩家 1001: %v", err)
	}
	got, err := settleCommitted(t, db, newClaimRequest(7001, 1002, testSeed))
	if err != nil {
		t.Fatalf("同一局第二个玩家领奖出错: %v（dungeon_runs 要用 ON DUPLICATE KEY UPDATE）", err)
	}
	if want, _ := dbtest.ExpectedClaim(testSeed, 1002, 0); !slices.Equal(got, want) {
		t.Errorf("玩家 1002 得到 %v，want %v", got, want)
	}
	if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM dungeon_runs"); n != 1 {
		t.Errorf("dungeon_runs 有 %d 行，want 1", n)
	}
	if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM claims WHERE run_id = 7001"); n != 2 {
		t.Errorf("claims 有 %d 行，want 2", n)
	}
	if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM relics WHERE run_id = 7001"); n != 2*drop.RelicsPerClaim {
		t.Errorf("relics 有 %d 行，want %d", n, 2*drop.RelicsPerClaim)
	}
}

// 同一局同一人第二次结算：claims 主键撞 1062，错误原样返回（不吞掉、不包成别的），由 settleOnce 回读已提交的结果。
func TestSettleClaimDuplicateReturns1062(t *testing.T) {
	db := dbtest.Open(t, DBConfig)
	if _, err := settleCommitted(t, db, newClaimRequest(7001, 1001, testSeed)); err != nil {
		t.Fatal(err)
	}
	pityAfterFirst := dbtest.Pity(t, db, 1001)
	_, err := settleCommitted(t, db, newClaimRequest(7001, 1001, testSeed))
	if err == nil {
		t.Fatal("同一局同一人第二次结算没有报错")
	}
	if !testErrIs1062(err) {
		t.Fatalf("错误 %v 不是 1062；用 %%w 包装或原样返回，errors.As 才找得到 *mysql.MySQLError", err)
	}
	if p := dbtest.Pity(t, db, 1001); p != pityAfterFirst {
		t.Errorf("重复结算后 pity = %d，want 不变 %d", p, pityAfterFirst)
	}
	if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM relics"); n != drop.RelicsPerClaim {
		t.Errorf("relics 有 %d 行，want %d（重复结算不能多发）", n, drop.RelicsPerClaim)
	}
}

// settleClaimTx 自己不提交：调用方回滚后，四张表都和没发生过一样（包括第 ⓪ 步插入的新玩家行）。
func TestSettleClaimRollbackLeavesNothing(t *testing.T) {
	db := dbtest.Open(t, DBConfig)
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settleClaimTx(ctx, tx, newClaimRequest(7001, 1001, testSeed)); err != nil {
		tx.Rollback()
		t.Fatalf("settleClaimTx: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback 出错: %v（settleClaimTx 里是不是自己 Commit 了？）", err)
	}
	for _, table := range []string{"players", "claims", "dungeon_runs", "relics"} {
		if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM "+table); n != 0 {
			t.Errorf("回滚后 %s 还有 %d 行（是不是用了 db 而不是 tx？）", table, n)
		}
	}
}

// 跨局累计：第二局的 pity_before 就是第一局抽完后的 pity。
func TestSettleClaimPityCarriesAcrossRuns(t *testing.T) {
	db := dbtest.Open(t, DBConfig)
	if _, err := settleCommitted(t, db, newClaimRequest(7001, 1001, testSeed)); err != nil {
		t.Fatal(err)
	}
	_, pityAfterFirst := dbtest.ExpectedClaim(testSeed, 1001, 0)
	got, err := settleCommitted(t, db, newClaimRequest(7002, 1001, otherSeed))
	if err != nil {
		t.Fatal(err)
	}
	want, wantPity := dbtest.ExpectedClaim(otherSeed, 1001, pityAfterFirst)
	if !slices.Equal(got, want) {
		t.Errorf("第二局得到 %v，want %v（从第一局留下的 pity %d 起抽）", got, want, pityAfterFirst)
	}
	if pb := dbtest.Count(t, db, "SELECT pity_before FROM claims WHERE run_id = 7002 AND player_id = 1001"); pb != pityAfterFirst {
		t.Errorf("第二局 pity_before = %d，want %d", pb, pityAfterFirst)
	}
	if p := dbtest.Pity(t, db, 1001); p != wantPity {
		t.Errorf("players.pity = %d，want %d", p, wantPity)
	}
}

// 同一玩家、不同局的两个结算同时进行（问题 5 的情景）：第二个必须等第一个提交，然后从第一个写回的 pity 起抽。
// 先让 T1 做完 settleClaimTx 但不提交（锁还在），再在另一个 G 里开 T2；T2 应当卡住，T1 提交后才继续。
func TestSettleClaimConcurrentRunsDoNotLoseUpdate(t *testing.T) {
	db := dbtest.Open(t, DBConfig)
	if _, err := db.Exec("INSERT INTO players (player_id, pity) VALUES (1001, 5)"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tx1, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settleClaimTx(ctx, tx1, newClaimRequest(7001, 1001, testSeed)); err != nil {
		tx1.Rollback()
		t.Fatal(err)
	}

	type result struct {
		relics []drop.Relic
		err    error
	}
	done := make(chan result, 1)
	go func() {
		tx2, err := db.BeginTx(ctx, nil)
		if err != nil {
			done <- result{err: err}
			return
		}
		relics, err := settleClaimTx(ctx, tx2, newClaimRequest(7002, 1001, otherSeed))
		if err != nil {
			tx2.Rollback()
			done <- result{err: err}
			return
		}
		done <- result{relics, tx2.Commit()}
	}()

	select {
	case r := <-done:
		tx1.Rollback()
		t.Fatalf("T1 还没提交，T2 就结算完了（err=%v）：T2 没有等 players 行上的锁", r.err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx1.Commit(); err != nil {
		t.Fatal(err)
	}
	var r result
	select {
	case r = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("T1 提交后 T2 5 秒内没有完成")
	}
	if r.err != nil {
		t.Fatalf("T2: %v", r.err)
	}

	_, pityAfterT1 := dbtest.ExpectedClaim(testSeed, 1001, 5)
	want, wantPity := dbtest.ExpectedClaim(otherSeed, 1001, pityAfterT1)
	if !slices.Equal(r.relics, want) {
		t.Errorf("T2 得到 %v，want %v（应从 T1 写回的 pity %d 起抽，不是旧值 5）", r.relics, want, pityAfterT1)
	}
	if pb := dbtest.Count(t, db, "SELECT pity_before FROM claims WHERE run_id = 7002"); pb != pityAfterT1 {
		t.Errorf("T2 的 pity_before = %d，want %d", pb, pityAfterT1)
	}
	if p := dbtest.Pity(t, db, 1001); p != wantPity {
		t.Errorf("最终 pity = %d，want %d（丢失更新）", p, wantPity)
	}
}

// ctx 要一路传给每条语句：已经取消的 ctx 下，settleClaimTx 必须返回错误，而不是照常写完。
func TestSettleClaimHonorsContext(t *testing.T) {
	db := dbtest.Open(t, DBConfig)
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := settleClaimTx(ctx, tx, newClaimRequest(7001, 1001, testSeed)); err == nil {
		t.Fatal("ctx 已取消，settleClaimTx 仍然返回成功：语句要用 ExecContext / QueryRowContext 并传入 ctx")
	}
}
