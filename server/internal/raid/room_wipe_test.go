package raid

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"relicraid/internal/protocol"
)

// wiped 投票与重开：
//   - 最后一个活着的人死亡的那一刻进入 wiped（同一 tick，boss 随即停手）：enterPhase 广播 phase=wiped、remaining_ms=60000；
//   - retry 表示同意重开，每人一次、不能撤回，重复的 retry 不计票也不广播；每次计票广播 retry_vote（PlayerID、votes、total=名单人数）；
//   - 全员同意时把截止时刻改为 3 秒后，这条 retry_vote 带 remaining_ms=3000；wiped 到截止时：全员同意 → waiting，否则 → finished；
//   - wiped 里有人 leave（含 3 秒倒计时中）立刻 finished；有人掉线照样倒计时，回 waiting 后由 20 秒名单规则处理；
//   - 回到 waiting：每个玩家换成新的 PlayerState（出生点、面朝 boss、满血满耐力），只保留 handled 与 disconnectTimeAt；
//     phase waiting 之后按 playerID 升序每人一条 player_revive（hp、pos）；
//   - 开战时 boss 整体换成新的 EnemyState（上一局的韧性、出招状态全部不留）。

func sendRetry(room *Room, player int) {
	room.inbox <- roomMsg{kind: roomMsgRetry, connID: player, playerID: player}
}

// killBoth：1001、1002 都只剩 1 滴血、都站 inReach；boss 锁定 1001，tick 1 出快刀，tick 8 一刀同时打死两人。
func killBoth(t *testing.T, then func(*Room)) func(*Room) {
	return func(r *Room) {
		for _, p := range []int{1001, 1002} {
			r.players[p].hp = 1
		}
		r.boss.target = 1001
		r.boss.nextAttack = 1
		r.boss.rng = rngFor(t, []strikeKind{strikeFast})
		if then != nil {
			then(r)
		}
	}
}

// startWipedRoom 用可拨时钟（停在 fixedNow）启动名单 1001、1002 的 fighting 房间，让 boss 一刀打死两人进入 wiped，
// 读空两人的下行队列后返回。不在 online 里的人在进入 wiped 之后断线。setup 在开打之前改房间。
func startWipedRoom(t *testing.T, online []int, setup func(*Room)) (*Room, map[int]chan protocol.ResponseJson, *fakeClock) {
	t.Helper()
	room, sends, clock := startTimedRoomWith(t, phaseFighting, []int{1001, 1002}, []int{1001, 1002}, killBoth(t, setup))
	stepTicks(t, room, 1+bossStrikes[strikeFast].startup+1)
	for _, p := range []int{1001, 1002} {
		events := drain(sends[p])
		if !slices.ContainsFunc(events, func(e protocol.ResponseJson) bool { return e.Type == "phase" && e.Phase == "wiped" }) {
			t.Fatalf("%d saw %v, want phase wiped", p, typesOf(events))
		}
	}
	for _, p := range []int{1001, 1002} {
		if !slices.Contains(online, p) {
			room.inbox <- roomMsg{kind: roomMsgDisconnect, connID: p, playerID: p}
		}
	}
	return room, sends, clock
}

func TestWipeValues(t *testing.T) {
	if wipedDuration != time.Minute || retryDelay != 3*time.Second {
		t.Errorf("wipedDuration=%v retryDelay=%v, want 1m and 3s", wipedDuration, retryDelay)
	}
	if phaseNames[phaseWiped] != "wiped" {
		t.Errorf("phaseNames[phaseWiped]=%q, want wiped", phaseNames[phaseWiped])
	}
}

// 最后一个人死的那一刻进入 wiped，之后 boss 不再有任何动作。单人房间死一个就是全灭。
func TestAllDeadEntersWiped(t *testing.T) {
	death := 1 + bossStrikes[strikeFast].startup + 1 // tick 1 出的快刀判定第一帧
	t.Run("two_players_same_strike", func(t *testing.T) {
		room, sends, _ := startTimedRoomWith(t, phaseFighting, []int{1001, 1002}, []int{1001, 1002}, killBoth(t, nil))
		events := stepWatch(t, room, sends, 1001, death)
		var got []string
		for _, e := range events {
			switch e.Type {
			case "player_hit", "player_dead":
				got = append(got, fmt.Sprintf("%s %d", e.Type, e.PlayerID))
			case "phase":
				got = append(got, "phase "+e.Phase)
			}
		}
		want := []string{"player_hit 1001", "player_dead 1001", "player_hit 1002", "player_dead 1002", "phase wiped"}
		if !slices.Equal(got, want) {
			t.Fatalf("events %v, want %v", got, want)
		}
		if p := ofType(events, "phase")[0]; p.Tick != int64(death) || p.RemainingMs != wipedDuration.Milliseconds() {
			t.Errorf("phase event %+v, want tick %d with remaining_ms %d", p, death, wipedDuration.Milliseconds())
		}
		later := stepWatch(t, room, sends, 1001, 200)
		for _, typ := range []string{"boss_strike", "boss_pos", "player_hit", "phase"} {
			if got := ofType(later, typ); len(got) != 0 {
				t.Errorf("after wiped got %s %+v, want the boss to stop", typ, got)
			}
		}
	})
	t.Run("single_player", func(t *testing.T) {
		r, send := startBossRoom(t, []strikeKind{strikeFast}, func(r *Room) { r.players[1001].hp = 1 })
		phases := ofType(stepAndDrain(t, r, send, death+12), "phase")
		if len(phases) != 1 || phases[0].Phase != "wiped" || phases[0].Tick != int64(death) {
			t.Errorf("phases %+v, want wiped on tick %d", phases, death)
		}
	})
}

// 致死的这一帧恰好也是下一刀开始的帧（普通刀判定最后一帧 = 快刀开始）：进入 wiped 后，这一 tick 里 boss 也不能再出刀。
func TestWipeStopsBossInTheSameTick(t *testing.T) {
	normal := bossStrikes[strikeNormal]
	lastActive := 1 + normal.startup + normal.active
	r, send := startBossRoom(t, []strikeKind{strikeNormal, strikeFast}, func(r *Room) {
		r.players[1001].hp = 1
		r.boss.pos = vector2{20, 1} // 贴着下墙：后跳被墙挡住、原地不动，不会滚出范围
		r.players[1001].pos = vector2{20, 0}
		r.players[1001].facing = vector2{0, 1}
	})
	// 翻滚在 tick R 出手，无敌覆盖 R+startup+1..R+startup+active。让无敌在 lastActive 前一个 tick 结束：盖住判定前 4 帧，最后一帧挨打。
	rollTick := lastActive - 1 - rollSpec().startup - rollSpec().active
	events := stepAndDrain(t, r, send, rollTick-1)
	sendRoll(r, 1001)
	events = append(events, stepAndDrain(t, r, send, 30)...)
	i := slices.IndexFunc(events, func(e protocol.ResponseJson) bool { return e.Type == "phase" && e.Phase == "wiped" })
	if i < 0 || events[i].Tick != int64(lastActive) {
		t.Fatalf("events %v, want wiped on tick %d", typesOf(events), lastActive)
	}
	for _, e := range events[i+1:] {
		if e.Type == "boss_strike" || e.Type == "boss_pos" || e.Type == "player_hit" {
			t.Errorf("after wiped got %+v, want nothing from the boss", e)
		}
	}
}

// 投票：每次计票广播 retry_vote；重复投票不计、不广播；全员同意后 3 秒回 waiting，每人复活在出生点。
func TestRetryVotesThenRestartsAfterThreeSeconds(t *testing.T) {
	room, sends, clock := startWipedRoom(t, []int{1001, 1002}, nil)
	sendRetry(room, 1001)
	votes := ofType(tick(t, room, sends, 1001), "retry_vote")
	if len(votes) != 1 || votes[0].PlayerID != 1001 || votes[0].Votes != 1 || votes[0].Total != 2 || votes[0].RemainingMs != 0 {
		t.Fatalf("first vote %+v, want 1001 with 1/2 and no countdown", votes)
	}
	sendRetry(room, 1001)
	if got := tick(t, room, sends, 1001); len(got) != 0 {
		t.Errorf("repeated retry got %+v, want it ignored", got)
	}
	sendRetry(room, 1002)
	votes = ofType(tick(t, room, sends, 1001), "retry_vote")
	if len(votes) != 1 || votes[0].PlayerID != 1002 || votes[0].Votes != 2 || votes[0].Total != 2 || votes[0].RemainingMs != retryDelay.Milliseconds() {
		t.Fatalf("second vote %+v, want 1002 with 2/2 and remaining_ms %d", votes, retryDelay.Milliseconds())
	}
	clock.advance(retryDelay - 100*time.Millisecond)
	wantNoEvents(t, tick(t, room, sends, 1001), "2.9s after everyone agreed")
	clock.advance(100 * time.Millisecond)
	events := tick(t, room, sends, 1001)
	if len(events) != 3 || events[0].Type != "phase" || events[0].Phase != "waiting" {
		t.Fatalf("events %v, want phase waiting and two player_revive", typesOf(events))
	}
	for k, id := range []int{1001, 1002} {
		e := events[1+k]
		if e.Type != "player_revive" || e.PlayerID != id || e.HP == nil || *e.HP != playerMaxHP || e.Pos == nil || vec(e.Pos) != playerSpawns[k] {
			t.Errorf("event %d = %+v (hp %v, pos %v), want player_revive of %d with hp %d at %v",
				k+1, e, derefInt(e.HP), e.Pos, id, playerMaxHP, playerSpawns[k])
		}
	}
}

// 1 分钟内没有全员同意就结束这一局。
func TestWipedTimesOutWithoutAllVotes(t *testing.T) {
	room, sends, clock := startWipedRoom(t, []int{1001, 1002}, nil)
	sendRetry(room, 1001)
	tick(t, room, sends, 1001)
	clock.advance(wipedDuration - time.Second)
	wantNoEvents(t, tick(t, room, sends, 1001), "59s into wiped")
	clock.advance(time.Second)
	wantFinished(t, tick(t, room, sends, 1001), "60s into wiped with one vote")
}

// 第 59 秒才凑齐：截止时刻改成 3 秒后，原来的 1 分钟不再起作用。
func TestLastSecondVoteStillRestarts(t *testing.T) {
	room, sends, clock := startWipedRoom(t, []int{1001, 1002}, nil)
	clock.advance(wipedDuration - time.Second)
	sendRetry(room, 1001)
	sendRetry(room, 1002)
	tick(t, room, sends, 1001)
	clock.advance(time.Second)
	wantNoEvents(t, tick(t, room, sends, 1001), "the 1-minute mark during the countdown")
	clock.advance(retryDelay - time.Second)
	if events := tick(t, room, sends, 1001); len(events) == 0 || events[0].Phase != "waiting" {
		t.Errorf("events %+v, want phase waiting 3s after the last vote", events)
	}
}

// wiped 里有人离开（不同意），不论倒计时开没开始，都立刻结束：离开的人 KickLeft，其他人 KickRunOver。
func TestLeaveInWipedEndsRun(t *testing.T) {
	for _, countdown := range []bool{false, true} {
		t.Run(fmt.Sprintf("countdown=%t", countdown), func(t *testing.T) {
			room, sends, _ := startWipedRoom(t, []int{1001, 1002}, nil)
			if countdown {
				sendRetry(room, 1001)
				sendRetry(room, 1002)
				tick(t, room, sends, 1002)
			}
			room.inbox <- roomMsg{kind: roomMsgLeave, connID: 1001, playerID: 1001}
			events := tick(t, room, sends, 1002)
			if len(events) == 0 || events[0].Type != "player_leave" || events[0].PlayerID != 1001 {
				t.Fatalf("1001 left during wiped: events %+v, want player_leave for 1001 first", events)
			}
			wantFinished(t, events[1:], "1001 left during wiped")
			wantKicked(t, room, 1001, KickLeft)
			wantKicked(t, room, 1002, KickRunOver)
		})
	}
}

// 倒计时里掉线照样回 waiting。重置后每人是新的 playerState，只有属于玩家本人的 handled 与 disconnectTimeAt 留下。
// （disconnectTimeAt 被清零的后果是席位永不过期，从外面观察不到，所以这里直接读字段。）
func TestRestartResetsPlayersButKeepsTheirOwnFields(t *testing.T) {
	room, sends, clock := startWipedRoom(t, []int{1001, 1002}, nil)
	for range 2 {
		room.inbox <- roomMsg{kind: roomMsgText, connID: 1002, playerID: 1002, data: "gg"}
	}
	sendRetry(room, 1001)
	sendRetry(room, 1002)
	tick(t, room, sends, 1001) // 1001 的第 1 条 text
	clock.advance(time.Second)
	dropAt := clock.now()
	room.inbox <- roomMsg{kind: roomMsgDisconnect, connID: 1002, playerID: 1002}
	syncInbox(t, room) // 断线时刻由房间读时钟决定：先让它处理完，再拨时钟
	clock.advance(retryDelay - time.Second)
	if events := tick(t, room, sends, 1001); len(events) == 0 || events[0].Phase != "waiting" { // 1001 的第 2 条 text
		t.Fatalf("events %+v, want phase waiting even though 1002 dropped", events)
	}
	stops[room]()
	for _, tc := range []struct {
		id      int
		handled int
		dropAt  time.Time
	}{{1001, 2, time.Time{}}, {1002, 2, dropAt}} {
		pos, facing := spawnForPlayer(room.roster, tc.id)
		want := playerState{handled: tc.handled, disconnectTimeAt: tc.dropAt, pos: pos, facing: facing, stamina: staminaMax, hp: playerMaxHP}
		if got := room.players[tc.id]; got == nil || *got != want {
			t.Errorf("player %d after restart = %+v, want %+v", tc.id, got, want)
		}
	}
}

// wiped 里掉线的人可以重连（快照：阶段 wiped、hp 0、剩余时间），重连后照样能投票。
func TestRejoinAndVoteDuringWiped(t *testing.T) {
	room, sends, _ := startWipedRoom(t, []int{1001}, nil)
	got := joinRoom(t, room, 77, 1002)
	if got.Err != nil || got.SnapShot.Phase != "wiped" || got.SnapShot.HP != 0 || got.SnapShot.RemainingMs != wipedDuration.Milliseconds() {
		t.Fatalf("rejoin during wiped = %+v, want phase wiped, hp 0, remaining_ms %d", got, wipedDuration.Milliseconds())
	}
	room.inbox <- roomMsg{kind: roomMsgRetry, connID: 77, playerID: 1002}
	votes := ofType(tick(t, room, sends, 1001), "retry_vote")
	if len(votes) != 1 || votes[0].PlayerID != 1002 || votes[0].Votes != 1 {
		t.Errorf("votes %+v, want 1002 counted after rejoining", votes)
	}
}

// 重开后再进雾门是全新的一局：新的 run_id，boss 整体换新（上一局叠的韧性不留），2 秒后才行动。
func TestRestartStartsFreshFight(t *testing.T) {
	room, sends, clock := startWipedRoom(t, []int{1001, 1002}, func(r *Room) {
		r.boss.poise = bossPoiseMax - 1 // 上一局叠了 5 层，掉层时刻在很远的将来
		r.boss.tickPoiseReduce = 1 << 40
	})
	sendRetry(room, 1001)
	sendRetry(room, 1002)
	tick(t, room, sends, 1001)
	clock.advance(retryDelay)
	tick(t, room, sends, 1001)
	room.inbox <- roomMsg{kind: roomMsgEnterBoss, connID: 1001, playerID: 1001}
	phases := ofType(tick(t, room, sends, 1001), "phase")
	if len(phases) != 1 || phases[0].Phase != "fighting" || phases[0].RemainingMs != fightDuration.Milliseconds() {
		t.Fatalf("phases %+v, want a new fight", phases)
	}
	stops[room]()
	b := room.boss
	if room.runID == 0 {
		t.Error("new fight has no run_id")
	}
	if b.hp != bossMaxHP || b.pos != bossSpawnPos || b.poise != 0 || b.tickPoiseReduce != 0 || b.isWeak || b.strikeOrder != nil {
		t.Errorf("boss carried state over: hp %d pos %v poise %d tickPoiseReduce %d weak %t strikes %v",
			b.hp, b.pos, b.poise, b.tickPoiseReduce, b.isWeak, b.strikeOrder)
	}
	if _, ok := room.roster[b.target]; !ok || b.rng == nil {
		t.Errorf("boss target %d rng %v, want a roster member and a seeded rng", b.target, b.rng)
	}
	if want := room.tick + bossFirstAttackDelay; b.wakeAt != want || b.nextAttack != want {
		t.Errorf("wakeAt %d nextAttack %d, want both %d", b.wakeAt, b.nextAttack, want)
	}
}
