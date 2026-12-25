package raid

import (
	"slices"
	"testing"

	"relicraid/internal/protocol"
)

// 死亡与胜利复活：
//   - HP 降到 0 的那一刻死亡：先广播 player_hit（hp 0），紧接着广播 player_dead；致命一击不进硬直（不发 action stagger）；
//   - 死亡打断当前动作（攻击、翻滚、硬直），清空预输入与移动方向；
//   - 死人的移动、攻击、翻滚静默丢弃（不回错误）：执行时要查（缓冲里排着的动作，执行前人可能已经死了）；
//   - 尸体不参与 boss 判定；目标死了，boss 把这一套打完，收招后从活着的人里重新随机选目标；
//   - 快照带自己的 hp（0 也发），掉线期间被打死、重连回来仍是死亡；
//   - 进入 rewarding 时所有人回满血、原地复活：phase rewarding 之后按 playerID 升序每人一条 player_revive（hp、pos）；
//   - 同一 tick 玩家打死 boss 与 boss 打死最后一个玩家：算玩家赢（tickActions 在 tickBoss 之前）。
//
// 测试约定："死没死"只看 hp == 0，不另设字段。

// startDeathRoom 启动一个 fighting 房间：1001 站 inReach、只剩 1 滴血，是 boss 的目标；
// 1002 满血、站在 boss 身后 (20,30)，不在扇形里，不挨打。boss 在 tick 1 开始出招，这次的刀是 plan。
func startDeathRoom(t *testing.T, plan []strikeKind, setup func(*Room)) (*Room, map[int]chan protocol.ResponseJson) {
	t.Helper()
	room, sends := startFightRoomStopped(t, phaseFighting, []int{1001, 1002}, []int{1001, 1002})
	room.players[1001].hp = 1
	room.players[1002].pos = vector2{20, 30}
	room.boss.target = 1001
	room.boss.nextAttack = 1
	room.boss.rng = rngFor(t, plan)
	if setup != nil {
		setup(room)
	}
	go room.Run()
	t.Cleanup(func() { close(room.inbox); <-room.done })
	return room, sends
}

// stepWatch 推进 n 个 tick，每 10 个 tick 取走所有人的事件（免得谁的下行队列积满被踢），返回 watch 收到的事件。
func stepWatch(t *testing.T, r *Room, sends map[int]chan protocol.ResponseJson, watch int, n int) []protocol.ResponseJson {
	t.Helper()
	var events []protocol.ResponseJson
	for done := 0; done < n; done += 10 {
		stepTicks(t, r, min(10, n-done))
		for p, send := range sends {
			got := drain(send)
			if p == watch {
				events = append(events, got...)
			}
		}
	}
	return events
}

func byPlayer(events []protocol.ResponseJson, player int) []protocol.ResponseJson {
	var out []protocol.ResponseJson
	for _, e := range events {
		if e.PlayerID == player {
			out = append(out, e)
		}
	}
	return out
}

func after(events []protocol.ResponseJson, tick int64) []protocol.ResponseJson {
	var out []protocol.ResponseJson
	for _, e := range events {
		if e.Tick > tick {
			out = append(out, e)
		}
	}
	return out
}

func typesOf(events []protocol.ResponseJson) []string {
	var out []string
	for _, e := range events {
		out = append(out, e.Type)
	}
	return out
}

// 致命一击：player_hit（hp 0）后紧跟 player_dead，同一 tick；不进硬直；队友还活着，不进 wiped。
func TestLethalHitKillsWithoutStagger(t *testing.T) {
	r, sends := startDeathRoom(t, []strikeKind{strikeFast}, nil)
	hitTick := int64(1 + bossStrikes[strikeFast].startup + 1)
	events := stepWatch(t, r, sends, 1002, 40)

	mine := byPlayer(events, 1001)
	i := slices.IndexFunc(mine, func(e protocol.ResponseJson) bool { return e.Type == "player_hit" })
	if i < 0 || i+1 >= len(mine) {
		t.Fatalf("events about 1001: %v, want player_hit then player_dead", typesOf(mine))
	}
	hit, dead := mine[i], mine[i+1]
	if hit.Tick != hitTick || hit.HP == nil || *hit.HP != 0 {
		t.Errorf("hit %+v (hp %v), want tick %d hp 0", hit, derefInt(hit.HP), hitTick)
	}
	if dead.Type != "player_dead" || dead.Tick != hitTick {
		t.Errorf("after the lethal hit got %+v, want player_dead on tick %d", dead, hitTick)
	}
	if acts := ofType(mine, "action"); len(acts) != 0 {
		t.Errorf("1001 got action events %+v, want none (a lethal hit does not stagger)", acts)
	}
	if phases := ofType(events, "phase"); len(phases) != 0 {
		t.Errorf("got %+v, want no phase change while 1002 is alive", phases)
	}
}

// 死亡打断正在做的动作：攻击的判定帧不再发生；硬直不会走完，硬直里排上的翻滚也不会滚出。
func TestDeathInterruptsCurrentAction(t *testing.T) {
	t.Run("attack", func(t *testing.T) {
		r, sends := startDeathRoom(t, []strikeKind{strikeFast}, nil)
		// 在死亡前 startup 帧出手，使判定落在死亡后一个 tick。
		death := 1 + bossStrikes[strikeFast].startup + 1
		press := death - attackSpec().startup
		events := stepWatch(t, r, sends, 1002, press-1)
		sendAttack(r, 1001)
		events = append(events, stepWatch(t, r, sends, 1002, 40)...)
		if got := ofType(events, "attack_result"); len(got) != 0 {
			t.Errorf("dead player's attack still landed: %+v", got)
		}
		if got := ofType(byPlayer(events, 1001), "action"); len(got) != 1 || got[0].Tick != int64(press) {
			t.Errorf("1001 actions %+v, want only the attack on tick %d", got, press)
		}
	})
	t.Run("stagger_with_queued_roll", func(t *testing.T) {
		// 慢刀打中（剩 1 血、进硬直）；快刀紧接着开始、在硬直结束前打中致死。
		// 在硬直的预输入窗口里按翻滚：如果死亡没打断硬直，硬直结束时会滚出来。
		// 按帧数表推导各事件的 tick。
		slow, fast := bossStrikes[strikeSlow], bossStrikes[strikeFast]
		slowHit := 1 + slow.startup + 1
		death := 1 + slow.startup + slow.active + fast.startup + 1
		staggerEnd := slowHit + playerStagger
		press := slowHit + playerStagger - preInputWindow // 硬直剩 preInputWindow 帧：刚进预输入窗口
		if !(slowHit < press && press < death && death < staggerEnd) {
			t.Fatalf("timing assumption broken: slow hit %d < roll press %d < death %d < stagger end %d", slowHit, press, death, staggerEnd)
		}
		r, sends := startDeathRoom(t, []strikeKind{strikeSlow, strikeFast}, func(r *Room) {
			r.players[1001].hp = slow.damage + 1
		})
		events := stepWatch(t, r, sends, 1002, press-1)
		sendRoll(r, 1001)
		events = append(events, stepWatch(t, r, sends, 1002, staggerEnd-press+2)...)
		deaths := ofType(events, "player_dead")
		if len(deaths) != 1 || deaths[0].Tick != int64(death) {
			t.Fatalf("deaths %+v, want 1001 dying on tick %d", deaths, death)
		}
		acts := ofType(byPlayer(events, 1001), "action")
		if len(acts) != 1 || acts[0].Action != "stagger" || acts[0].Tick != int64(slowHit) {
			t.Errorf("1001 actions %+v, want only the stagger from the slow hit on tick %d", acts, slowHit)
		}
	})
}

// 死人的移动、攻击、翻滚都静默丢弃：死前排在缓冲里、死的那个 tick 才执行的攻击也丢弃；不回 wrong_phase 之类的错误。
func TestDeadPlayerActionsDropped(t *testing.T) {
	r, sends := startDeathRoom(t, []strikeKind{strikeFast}, nil)
	hitTick := int64(1 + bossStrikes[strikeFast].startup + 1)
	sendMove(r, 1001, 1, 0) // 一直朝 +X 走，死后要停下
	// 看 1001 自己的队列：广播之外，回给他的错误也在里面。
	events := stepWatch(t, r, sends, 1001, int(hitTick)-1)
	sendAttack(r, 1001) // 进缓冲时还活着；tick 8 的 tickBoss 先把他打死，tickInputs 再执行这条
	events = append(events, stepWatch(t, r, sends, 1001, 1)...)
	if len(ofType(events, "player_dead")) != 1 {
		t.Fatalf("events %v, want 1001 dead on tick %d", typesOf(events), hitTick)
	}
	sendAttack(r, 1001)
	sendRoll(r, 1001)
	sendMove(r, 1001, 0, 1)
	events = append(events, stepWatch(t, r, sends, 1001, 30)...)

	mine := byPlayer(events, 1001)
	if got := ofType(mine, "action"); len(got) != 0 {
		t.Errorf("dead player acted: %+v", got)
	}
	if got := ofType(after(mine, hitTick), "pos"); len(got) != 0 {
		t.Errorf("dead player kept moving: %+v", got)
	}
	if got := ofType(events, "error"); len(got) != 0 {
		t.Errorf("dead player got errors %+v, want actions dropped silently", got)
	}
}

// 尸体不挨打；boss 把这一套打完（第二刀照样朝着尸体出），收招后的第一个空闲帧就改追活着的 1002
// （pickTarget 只从活着的人里选，不会先选中尸体再等下一帧重选）。
func TestCorpseIsNotHitAndBossRetargets(t *testing.T) {
	r, sends := startDeathRoom(t, []strikeKind{strikeFast, strikeNormal}, nil)
	// 第二套最早在 tick 213 开始，200 帧内 1002 至多挨一套（≤95 血），不会死。
	events := stepWatch(t, r, sends, 1002, 200)
	if hits := ofType(byPlayer(events, 1001), "player_hit"); len(hits) != 1 {
		t.Errorf("1001 hit %d times %+v, want once (a corpse is not hit)", len(hits), hits)
	}
	strikes := ofType(events, "boss_strike")
	if len(strikes) < 3 {
		t.Fatalf("boss strikes %+v, want the 2 of the first set and the start of the next", strikes)
	}
	if strikes[0].PlayerID != 1001 || strikes[1].PlayerID != 1001 {
		t.Errorf("first set targets %d, %d, want 1001 for both (finish the set)", strikes[0].PlayerID, strikes[1].PlayerID)
	}
	if strikes[2].PlayerID != 1002 {
		t.Errorf("next set targets %d, want the living 1002", strikes[2].PlayerID)
	}
	fast, normal := bossStrikes[strikeFast], bossStrikes[strikeNormal]
	setEnd := int64(1 + fast.startup + fast.active + normal.startup + normal.active + bossFinisherRecovery)
	if poses := ofType(events, "boss_pos"); len(poses) == 0 || poses[0].Tick != setEnd+1 {
		t.Errorf("boss moves on ticks %v, want the chase toward 1002 to start on tick %d", ticksOf(poses), setEnd+1)
	}
	if phases := ofType(events, "phase"); len(phases) != 0 {
		t.Errorf("got %+v, want no phase change while 1002 is alive", phases)
	}
}

// 快照带自己的 hp：掉线期间被打死的人，重连回来 hp 0（观战）；活着的人是当前血量。
func TestSnapshotCarriesOwnHP(t *testing.T) {
	room, sends := startFightRoomStopped(t, phaseFighting, []int{1001, 1002}, []int{1002})
	room.players[1001].hp = 1
	room.players[1002].pos = vector2{20, 30}
	room.boss.target = 1001 // 掉线的目标照样打
	room.boss.nextAttack = 1
	room.boss.rng = rngFor(t, []strikeKind{strikeFast})
	go room.Run()
	t.Cleanup(func() { close(room.inbox); <-room.done })
	if deaths := ofType(stepWatch(t, room, sends, 1002, 20), "player_dead"); len(deaths) != 1 || deaths[0].PlayerID != 1001 {
		t.Fatalf("deaths %+v, want the disconnected 1001 killed", deaths)
	}
	if got := joinRoom(t, room, 77, 1001); got.Err != nil || got.SnapShot.HP != 0 || got.SnapShot.Phase != "fighting" {
		t.Errorf("dead player rejoined with %+v, want phase fighting, hp 0", got)
	}
	room.inbox <- roomMsg{kind: roomMsgDisconnect, connID: 1002, playerID: 1002}
	if got := joinRoom(t, room, 78, 1002); got.Err != nil || got.SnapShot.HP != playerMaxHP {
		t.Errorf("living player rejoined with %+v, want hp %d", got, playerMaxHP)
	}
}

// 同一 tick：玩家这一刀打死 boss（tickActions），boss 这一刀本该打死最后一个玩家（tickBoss）——算玩家赢。
func TestSimultaneousKillGoesToPlayers(t *testing.T) {
	slowHit := 1 + bossStrikes[strikeSlow].startup + 1 // tick 22
	r, send := startBossRoom(t, []strikeKind{strikeSlow}, func(r *Room) {
		r.players[1001].hp = 1
		r.boss.hp = attackDamage
	})
	// 攻击在 tick S 出手，判定在 S+startup+1；让它落在 slowHit 上。
	attackTick := slowHit - attackSpec().startup - 1
	events := stepAndDrain(t, r, send, attackTick-1)
	sendAttack(r, 1001)
	events = append(events, stepAndDrain(t, r, send, 20)...)
	results := ofType(events, "attack_result")
	if len(results) != 1 || results[0].Tick != int64(slowHit) || results[0].BossHP == nil || *results[0].BossHP != 0 {
		t.Fatalf("attack results %+v, want the killing blow on tick %d", results, slowHit)
	}
	if got := ofType(events, "player_hit"); len(got) != 0 {
		t.Errorf("boss still hit after dying in the same tick: %+v", got)
	}
	if got := ofType(events, "player_dead"); len(got) != 0 {
		t.Errorf("player died in the tick the boss died: %+v", got)
	}
	if phases := ofType(events, "phase"); len(phases) != 1 || phases[0].Phase != "rewarding" {
		t.Errorf("phases %+v, want only rewarding", phases)
	}
}

// 打赢时所有人原地复活、回满血（活着受了伤的也回满）：phase rewarding 之后按 playerID 升序每人一条 player_revive；
// 复活的人可以重新走动。
func TestVictoryRevivesEveryone(t *testing.T) {
	r, sends := startDeathRoom(t, []strikeKind{strikeFast}, func(r *Room) {
		r.players[1002].pos = inReach // 和 1001 一起挨这一刀：1001 死，1002 掉血、硬直
		r.boss.hp = attackDamage
		// 硬直 21 帧后，1002 出手时 boss 已收招空闲，会读指令打断这一刀；这个测试看的是打赢后的复活，关掉读指令。
		r.boss.readCoolDownOverTick = readTestFar
	})
	staggerEnd := 1 + bossStrikes[strikeFast].startup + 1 + playerStagger // 1002 的硬直在这个 tick 结束
	events := stepWatch(t, r, sends, 1001, staggerEnd)
	sendAttack(r, 1002)
	events = append(events, stepWatch(t, r, sends, 1001, 20)...)
	if hits := ofType(byPlayer(events, 1002), "player_hit"); len(hits) != 1 || *hits[0].HP == playerMaxHP {
		t.Fatalf("1002 hits %+v, want 1002 wounded before the win", hits)
	}
	i := slices.IndexFunc(events, func(e protocol.ResponseJson) bool { return e.Type == "phase" && e.Phase == "rewarding" })
	if i < 0 || i+2 >= len(events) {
		t.Fatalf("events %v, want phase rewarding followed by two player_revive", typesOf(events))
	}
	for k, id := range []int{1001, 1002} {
		e := events[i+1+k]
		if e.Type != "player_revive" || e.PlayerID != id || e.HP == nil || *e.HP != playerMaxHP || e.Pos == nil || vec(e.Pos) != inReach {
			t.Errorf("event %d after rewarding = %+v (hp %v, pos %v), want player_revive of %d with hp %d at %v",
				k+1, e, derefInt(e.HP), e.Pos, id, playerMaxHP, inReach)
		}
	}
	sendMove(r, 1001, 1, 0)
	if got := ofType(byPlayer(stepWatch(t, r, sends, 1001, 5), 1001), "pos"); len(got) == 0 {
		t.Error("revived player could not move")
	}
}
