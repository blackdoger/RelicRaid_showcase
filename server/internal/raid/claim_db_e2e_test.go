package raid_test

import (
	"context"
	"reflect"
	"relicraid/internal/dbtest"
	"relicraid/internal/drop"
	"relicraid/internal/protocol"
	"relicraid/internal/raid"
	"relicraid/internal/store"
	"testing"
	"time"
)

// 端到端：真房间 G + 真结算（store.DBSettle）+ 测试库。
// 不经过 WebSocket 和战斗：房间直接处在领奖阶段（raid.StartClaimRoom，见 export_test.go），结算换成 main 用的那一个。
//   - store.DBSettle(stopCtx, db) 就是 main 注入给管理 G 的结算函数，这样测到的就是 main 那条路径
//   - 写成 package raid_test 是因为要 import store（store → raid，包内测试 import 会成环）。
// 本测试不覆盖服务端入口的停服顺序。

func toWire(relics []drop.Relic) []protocol.RelicJson {
	wire := make([]protocol.RelicJson, 0, len(relics))
	for _, r := range relics {
		wire = append(wire, protocol.RelicJson{Quality: drop.QualityName(r.Quality), Part: drop.PartName(r.Part)})
	}
	return wire
}

// 两个玩家各领一次：各自收到按种子与保底算出的 3 件；四张表都写对；再领回 already_claimed，库里不多出东西。
func TestClaimEndToEndWithDB(t *testing.T) {
	db := dbtest.Open(t, store.DBConfig)
	stopCtx, stopAll := context.WithCancel(context.Background())
	defer stopAll()
	room, sends := raid.StartClaimRoom(t, []int{1, 2}, store.DBSettle(stopCtx, db))

	for _, p := range []int{1, 2} {
		raid.Claim(t, room, p, p)
		got := raid.NextClaimReply(t, sends[p], "player")
		relics, pityAfter := dbtest.ExpectedClaim(raid.ClaimSeed, p, 0)
		if got.Type != "claimed" || !reflect.DeepEqual(got.Relics, toWire(relics)) {
			t.Fatalf("player %d reply = %+v, want claimed with %v", p, got, toWire(relics))
		}
		if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM claims WHERE run_id = ? AND player_id = ?", raid.ClaimRunID, p); n != 1 {
			t.Errorf("player %d: claims rows = %d, want 1", p, n)
		}
		if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM relics WHERE run_id = ? AND player_id = ?", raid.ClaimRunID, p); n != drop.RelicsPerClaim {
			t.Errorf("player %d: relics rows = %d, want %d", p, n, drop.RelicsPerClaim)
		}
		if pity := dbtest.Pity(t, db, p); pity != pityAfter {
			t.Errorf("player %d: pity = %d, want %d", p, pity, pityAfter)
		}
	}
	if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM dungeon_runs WHERE run_id = ? AND seed = ?", raid.ClaimRunID, raid.ClaimSeed[:]); n != 1 {
		t.Errorf("dungeon_runs rows for the run with its seed = %d, want 1 (two players, one run)", n)
	}

	raid.Claim(t, room, 1, 1)
	if got := raid.NextClaimReply(t, sends[1], "player 1 again"); got.Code != "already_claimed" {
		t.Errorf("second claim = %+v, want error already_claimed", got)
	}
	if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM relics"); n != 2*drop.RelicsPerClaim {
		t.Errorf("relics rows = %d, want %d", n, 2*drop.RelicsPerClaim)
	}
}

// 停服时结算卡在数据库上（别的事务锁着这个玩家的行）：取消之后，房间很快退出，玩家收到 claim_unconfirmed，没有 panic，库里没有半截数据。
// 这就是 main 停服的顺序：<-managerDone → stopAll() → close(inbox) → <-room.Done()。
func TestShutdownWhileClaimBlockedOnDB(t *testing.T) {
	db := dbtest.Open(t, store.DBConfig)
	stopCtx, stopAll := context.WithCancel(context.Background())
	defer stopAll()
	room, sends := raid.StartClaimRoom(t, []int{1}, store.DBSettle(stopCtx, db))

	// 另一个事务锁住玩家 1 的行，结算事务的第 ⓪ 步就会等这把锁。
	if _, err := db.Exec("INSERT INTO players (player_id) VALUES (?)", 1); err != nil {
		t.Fatal(err)
	}
	lock, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	var pity int
	if err := lock.QueryRow("SELECT pity FROM players WHERE player_id = ? FOR UPDATE", 1).Scan(&pity); err != nil {
		t.Fatal(err)
	}

	raid.Claim(t, room, 1, 1)
	select {
	case got := <-sends[1]:
		t.Fatalf("got %+v while the row was locked; the claim should still be settling", got)
	case <-time.After(500 * time.Millisecond):
	}

	stopAll()
	start := time.Now()
	stopped := raid.StopAsync(room)
	select {
	case <-stopped:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("room did not exit within 1.5s after stopAll; the settle is not using stopCtx " +
			"(each attempt would wait its 2s timeout and retry)")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("room took %v to exit after stopAll, want well under the 2s per-attempt timeout", elapsed)
	}
	if got := raid.NextClaimReply(t, sends[1], "player 1"); got.Code != "claim_unconfirmed" {
		t.Errorf("reply = %+v, want error claim_unconfirmed", got)
	}

	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	if n := dbtest.Count(t, db, "SELECT COUNT(*) FROM claims"); n != 0 {
		t.Errorf("claims rows = %d, want 0 (the cancelled settle must not commit)", n)
	}
}
