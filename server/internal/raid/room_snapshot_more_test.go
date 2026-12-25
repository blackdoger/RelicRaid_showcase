package raid

import (
	"reflect"
	"testing"
	"time"

	"relicraid/internal/protocol"
)

// 快照扩充：
//   - boss：只在 fighting 阶段有（其他阶段 nil，线上省略）。pos、facing、target、weak、hp、max_hp
//     strike = 当前这一刀的线上名（strikeWireNames），不在出招中为空；strike_frame = 这一刀已经进行的帧数。
//     客户端用"快照 tick − strike_frame"还原这一刀开始的 tick，必须和那一刀的 boss_strike.tick 相同；
//     连招里说的是正在进行的那一刀，不是第一刀。
//   - votes / total / voted：只在 wiped 阶段有值（votes = 已同意人数、total = 名单人数、voted = 快照接收者自己投过）；
//     其他阶段都是零值（回到 waiting 后上一轮的票不能带出来）。
//   - claim：快照接收者自己的领奖状态，"none" / "pending"（结算中）/ "done"，任何阶段都有。

// joinWithSend 同 joinRoom，另外返回这条新连接的 send，用来看之后推给它的消息。
func joinWithSend(t *testing.T, room *Room, connID, playerID int) (JoinResult, chan protocol.ResponseJson) {
	t.Helper()
	joined := make(chan JoinResult, 1)
	send := make(chan protocol.ResponseJson, 32)
	room.inbox <- roomMsg{kind: roomMsgJoin, connID: connID, playerID: playerID, joined: joined,
		kicked: make(chan KickReason, 1), send: send}
	select {
	case result := <-joined:
		return result, send
	case <-time.After(2 * time.Second):
		t.Fatal("join got no result")
		return JoinResult{}, nil
	}
}

// fighting 之外没有 boss；claim 在任何阶段都有值，没领过是 "none"（不是空串）。
func TestSnapshotBossOnlyWhenFighting(t *testing.T) {
	for _, phase := range []roomPhase{phaseWaiting, phaseRewarding, phaseWiped} {
		t.Run(phaseNames[phase], func(t *testing.T) {
			room, _ := startFightRoom(t, phase, 0, []int{1001}, nil)
			got := joinRoom(t, room, 77, 1001)
			if got.Err != nil {
				t.Fatalf("join: %v", got.Err)
			}
			if got.SnapShot.Boss != nil {
				t.Errorf("boss = %+v, want nil outside fighting", *got.SnapShot.Boss)
			}
			if got.SnapShot.Claim != "none" {
				t.Errorf("claim = %q, want \"none\"", got.SnapShot.Claim)
			}
		})
	}
}

// boss 的静态状态原样进快照（虚弱中、没在出招）。血量 300，最大血量是默认值（Config 没设 BossHP）。
func TestSnapshotCarriesBossState(t *testing.T) {
	room, _ := startFightRoomSetup(t, Config{}, phaseFighting, 300, []int{1001, 1002}, []int{1001}, func(r *Room) {
		r.boss.pos = vector2{12, 30}
		r.boss.facing = vector2{0.6, 0.8}
		r.boss.target = 1002
		r.boss.isWeak = true
	})
	got := joinRoom(t, room, 77, 1002)
	want := &protocol.BossJson{Pos: protocol.PosJson{X: 12, Y: 30}, Facing: protocol.PosJson{X: 0.6, Y: 0.8}, Target: 1002, Weak: true, HP: 300, MaxHP: bossMaxHP}
	if got.Err != nil || !reflect.DeepEqual(got.SnapShot.Boss, want) {
		t.Errorf("join = %v, boss %+v, want %+v", got.Err, got.SnapShot.Boss, want)
	}
}

// 连招第二刀进行到第 3 帧时进房：strike 是第二刀（慢刀），快照 tick − strike_frame = 第二条 boss_strike 的 tick。
func TestSnapshotStrikeFrameRebuildsStrikeTick(t *testing.T) {
	room, send := startBossRoom(t, []strikeKind{strikeFast, strikeSlow}, nil)
	fast := bossStrikes[strikeFast]
	stepTicks(t, room, 1+fast.startup+fast.active) // 快刀判定最后一帧，慢刀在同一 tick 开始
	strikes := ofType(drain(send), "boss_strike")
	stepTicks(t, room, 3)
	strikes = append(strikes, ofType(drain(send), "boss_strike")...)
	if len(strikes) != 2 || strikes[1].Action != "slow" {
		t.Fatalf("boss_strike events %+v, want fast then slow", strikes)
	}
	got := joinRoom(t, room, 77, 1001)
	b := got.SnapShot.Boss
	if got.Err != nil || b == nil {
		t.Fatalf("join = %v, boss %v, want a boss in the snapshot", got.Err, b)
	}
	if b.Strike != "slow" || b.StrikeFrame != 3 || b.Target != 1001 {
		t.Errorf("boss = %+v, want strike slow at frame 3 aimed at 1001", *b)
	}
	if start := got.SnapShot.Tick - int64(b.StrikeFrame); start != strikes[1].Tick {
		t.Errorf("snapshot tick %d − strike_frame %d = %d, want the slow strike's boss_strike tick %d",
			got.SnapShot.Tick, b.StrikeFrame, start, strikes[1].Tick)
	}
}

// wiped：1001 投了票、1002 掉线。1002 重连看到 1/2、自己没投；1001 换连接看到自己投过。
// 两人都同意、3 秒后回到 waiting，快照里不再有票数。
func TestSnapshotCarriesVotesOnlyInWiped(t *testing.T) {
	room, sends, clock := startWipedRoom(t, []int{1001}, nil)
	sendRetry(room, 1001)
	tick(t, room, sends, 1001)

	other := joinRoom(t, room, 77, 1002).SnapShot
	if other.Votes != 1 || other.Total != 2 || other.Voted {
		t.Errorf("1002 rejoining sees votes %d total %d voted %t, want 1 / 2 / false", other.Votes, other.Total, other.Voted)
	}
	self := joinRoom(t, room, 78, 1001).SnapShot
	if self.Votes != 1 || self.Total != 2 || !self.Voted {
		t.Errorf("1001 rejoining sees votes %d total %d voted %t, want 1 / 2 / true", self.Votes, self.Total, self.Voted)
	}

	room.inbox <- roomMsg{kind: roomMsgRetry, connID: 77, playerID: 1002}
	stepTicks(t, room, 1)
	clock.advance(retryDelay)
	stepTicks(t, room, 1)
	after := joinRoom(t, room, 79, 1001).SnapShot
	if after.Phase != "waiting" {
		t.Fatalf("phase after restart = %q, want waiting", after.Phase)
	}
	if after.Votes != 0 || after.Total != 0 || after.Voted {
		t.Errorf("waiting snapshot votes %d total %d voted %t, want all zero", after.Votes, after.Total, after.Voted)
	}
}

// claim 是快照接收者自己的状态：1001 结算中重连看到 pending，1002 看到 none；结果到达后 1001 再重连看到 done。
func TestSnapshotCarriesOwnClaimState(t *testing.T) {
	f := newFakeSettle()
	room, _ := startClaimRoom(t, []int{1001, 1002}, []int{1001, 1002}, f)
	claim(t, room, 1001, 1001)
	f.waitCall(t, "claim on connection 1001")

	pending, send := joinWithSend(t, room, 77, 1001)
	if pending.SnapShot.Claim != "pending" {
		t.Errorf("1001 rejoining while settling sees claim %q, want pending", pending.SnapShot.Claim)
	}
	if other := joinRoom(t, room, 78, 1002).SnapShot.Claim; other != "none" {
		t.Errorf("1002 sees claim %q, want none (claim is per player)", other)
	}

	f.finish(t, settledRelics, nil)
	if got := nextClaimReply(t, send, "connection 77"); got.Type != "claimed" {
		t.Fatalf("connection 77 got %+v, want claimed", got)
	}
	if done := joinRoom(t, room, 79, 1001).SnapShot.Claim; done != "done" {
		t.Errorf("1001 rejoining after the result sees claim %q, want done", done)
	}
}

// total 是名单人数，和 retry_vote.total、"全员同意才重开"用的是同一个数，不是此刻 players 里还剩几个人。
// 1002 在战斗中掉线，进入 wiped 后保留期到期、从 players 删掉；名单上仍是 2 人，1001 重连看到 1/2。
func TestSnapshotVoteTotalIsRosterSize(t *testing.T) {
	room, sends, clock := startWipedRoom(t, []int{1001, 1002}, func(r *Room) {
		// 1002 开战前就掉线了，离保留期到期还剩 30 秒（wiped 限时 1 分钟，来得及在 wiped 里到期）。
		delete(r.playerConn, 1002)
		r.players[1002].disconnectTimeAt = fixedNow.Add(-playerRententime + 30*time.Second)
	})
	sendRetry(room, 1001)
	tick(t, room, sends, 1001)
	clock.advance(31 * time.Second)
	got := joinRoom(t, room, 78, 1001).SnapShot // 进房前先清理过期状态，1002 在这里被删掉
	if got.Phase != "wiped" {
		t.Fatalf("phase = %q, want still wiped", got.Phase)
	}
	if got.Votes != 1 || got.Total != 2 || !got.Voted {
		t.Errorf("1001 sees votes %d total %d voted %t, want 1 / 2 / true (total = roster size)", got.Votes, got.Total, got.Voted)
	}
}
