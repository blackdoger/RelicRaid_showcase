package raid

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"relicraid/internal/protocol"
)

var fixedNow = time.Date(2026, 10, 27, 15, 0, 0, 0, time.UTC)

// inReach 是测试里玩家的默认站位：boss 正下方 1 个单位、面朝 boss，在玩家攻击的扇形里。
// 攻击要看距离和朝向；不关心站位的旧测试都站在这里，照旧能打中。
var inReach = vector2{bossSpawnPos.X, bossSpawnPos.Y - 1}

// startFightRoom 启动一个房间 G：名单是 roster，其中 online 里的玩家此刻在线（玩家 p 用连接 p，便于对照）。
// 时钟固定在 fixedNow，剩余时间可以精确断言。返回每个在线玩家的下行队列。
func startFightRoom(t *testing.T, phase roomPhase, bossHP int, roster []int, online []int) (*Room, map[int]chan protocol.ResponseJson) {
	t.Helper()
	return startFightRoomWith(t, Config{}, phase, bossHP, roster, online)
}

// startFightRoomWith 同 startFightRoom，但用给定的 Config 建房（要测 Config 字段的测试用）。
func startFightRoomWith(t *testing.T, cfg Config, phase roomPhase, bossHP int, roster []int, online []int) (*Room, map[int]chan protocol.ResponseJson) {
	t.Helper()
	return startFightRoomSetup(t, cfg, phase, bossHP, roster, online, nil)
}

// startFightRoomSetup 同 startFightRoomWith，另在房间 G 启动之前调用 setup（可为 nil）改初始状态。
// 房间 G 跑起来之后测试 G 再碰 room 的字段就是数据竞争，所以要改玩家状态只能在这里改。
func startFightRoomSetup(t *testing.T, cfg Config, phase roomPhase, bossHP int, roster []int, online []int, setup func(room *Room)) (*Room, map[int]chan protocol.ResponseJson) {
	t.Helper()
	room := New("room_1", cfg)
	room.settle = settleUntilTestEnds(t) // 见其注释；要看结算结果的测试用 startClaimRoom
	room.phase = phase
	room.boss.hp = bossHP
	room.now = func() time.Time { return fixedNow }
	for _, p := range roster {
		room.roster[p] = struct{}{}
		room.players[p] = &playerState{stamina: staminaMax, pos: inReach, facing: vector2{0, 1}, hp: playerMaxHP}
	}
	sends := make(map[int]chan protocol.ResponseJson)
	for _, p := range online {
		send := make(chan protocol.ResponseJson, 32)
		sends[p] = send
		room.playerConn[p] = p
		room.connSet[p] = struct{}{}
		room.connKick[p] = make(chan KickReason, 1)
		room.connSend[p] = send
	}
	if setup != nil {
		setup(room)
	}
	manualTicks(room)
	go room.Run()
	t.Cleanup(func() {
		close(room.inbox)
		select {
		case <-room.done:
		case <-time.After(2 * time.Second):
			t.Error("room did not stop")
		}
	})
	return room, sends
}

func next(t *testing.T, send <-chan protocol.ResponseJson, who string) protocol.ResponseJson {
	t.Helper()
	select {
	case resp := <-send:
		return resp
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: no message arrived", who)
		return protocol.ResponseJson{}
	}
}

func intPtr(v int) *int { return &v }

// 守卫：名单上有人不在线时，enter_boss 只给发起者回 not_all_present，阶段不变（随后的 attack 仍是 wrong_phase）。
func TestEnterBossRejectedUntilWholeRosterOnline(t *testing.T) {
	room, sends := startFightRoom(t, phaseWaiting, 0, []int{1001, 1002}, []int{1001})
	room.inbox <- roomMsg{kind: roomMsgEnterBoss, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	if got := next(t, sends[1001], "1001"); !reflect.DeepEqual(got, protocol.ResponseJson{Type: "error", Code: "not_all_present"}) {
		t.Fatalf("enter_boss with 1002 offline: got %+v, want error not_all_present", got)
	}
	if got := next(t, sends[1001], "1001"); got.Code != "wrong_phase" {
		t.Fatalf("attack after a rejected enter_boss: got %+v, want wrong_phase (still waiting)", got)
	}
}

// 断线保留中的玩家（players 里有记录、但不在 playerConn）不算在线。
func TestEnterBossCountsRetainedPlayerAsOffline(t *testing.T) {
	room, sends := startFightRoom(t, phaseWaiting, 0, []int{1001, 1002}, []int{1001})
	room.players[1002].disconnectTimeAt = fixedNow.Add(-time.Second)
	room.inbox <- roomMsg{kind: roomMsgEnterBoss, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	if got := next(t, sends[1001], "1001"); got.Code != "not_all_present" {
		t.Fatalf("got %+v, want not_all_present while 1002 is only retained", got)
	}
}

// 全员在线：转入 fighting，双方都收到同一条 phase 事件，剩余时间为 3 分钟。
// 两人在同一个 tick 里进雾门：按 playerID 先结算 1001，开战；轮到 1002 时阶段已变，
// 执行时重新检查阶段，只回 wrong_phase，不再广播一次开战。这是"执行时也要检查"的直接例子。
func TestEnterBossStartsFightForEveryone(t *testing.T) {
	room, sends := startFightRoom(t, phaseWaiting, 0, []int{1001, 1002}, []int{1001, 1002})
	room.inbox <- roomMsg{kind: roomMsgEnterBoss, connID: 1002, playerID: 1002}
	room.inbox <- roomMsg{kind: roomMsgEnterBoss, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	want := protocol.ResponseJson{Type: "phase", RoomID: "room_1", Phase: "fighting", RemainingMs: fightDuration.Milliseconds(), Tick: 1, BossMaxHP: bossMaxHP}
	for _, p := range []int{1001, 1002} {
		if got := next(t, sends[p], "player"); !reflect.DeepEqual(got, want) {
			t.Errorf("player %d got %+v, want %+v", p, got, want)
		}
	}
	if got := next(t, sends[1002], "1002"); got.Code != "wrong_phase" {
		t.Errorf("second enter_boss: got %+v, want wrong_phase", got)
	}
}

// 攻击：伤害由服务器决定，结果广播给所有人，boss_hp 是绝对值。最后一刀先推 boss_hp=0，再推 phase=rewarding。
// 攻击有前摇：两人在 tick 1、2 出手，伤害分别落在各自判定的第一帧。
func TestAttackLowersBossHPAndLastHitStartsRewarding(t *testing.T) {
	room, sends := startFightRoom(t, phaseFighting, 2*attackDamage, []int{1001, 1002}, []int{1001, 1002})
	s := attackSpec()
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1002, playerID: 1002}
	killTick := int64(2 + s.startup + 1) // 1002 在 tick 2 出手，判定第一帧在 tick 2+startup+1
	stepTicks(t, room, int(killTick)-1)
	for _, p := range []int{1001, 1002} {
		for _, who := range []int{1001, 1002} {
			if got := next(t, sends[p], "action"); got.Type != "action" || got.PlayerID != who {
				t.Fatalf("player %d got %+v, want %d's action first", p, got, who)
			}
		}
		first := next(t, sends[p], "first hit")
		if first.Type != "attack_result" || first.PlayerID != 1001 || first.Damage != attackDamage || first.BossHP == nil || *first.BossHP != attackDamage {
			t.Errorf("player %d first hit=%+v, want 1001 dealing %d, boss_hp %d", p, first, attackDamage, attackDamage)
		}
		last := next(t, sends[p], "last hit")
		if last.Type != "attack_result" || last.PlayerID != 1002 || last.BossHP == nil || *last.BossHP != 0 {
			t.Errorf("player %d last hit=%+v, want 1002 bringing boss_hp to 0", p, last)
		}
		phase := next(t, sends[p], "phase")
		if !reflect.DeepEqual(phase, protocol.ResponseJson{Type: "phase", RoomID: "room_1", Phase: "rewarding", RemainingMs: rewardDuration.Milliseconds(), Tick: killTick}) {
			t.Errorf("player %d after last hit=%+v, want phase rewarding with 2 minutes", p, phase)
		}
		for _, who := range []int{1001, 1002} { // 3c-5：打赢后每人一条 player_revive
			if got := next(t, sends[p], "revive"); got.Type != "player_revive" || got.PlayerID != who {
				t.Errorf("player %d got %+v, want %d's player_revive", p, got, who)
			}
		}
	}
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	if got := next(t, sends[1001], "1001"); got.Code != "wrong_phase" {
		t.Errorf("attack after the boss died: got %+v, want wrong_phase", got)
	}
}

// 血量不会扣成负数；boss_hp=0 必须真的出现在 JSON 里（omitempty 不能把它吞掉）。
func TestBossHPZeroIsSerialized(t *testing.T) {
	data, err := json.Marshal(protocol.ResponseJson{Type: "attack_result", BossHP: intPtr(0)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"boss_hp":0`) {
		t.Errorf("json=%s, want boss_hp:0 present", data)
	}
	room, sends := startFightRoom(t, phaseFighting, attackDamage/2, []int{1001}, []int{1001})
	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1+attackSpec().startup+1)
	next(t, sends[1001], "action")
	if got := next(t, sends[1001], "1001"); got.BossHP == nil || *got.BossHP != 0 {
		t.Errorf("overkill hit=%+v, want boss_hp clamped to 0", got)
	}
}
