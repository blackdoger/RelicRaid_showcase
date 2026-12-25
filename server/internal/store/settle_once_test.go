package store

import (
	"context"
	"relicraid/internal/dbtest"
	"relicraid/internal/drop"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// settleOnce(ctx, db, req) 自己开事务、调 settleClaimTx、提交。
// claims 撞 1062 = 这一局这个人已经领过：撤销本次事务，从库里读出已有的 3 件，按成功返回。
// 读出来不是完整的 3 件，说明数据不对（或 1062 来自别处），返回错误，不能当成功。

func TestSettleOnceCommits(t *testing.T) {
	db := dbtest.Open(t, DBConfig)
	got, err := settleOnce(context.Background(), db, newClaimRequest(7001, 1001, testSeed))
	if err != nil {
		t.Fatalf("settleOnce: %v", err)
	}
	want, wantPity := dbtest.ExpectedClaim(testSeed, 1001, 0)
	if !slices.Equal(got, want) {
		t.Errorf("返回 %v，want %v", got, want)
	}
	// 用 db 另开连接读：读得到说明已经提交。
	if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM relics WHERE run_id = 7001 AND player_id = 1001"); n != drop.RelicsPerClaim {
		t.Errorf("提交后 relics 有 %d 行，want %d（忘了 Commit？）", n, drop.RelicsPerClaim)
	}
	if p := dbtest.Pity(t, db, 1001); p != wantPity {
		t.Errorf("players.pity = %d，want %d", p, wantPity)
	}
}

// 超时重试 / 服务器重启后再点：同一个请求第二次到达，按成功返回第一次的结果，库里仍只有一份。
func TestSettleOnceDuplicateReturnsExisting(t *testing.T) {
	db := dbtest.Open(t, DBConfig)
	req := newClaimRequest(7001, 1001, testSeed)
	first, err := settleOnce(context.Background(), db, req)
	if err != nil {
		t.Fatal(err)
	}
	pity := dbtest.Pity(t, db, 1001)
	second, err := settleOnce(context.Background(), db, req)
	if err != nil {
		t.Fatalf("重复结算返回错误 %v，want 按成功返回已有结果", err)
	}
	if !slices.Equal(second, first) {
		t.Errorf("重复结算返回 %v，want 第一次的 %v（按 idx 顺序读出）", second, first)
	}
	if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM relics"); n != drop.RelicsPerClaim {
		t.Errorf("relics 有 %d 行，want %d", n, drop.RelicsPerClaim)
	}
	if p := dbtest.Pity(t, db, 1001); p != pity {
		t.Errorf("重复结算后 pity = %d，want 不变 %d", p, pity)
	}
}

// 有 claims 行却没有 relics：数据不一致，不能回复"领到了 0 件"。
func TestSettleOnceDuplicateWithoutRelicsIsError(t *testing.T) {
	db := dbtest.Open(t, DBConfig)
	if _, err := db.Exec("INSERT INTO claims (run_id, player_id, claimed_at, pity_before) VALUES (7001, 1001, ?, 0)", settleClaim); err != nil {
		t.Fatal(err)
	}
	got, err := settleOnce(context.Background(), db, newClaimRequest(7001, 1001, testSeed))
	if err == nil {
		t.Fatalf("库里只有 claims、没有 relics，settleOnce 却返回成功（%v）；读出的不是 %d 件要返回错误", got, drop.RelicsPerClaim)
	}
}

// 事务中途出错（这里让 relics 的唯一约束在第 2 件上撞车）：整个事务撤销，claims 和 pity 都不留下；
// 这个 1062 不是"已领"——读回来不是完整的 3 件，必须返回错误。
func TestSettleOnceMidwayFailureRollsBack(t *testing.T) {
	db := dbtest.Open(t, DBConfig)
	if _, err := db.Exec("INSERT INTO players (player_id, pity) VALUES (1001, 7)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO relics (player_id, run_id, idx, quality, part) VALUES (1001, 7001, 1, 'white', 'flower')"); err != nil {
		t.Fatal(err)
	}
	if _, err := settleOnce(context.Background(), db, newClaimRequest(7001, 1001, testSeed)); err == nil {
		t.Fatal("第 2 件插入撞了唯一约束，settleOnce 却返回成功")
	}
	if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM claims"); n != 0 {
		t.Errorf("出错后 claims 还有 %d 行，want 0（没有回滚）", n)
	}
	if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM dungeon_runs"); n != 0 {
		t.Errorf("出错后 dungeon_runs 还有 %d 行，want 0", n)
	}
	if p := dbtest.Pity(t, db, 1001); p != 7 {
		t.Errorf("出错后 pity = %d，want 不变 7", p)
	}
	if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM relics"); n != 1 {
		t.Errorf("relics 有 %d 行，want 只剩预先插入的 1 行", n)
	}
}

// 每条路径（成功、重复、出错）都要把连接还给连接池：事务要么 Commit 要么 Rollback。
// 连接池限成 1 条：漏还一次，后面的调用就会等到 ctx 超时。
// 也要求撞 1062 后**先撤销事务、再去读已有的 relics**：事务还占着唯一的连接时用 db 去读，会等自己。
func TestSettleOnceReleasesConnections(t *testing.T) {
	db := dbtest.Open(t, DBConfig)
	db.SetMaxOpenConns(1)
	req := newClaimRequest(7001, 1001, testSeed)
	for i := 0; i < 6; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, err := settleOnce(ctx, db, req) // 第 1 次成功，之后都是重复
		cancel()
		if err != nil {
			t.Fatalf("第 %d 次 settleOnce: %v（连接没还？）", i+1, err)
		}
	}
	if _, err := db.Exec("INSERT INTO claims (run_id, player_id, claimed_at, pity_before) VALUES (7002, 1001, ?, 0)", settleClaim); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, err := settleOnce(ctx, db, newClaimRequest(7002, 1001, testSeed)) // 出错路径
		cancel()
		if err == nil {
			t.Fatal("没有 relics 的重复结算应当报错")
		}
	}
	bad := newClaimRequest(7003, 1001, testSeed)
	bad.RoomID = strings.Repeat("x", 40) // 超过 VARCHAR(32)：第 ③ 句报 1406，不是 1062
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, err := settleOnce(ctx, db, bad)
		cancel()
		if err == nil {
			t.Fatal("room_id 超长应当报错")
		}
	}
	if inUse := db.Stats().InUse; inUse != 0 {
		t.Errorf("全部返回后仍有 %d 条连接在用（事务或 rows 没关）", inUse)
	}
}

// 问题 4 的情景：同一个请求的两次尝试同时到达。第二个在 claims 上等第一个提交，然后撞 1062，返回同一份结果。
func TestSettleOnceConcurrentDuplicate(t *testing.T) {
	db := dbtest.Open(t, DBConfig)
	req := newClaimRequest(7001, 1001, testSeed)
	var wg sync.WaitGroup
	results := make([][]drop.Relic, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			results[i], errs[i] = settleOnce(ctx, db, req)
		}()
	}
	wg.Wait()
	want, _ := dbtest.ExpectedClaim(testSeed, 1001, 0)
	for i := range 2 {
		if errs[i] != nil {
			t.Errorf("第 %d 个: %v", i, errs[i])
			continue
		}
		if !slices.Equal(results[i], want) {
			t.Errorf("第 %d 个返回 %v，want %v", i, results[i], want)
		}
	}
	if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM relics"); n != drop.RelicsPerClaim {
		t.Errorf("relics 有 %d 行，want %d", n, drop.RelicsPerClaim)
	}
}

// 不是 1062 的错误（这里是 room_id 超长，1406）：原样返回错误，事务撤销，前面几句写的都不留下。
func TestSettleOnceOtherErrorRollsBack(t *testing.T) {
	db := dbtest.Open(t, DBConfig)
	req := newClaimRequest(7001, 1001, testSeed)
	req.RoomID = strings.Repeat("x", 40)
	if _, err := settleOnce(context.Background(), db, req); err == nil {
		t.Fatal("room_id 超长，settleOnce 却返回成功")
	}
	for _, table := range []string{"players", "claims", "dungeon_runs", "relics"} {
		if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM "+table); n != 0 {
			t.Errorf("出错后 %s 还有 %d 行，want 0（没有回滚）", table, n)
		}
	}
}
