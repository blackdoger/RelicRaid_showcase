package raid

import (
	"math"
	"math/rand/v2"
	"testing"

	"relicraid/internal/protocol"
)

// boss 移动：
//   - 开战后、虚弱恢复后，boss 先站着不动 bossFirstAttackDelay 帧（EnemyState.wakeAt 之前什么都不做）；
//   - 之后不在出招时就追击：每帧朝目标直线走 bossChaseSpeed/秒，离目标 bossStopDistance 以内就停下；
//   - 出招间隔到了（nextAttack），而且这一帧开始时离目标不超过 bossAttackRange，才开始一套出招（这一帧不移动）；
//     一套里的后续几刀不再检查距离；
//   - 前摇的每一帧都转向目标，并以 bossLungeSpeed/秒朝目标突进（同样停在 bossStopDistance）；判定开始后朝向锁定、不移动；
//     判定和收招期间不移动；
//   - 两次出招之间隔 bossAttackInterval 帧（从收招结束算起），这期间照常追击；
//   - 掉线的目标照样追、照样打；目标不在 room.players 里了，就从名单里仍有记录的人中重新随机（排好序、调用一次 rng.IntN）；
//   - 每移动一次广播 boss_pos（tick + pos）。
//
// 测试约定：开战与虚弱恢复时 wakeAt 与 nextAttack 都设为 现在 + bossFirstAttackDelay。

func distOf(a, b vector2) float64 { return math.Hypot(a.X-b.X, a.Y-b.Y) }

// stepAll 推进 n 个 tick，分批取走事件（每 10 个 tick 一批），免得 32 格下行队列积满。
func stepAll(t *testing.T, r *Room, send chan protocol.ResponseJson, n int) []protocol.ResponseJson {
	t.Helper()
	var events []protocol.ResponseJson
	for done := 0; done < n; done += 10 {
		events = append(events, stepAndDrain(t, r, send, min(10, n-done))...)
	}
	return events
}

func TestChaseValues(t *testing.T) {
	if bossChaseSpeed != 1.7 || bossLungeSpeed != 4 || bossStopDistance != 1.5 || bossAttackInterval != 36 {
		t.Errorf("chase %v lunge %v stop %v interval %d, want 1.7, 4, 1.5, 36", bossChaseSpeed, bossLungeSpeed, bossStopDistance, bossAttackInterval)
	}
}

// 开战后 2 秒内 boss 不动；之后每帧朝目标走 1.7/秒；离目标 3 以内的那一帧才开始出招，这一帧不移动。
func TestBossWaitsThenChasesIntoRange(t *testing.T) {
	room, sends := startFightRoomStopped(t, phaseWaiting, []int{1001}, []int{1001})
	player := vector2{10, 10}
	room.players[1001].pos = player
	go room.Run()
	t.Cleanup(func() { close(room.inbox); <-room.done })
	send := sends[1001]
	room.inbox <- roomMsg{kind: roomMsgEnterBoss, connID: 1001, playerID: 1001} // tick 1 开战

	step := bossChaseSpeed / ticksPerSecond
	moves := int(math.Ceil((distOf(bossSpawnPos, player) - bossAttackRange) / step))
	wake := int64(1 + bossFirstAttackDelay)
	strikeTick := wake + int64(moves)
	events := stepAll(t, room, send, int(strikeTick))

	var poses []protocol.ResponseJson
	for _, e := range ofType(events, "boss_pos") {
		if e.Tick < strikeTick {
			poses = append(poses, e)
		}
	}
	if len(poses) != moves || poses[0].Tick != wake {
		t.Fatalf("boss moved on %d ticks starting at %v, want %d moves starting on tick %d", len(poses), ticksOf(poses[:min(1, len(poses))]), moves, wake)
	}
	for i, e := range poses {
		want := distOf(bossSpawnPos, player) - float64(i+1)*step
		if e.Tick != wake+int64(i) || e.Pos == nil || math.Abs(distOf(vec(e.Pos), player)-want) > 1e-9 {
			t.Fatalf("move %d: %+v, want tick %d at distance %.4f from the player", i+1, e, wake+int64(i), want)
		}
	}
	strikes := ofType(events, "boss_strike")
	if len(strikes) != 1 || strikes[0].Tick != strikeTick {
		t.Errorf("boss strikes on ticks %v, want the first one on tick %d, when it gets within %v", ticksOf(strikes), strikeTick, bossAttackRange)
	}
}

// 出招没到点时，boss 追到离目标 1.5 就停下，最后一步不越过；停下以后不再发 boss_pos。
func TestBossStopsAtStopDistance(t *testing.T) {
	player := vector2{20, 15}
	r, send := startBossRoom(t, []strikeKind{strikeFast}, func(r *Room) {
		r.players[1001].pos = player
		r.boss.nextAttack = 1 << 40
	})
	moves := int(math.Ceil((distOf(bossSpawnPos, player) - bossStopDistance) / (bossChaseSpeed / ticksPerSecond)))
	poses := ofType(stepAll(t, r, send, moves+30), "boss_pos")
	if len(poses) != moves {
		t.Fatalf("boss moved %d times (ticks %v), want %d", len(poses), ticksOf(poses), moves)
	}
	if last := poses[len(poses)-1].Pos; math.Abs(distOf(vec(last), player)-bossStopDistance) > 1e-9 {
		t.Errorf("boss stopped at %+v, %.4f from the player, want exactly %v", *last, distOf(vec(last), player), bossStopDistance)
	}
}

// 前摇里以 4/秒朝目标突进，停在 1.5；判定和收招期间不动。慢刀在 tick 1 开始，前摇帧在 tick 2..21。
func TestBossLungesDuringStartup(t *testing.T) {
	player := vector2{20, 17.1} // 离 boss 2.9：在攻击范围内，开刀；但比停下的距离远，要突进
	r, send := startBossRoom(t, []strikeKind{strikeSlow}, func(r *Room) { r.players[1001].pos = player })
	slow := bossStrikes[strikeSlow]
	lunges := int(math.Ceil((distOf(bossSpawnPos, player) - bossStopDistance) / (bossLungeSpeed / ticksPerSecond)))
	events := stepAll(t, r, send, 1+slow.startup+slow.active+bossFinisherRecovery)
	poses := ofType(events, "boss_pos")
	if len(poses) != lunges || poses[0].Tick != 2 || poses[len(poses)-1].Tick != int64(1+lunges) {
		t.Fatalf("boss moved on ticks %v, want %d lunge steps on ticks 2..%d", ticksOf(poses), lunges, 1+lunges)
	}
	if last := poses[len(poses)-1].Pos; math.Abs(distOf(vec(last), player)-bossStopDistance) > 1e-9 {
		t.Errorf("lunge ended at %+v, want %v from the player", *last, bossStopDistance)
	}
	if d := distOf(bossSpawnPos, vec(poses[0].Pos)); math.Abs(d-bossLungeSpeed/ticksPerSecond) > 1e-9 {
		t.Errorf("first lunge step %.4f, want %.4f (4 per second)", d, bossLungeSpeed/ticksPerSecond)
	}
}

// 两套出招之间照常追击：快刀在 tick 1 开始、tick 30 收招结束；判定与收招期间（tick 8..30）boss 不动，
// 玩家被打完硬直后往下走，boss 从 tick 31 起追上去。
func TestBossChasesBetweenSets(t *testing.T) {
	r, send := startBossRoom(t, []strikeKind{strikeFast}, nil)
	fast := bossStrikes[strikeFast]
	sendMove(r, 1001, 0, -1)
	end := 1 + fast.startup + fast.active + bossFinisherRecovery
	events := stepAll(t, r, send, end+10)
	var during, after []int64
	for _, e := range ofType(events, "boss_pos") {
		switch {
		case e.Tick > int64(1+fast.startup) && e.Tick <= int64(end):
			during = append(during, e.Tick)
		case e.Tick > int64(end):
			after = append(after, e.Tick)
		}
	}
	if len(during) != 0 {
		t.Errorf("boss moved on ticks %v during the active and recovery frames, want none", during)
	}
	if len(after) == 0 || after[0] != int64(end+1) {
		t.Errorf("boss moved on ticks %v after the set, want it to chase from tick %d", after, end+1)
	}
}

// 前摇里一直追踪，判定开始后朝向锁定：玩家先往右走，再翻滚（无敌盖住整段判定，不会被打、也不会停下）。
// 同样的输入跑到不同的 tick 停下，读 boss 的朝向：前摇里的两个时刻朝向不同，判定的第一帧和最后一帧朝向相同。
func TestBossTracksDuringStartupThenLocks(t *testing.T) {
	slow := bossStrikes[strikeSlow]
	rollAt := 1 + slow.startup + 1 - 5 // 翻滚第 5 帧（无敌第一帧）落在判定第一帧
	facingAt := func(n int) vector2 {
		room, sends := startFightRoomStopped(t, phaseFighting, []int{1001}, []int{1001})
		room.players[1001].pos = vector2{20, 18.8}
		room.players[1001].hp = playerMaxHP
		room.boss.target = 1001
		room.boss.nextAttack = 1
		room.boss.rng = rngFor(t, []strikeKind{strikeSlow})
		go room.Run()
		sendMove(room, 1001, 1, 0)
		if n < rollAt {
			stepAll(t, room, sends[1001], n)
		} else {
			stepAll(t, room, sends[1001], rollAt-1)
			sendRoll(room, 1001)
			stepAll(t, room, sends[1001], n-(rollAt-1))
		}
		close(room.inbox)
		<-room.done
		return room.boss.facing
	}
	firstActive, lastActive := 1+slow.startup+1, 1+slow.startup+slow.active
	if a, b := facingAt(5), facingAt(1+slow.startup); a == b {
		t.Errorf("facing %+v on tick 5 and on the last startup tick, want the boss to keep turning during the startup", a)
	}
	if a, b := facingAt(firstActive), facingAt(lastActive); a != b {
		t.Errorf("facing changed during the active frames: %+v -> %+v, want it locked", a, b)
	}
}

// 目标掉线也照样追、照样打（身体还在房间里）：1001 一开局就断线，boss 仍然打他；从 1002 的队列观察。
func TestBossKeepsAttackingDisconnectedTarget(t *testing.T) {
	room, sends := startFightRoomStopped(t, phaseFighting, []int{1001, 1002}, []int{1001, 1002})
	room.players[1001].hp = playerMaxHP
	room.players[1002].pos = vector2{35, 35}
	room.boss.target = 1001
	room.boss.nextAttack = 1
	room.boss.rng = rngFor(t, []strikeKind{strikeFast})
	go room.Run()
	t.Cleanup(func() { close(room.inbox); <-room.done })
	room.inbox <- roomMsg{kind: roomMsgDisconnect, connID: 1001, playerID: 1001}
	events := stepAll(t, room, sends[1002], 1+bossStrikes[strikeFast].startup+1)
	if s := ofType(events, "boss_strike"); len(s) != 1 || s[0].PlayerID != 1001 {
		t.Errorf("boss strikes %+v, want one aimed at the disconnected 1001", s)
	}
	if h := ofType(events, "player_hit"); len(h) != 1 || h[0].PlayerID != 1001 {
		t.Errorf("player hits %+v, want the disconnected 1001 hit", h)
	}
}

// 目标已经不在房间里（记录被清掉）：从名单里仍有记录的人中重新选。名单 [1001 1002]，只有 1002 还在。
func TestBossRetargetsWhenTargetGone(t *testing.T) {
	room, sends := startFightRoomStopped(t, phaseFighting, []int{1001, 1002}, []int{1002})
	delete(room.players, 1001)
	room.players[1002].hp = playerMaxHP
	room.boss.target = 1001
	room.boss.nextAttack = 1
	room.boss.rng = rand.New(rand.NewPCG(7, 7))
	go room.Run()
	t.Cleanup(func() { close(room.inbox); <-room.done })
	events := stepAll(t, room, sends[1002], 2)
	if s := ofType(events, "boss_strike"); len(s) != 1 || s[0].PlayerID != 1002 || s[0].Tick != 1 {
		t.Errorf("boss strikes %+v, want one on tick 1 aimed at 1002 (the only roster member still in the room)", s)
	}
}

// 一套里的后续几刀不再检查距离：快刀→慢刀。1001 面朝 boss，开局后跳（翻滚无敌躲掉快刀，翻滚把人带到 3 格外），
// 慢刀开始时离 boss 超过 bossAttackRange，boss 照样出慢刀、在前摇里突进追上，慢刀打中。
// 起点在范围边缘（2.9 格）而不是 inReach：快刀前摇 12 帧，boss 在前摇里突进 2 格，从 1 格处后跳会被追回范围内。
func TestBossFinishesSetWhenTargetLeavesRange(t *testing.T) {
	start := vector2{bossSpawnPos.X, bossSpawnPos.Y - 2.9}
	r, send := startBossRoom(t, []strikeKind{strikeFast, strikeSlow}, func(r *Room) {
		r.players[1001].facing = vector2{0, 1}
		r.players[1001].pos = start
	})
	sendRoll(r, 1001)
	fast, slow := bossStrikes[strikeFast], bossStrikes[strikeSlow]
	s2 := int64(1 + fast.startup + fast.active)
	events := stepAll(t, r, send, int(s2)+slow.startup+slow.active+bossFinisherRecovery)

	// 前提：慢刀开始的那个 tick，玩家已经在攻击范围外。
	boss, player := bossSpawnPos, start
	for _, e := range events {
		if e.Tick > s2 || e.Pos == nil {
			continue
		}
		if e.Type == "boss_pos" {
			boss = vec(e.Pos)
		} else if e.Type == "pos" && e.PlayerID == 1001 {
			player = vec(e.Pos)
		}
	}
	if d := distOf(boss, player); d <= bossAttackRange {
		t.Fatalf("setup broken: the target is %.3f from the boss when the second strike starts, want it out of range", d)
	}

	if got := strikeTicks(events); len(got) != 2 || got[0] != 1 || got[1] != s2 {
		t.Fatalf("boss strikes on ticks %v, want the fast one on 1 and the slow one on %d although the target left the range", got, s2)
	}
	hits := ofType(events, "player_hit")
	if len(hits) != 1 || hits[0].Damage != slow.damage || hits[0].Tick != s2+int64(slow.startup)+1 {
		t.Errorf("hits %+v, want only the slow strike to land, on tick %d", hits, s2+int64(slow.startup)+1)
	}
}
