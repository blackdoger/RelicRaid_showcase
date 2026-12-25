package raid

import (
	"slices"
	"testing"

	"relicraid/internal/protocol"
)

// 读指令：
//   - boss 空闲时（没在出招、不虚弱、已过 wakeAt），当前目标在攻击距离内"刚按下"攻击
//     （action == roomMsgAttack && actionFrame <= 1），boss 立刻出一招 strikeRead 反击；
//   - 反击只有一刀，不调用 planStrikes（不消耗 boss.rng），之后照常收招 bossFinisherRecovery、间隔 bossAttackInterval；
//   - 只读当前目标；翻滚不读；出招中（前摇、判定、收招）不读；
//   - 冷却 5 秒：在 tick R 读到，R+120 之前不再读，R+120 当 tick 可以读。
//
// 时间轴约定：在 tick X 开始的普通攻击（tickInputs 里），boss 在 X+1 看到 actionFrame 1；
// 预输入在 tickActions 里开始（tickBoss 之前），boss 同一 tick 看到 actionFrame 0。

const readTestFar = int64(1) << 40 // 不会到的 tick：boss 不主动出招 / 不醒 / 不从虚弱恢复

// startIdleBossRoom 与 startBossRoom 相同，但 boss 不会主动出招（nextAttack 设到很远）。
// plan 是读指令之后第一次正常出招的刀（planStrikes 第一次调用的结果）。
func startIdleBossRoom(t *testing.T, plan []strikeKind, setup func(*Room)) (*Room, chan protocol.ResponseJson) {
	t.Helper()
	return startBossRoom(t, plan, func(r *Room) {
		r.boss.nextAttack = readTestFar
		if setup != nil {
			setup(r)
		}
	})
}

// attackAt 推进到 tick at-1，发一次攻击（tick at 在 tickInputs 里开始），再推进到 tick until，返回这期间的事件。
func attackAt(t *testing.T, r *Room, send chan protocol.ResponseJson, at, until int64) []protocol.ResponseJson {
	t.Helper()
	events := stepAll(t, r, send, int(at-1-r.tick))
	sendAttack(r, 1001)
	return append(events, stepAll(t, r, send, int(until-r.tick))...)
}

// 空闲时目标按攻击：下一 tick 出读指令刀，startup+1 帧后打中，玩家这一刀被硬直打断、打不出去。
// 反击后照常收招 + 间隔，下一次正常出招用的是 planStrikes 第一次调用的结果（反击没有消耗随机数）。
func TestBossReadsIdleAttack(t *testing.T) {
	r, send := startIdleBossRoom(t, []strikeKind{strikeNormal}, nil)
	fast := bossStrikes[strikeRead]
	read := int64(2)
	hit := read + int64(fast.startup) + 1
	if hit >= int64(1+attackSpec().startup+1) {
		t.Fatalf("read strike lands on tick %d, not before the player's attack on tick %d: it cannot interrupt greed", hit, 1+attackSpec().startup+1)
	}
	next := read + int64(fast.startup+fast.active+bossFinisherRecovery+bossAttackInterval)
	events := attackAt(t, r, send, 1, next)

	strikes := ofType(events, "boss_strike")
	if len(strikes) != 2 || strikes[0].Tick != read || strikes[0].Action != "read" || strikes[0].PlayerID != 1001 {
		t.Fatalf("boss_strike %+v, want read at 1001 on tick %d (the tick after the attack started), then the next attack", strikes, read)
	}
	if strikes[1].Tick != next || strikes[1].Action != "normal" {
		t.Errorf("next strike %+v, want normal on tick %d: recovery + interval as usual, plan taken from the first planStrikes call", strikes[1], next)
	}
	hits := ofType(events, "player_hit")
	if len(hits) == 0 || hits[0].Tick != hit || hits[0].Damage != fast.damage {
		t.Errorf("player_hit %+v, want %d damage on tick %d", hits, fast.damage, hit)
	}
	if got := actionTicks(events, "stagger"); len(got) == 0 || got[0] != hit {
		t.Errorf("stagger on ticks %v, want %d", got, hit)
	}
	if res := ofType(events, "attack_result"); len(res) != 0 {
		t.Errorf("attack_result %+v: the read attack should be interrupted before it lands", res)
	}
}

// 预输入在 tickActions 里开始（boss 同一 tick 看到 actionFrame 0），boss 在同一 tick 反击。翻滚本身不读。
// boss 贴着下墙，后跳被墙挡住，玩家一直在攻击距离内。
func TestBossReadsBufferedAttack(t *testing.T) {
	r, send := startIdleBossRoom(t, []strikeKind{strikeFast}, func(r *Room) {
		r.boss.pos = vector2{20, 1}
		r.players[1001].pos = vector2{20, 0}
		r.players[1001].facing = vector2{0, 1}
	})
	sendRoll(r, 1001)                             // tick 1 开始翻滚
	press := 1 + rollTotal() - preInputWindow + 1 // 已进预输入窗口
	events := stepAll(t, r, send, press-1)
	sendAttack(r, 1001) // 进预输入，翻滚可取消时从预输入开始攻击
	events = append(events, stepAll(t, r, send, 30)...)

	attacks := actionTicks(events, "attack")
	if len(attacks) == 0 {
		t.Fatalf("the buffered attack never started: %v", typesOf(events))
	}
	if got := strikeTicks(events); len(got) != 1 || got[0] != attacks[0] {
		t.Errorf("boss_strike on ticks %v, want exactly one on tick %d, the tick the buffered attack started (and none for the roll)", got, attacks[0])
	}
}

// 出招中不读：boss 的前摇里按攻击、后摇里按攻击都不触发反击。
// 后摇那一刀在 boss 恢复空闲时还在前摇里（actionFrame 4），这是合法的抓后摇，不能当成贪刀。
func TestBossDoesNotReadWhileStriking(t *testing.T) {
	fast := bossStrikes[strikeFast]
	end := int64(1 + fast.startup + fast.active + bossFinisherRecovery) // 收招结束、strikeOrder 清空的 tick
	next := end + bossAttackInterval
	for _, c := range []struct {
		name string
		at   int64
	}{
		{"startup", 2},
		{"recovery straddling the end", end - 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, send := startBossRoom(t, []strikeKind{strikeFast}, nil) // tick 1 正常出一刀快刀
			events := attackAt(t, r, send, c.at, next-1)
			if got := strikeTicks(events); !slices.Equal(got, []int64{1}) {
				t.Errorf("boss_strike on ticks %v, want only the planned one on tick 1", got)
			}
		})
	}
}

// 只读当前目标：另一个人按攻击不读；目标按攻击照读。
func TestBossReadsOnlyTarget(t *testing.T) {
	r, sends := startFightRoomStopped(t, phaseFighting, []int{1001, 1002}, []int{1001, 1002})
	r.boss.target = 1001
	r.boss.nextAttack = readTestFar
	r.boss.rng = rngFor(t, []strikeKind{strikeFast})
	go r.Run()
	t.Cleanup(func() { close(r.inbox); <-r.done })

	r.inbox <- roomMsg{kind: roomMsgAttack, connID: 1002, playerID: 1002} // tick 1
	events := stepWatch(t, r, sends, 1001, 30)
	if got := strikeTicks(events); len(got) != 0 {
		t.Fatalf("boss_strike on ticks %v after the non-target attacked, want none", got)
	}
	sendAttack(r, 1001) // tick 31
	events = stepWatch(t, r, sends, 1001, 10)
	if s := ofType(events, "boss_strike"); len(s) != 1 || s[0].Tick != 32 || s[0].PlayerID != 1001 {
		t.Errorf("boss_strike %+v, want one at 1001 on tick 32", s)
	}
}

// 不读的情况：目标在攻击距离外、boss 还没醒、boss 虚弱中。
func TestBossDoesNotReadWhenNotIdleOrOutOfRange(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(*Room)
	}{
		{"out of range", func(r *Room) { r.players[1001].pos = vector2{20, 15} }}, // 距离 5
		{"asleep", func(r *Room) { r.boss.wakeAt = readTestFar }},
		{"weak", func(r *Room) { r.boss.isWeak = true; r.boss.weakOverTick = readTestFar }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, send := startIdleBossRoom(t, []strikeKind{strikeFast}, c.setup)
			if got := strikeTicks(attackAt(t, r, send, 1, 30)); len(got) != 0 {
				t.Errorf("boss_strike on ticks %v, want none", got)
			}
		})
	}
}

// 冷却 5 秒：在 tick R 读到，R+119 看到的攻击不读，R+120 看到的读。
// 时间轴：R=2 反击；收招 + 间隔后正常出一刀快刀；那一刀收招之后、下一次出招之前 boss 空闲，R+119/R+120 要落在这段里。
func TestBossReadCooldown(t *testing.T) {
	const cooldown = 5 * ticksPerSecond
	read := int64(2)
	for _, c := range []struct {
		name   string
		seenAt int64
		read   bool
	}{
		{"one tick before cooldown ends", read + cooldown - 1, false},
		{"cooldown ended", read + cooldown, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, send := startIdleBossRoom(t, []strikeKind{strikeFast}, nil)
			events := attackAt(t, r, send, 1, c.seenAt-2)
			events = append(events, attackAt(t, r, send, c.seenAt-1, c.seenAt+5)...)
			rs, fast := bossStrikes[strikeRead], bossStrikes[strikeFast]
			planned := read + int64(rs.startup+rs.active+bossFinisherRecovery+bossAttackInterval)
			idleFrom := planned + int64(fast.startup+fast.active+bossFinisherRecovery)
			if !(idleFrom <= read+cooldown-1 && read+cooldown < idleFrom+bossAttackInterval) {
				t.Fatalf("timing assumption broken: boss idle %d..%d must cover ticks %d and %d", idleFrom, idleFrom+bossAttackInterval-1, read+cooldown-1, read+cooldown)
			}
			want := []int64{read, planned}
			if c.read {
				want = append(want, c.seenAt)
			}
			if got := strikeTicks(events); !slices.Equal(got, want) {
				t.Errorf("boss_strike on ticks %v, want %v", got, want)
			}
		})
	}
}
