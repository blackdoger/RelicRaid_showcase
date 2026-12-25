package raid

import (
	"math/rand/v2"
	"testing"

	"relicraid/internal/protocol"
)

// boss 韧性与虚弱：
//   - 玩家的刀真正打中 boss（有 attack_result）才叠一层韧性，挥空不算；叠满 bossPoiseMax 层进入虚弱；
//   - 最后一次挨砍后 bossPoiseDecay 帧没再挨砍就掉一层，之后每 bossPoiseDecay 帧再掉一层；
//   - 虚弱持续 bossWeakTicks 帧：不出招，进入虚弱时打断正在出的招；照常扣血，但不叠层；
//   - 虚弱结束：从名单里随机重新锁定目标，bossFirstAttackDelay 帧后出招；
//     从这一刻起 bossPoiseCooldown 帧内挨砍不叠层（到点那一帧起可以叠）；
//   - 进入虚弱广播 boss_weak，恢复广播 boss_recover；层数不发给客户端。

// startPoiseRoom 启动一个 fighting 房间：1001 站在 boss 正下方、面朝 boss，砍得到 boss；
// 名单只有 1002（不在线），站在 boss 正上方、停下距离以内：boss 只会锁定他、朝他转身、不必追击，
// 1001 在 boss 身后，不会挨打、不会被打断。boss 一开始不行动（wakeAt、nextAttack 很远），只在虚弱结束后才按规则出招。
// 房间从 tick 0 开始。
func startPoiseRoom(t *testing.T) (*Room, chan protocol.ResponseJson) {
	t.Helper()
	room, sends := startFightRoomStopped(t, phaseFighting, []int{1002}, []int{1001})
	room.players[1001] = &playerState{stamina: 100000, pos: inReach, facing: vector2{0, 1}, hp: playerMaxHP}
	room.players[1002].pos = vector2{bossSpawnPos.X, bossSpawnPos.Y + 1.2}
	room.players[1002].hp = playerMaxHP
	room.boss.target = 1002
	room.boss.wakeAt = 1 << 40
	room.boss.nextAttack = 1 << 40
	room.boss.rng = rand.New(rand.NewPCG(1, 1))
	go room.Run()
	t.Cleanup(func() { close(room.inbox); <-room.done })
	return room, sends[1001]
}

// swingEvery 是两刀之间的帧数：一整段攻击做完，下一个 tick 正好空闲。
func swingEvery() int { return attackTotal() + 1 }

// hitBoss 连砍 n 刀：每刀先发攻击、再推进 swingEvery() 帧。从 tick c 开始调用，
// 第 k 刀（从 1 数）在 tick c+1 出手、c+(k-1)*swingEvery()+1+startup+1 打中，调用结束时房间在 tick c+n*swingEvery()。
func hitBoss(t *testing.T, r *Room, send chan protocol.ResponseJson, n int) []protocol.ResponseJson {
	t.Helper()
	var events []protocol.ResponseJson
	for i := 0; i < n; i++ {
		sendAttack(r, 1001)
		events = append(events, stepAndDrain(t, r, send, swingEvery())...)
	}
	return events
}

// hitTickOf 是从 tick 0 开始连砍时第 k 刀（从 1 数）打中的 tick。
func hitTickOf(k int) int64 { return int64((k-1)*swingEvery() + 1 + attackSpec().startup + 1) }

func eventTicks(events []protocol.ResponseJson, typ string) []int64 {
	return ticksOf(ofType(events, typ))
}

func TestPoiseValues(t *testing.T) {
	if bossPoiseMax != 6 || bossPoiseDecay != 2*ticksPerSecond || bossWeakTicks != 3*ticksPerSecond || bossPoiseCooldown != 10*ticksPerSecond {
		t.Errorf("poise max=%d decay=%d weak=%d cooldown=%d, want 6, 2s, 3s, 10s", bossPoiseMax, bossPoiseDecay, bossWeakTicks, bossPoiseCooldown)
	}
}

// 连砍 6 刀（每刀间隔 1 秒，不会掉层）：第 6 刀打中的那个 tick 进入虚弱，attack_result 在前、boss_weak 在后。
func TestSixHitsMakeBossWeak(t *testing.T) {
	r, send := startPoiseRoom(t)
	events := hitBoss(t, r, send, bossPoiseMax)
	hits := eventTicks(events, "attack_result")
	weak := eventTicks(events, "boss_weak")
	if len(hits) != bossPoiseMax || len(weak) != 1 || weak[0] != hits[bossPoiseMax-1] {
		t.Fatalf("hits %v, boss_weak %v, want weak on the tick of the 6th hit", hits, weak)
	}
	for i, e := range events {
		if e.Type == "boss_weak" && (i == 0 || events[i-1].Type != "attack_result") {
			t.Errorf("boss_weak not right after the attack_result that caused it: %+v", events)
		}
	}
}

// 挥空不叠层：背对 boss 砍 6 刀，boss 不虚弱。
func TestMissesDoNotBuildPoise(t *testing.T) {
	r, send := startPoiseRoom(t)
	sendMove(r, 1001, 0, -1) // 转身背对 boss（走一步、朝 -Y）
	stepAndDrain(t, r, send, 1)
	sendMove(r, 1001, 0, 0)
	events := hitBoss(t, r, send, bossPoiseMax)
	if res := ofType(events, "attack_result"); len(res) != 0 {
		t.Fatalf("swings facing away still hit: %+v", res)
	}
	if weak := ofType(events, "boss_weak"); len(weak) != 0 {
		t.Errorf("boss became weak from misses: %+v", weak)
	}
}

// 掉层：第 5 刀之后隔 W 帧再砍。W < 2 秒不掉层，再 1 刀就虚弱；
// 隔 2 秒多掉 1 层，要 2 刀；隔 4 秒多（第一次掉层后又过 2 秒）掉 2 层，要 3 刀。
func TestPoiseDecaysAfterTwoSeconds(t *testing.T) {
	cases := []struct {
		wait int // 下一刀打中距第 5 刀打中的帧数
		need int // 还要几刀才虚弱
	}{
		{bossPoiseDecay - 8, 1},
		{bossPoiseDecay + 5, 2},
		{2*bossPoiseDecay + 5, 3},
	}
	for _, c := range cases {
		r, send := startPoiseRoom(t)
		hitBoss(t, r, send, bossPoiseMax-1)
		now := int64((bossPoiseMax - 1) * swingEvery())
		next := hitTickOf(bossPoiseMax-1) + int64(c.wait) // 下一刀打中的 tick
		start := next - int64(attackSpec().startup+1)     // 它出手的 tick
		stepAndDrain(t, r, send, int(start-1-now))
		more := hitBoss(t, r, send, c.need+1)
		hits := eventTicks(more, "attack_result")
		weak := eventTicks(more, "boss_weak")
		if len(hits) < c.need || hits[0] != next || len(weak) != 1 || weak[0] != hits[c.need-1] {
			t.Errorf("next hit %d frames after the 5th: hits %v, weak %v, want the first hit on %d and weak on hit #%d", c.wait, hits, weak, next, c.need)
		}
	}
}

// 虚弱 3 秒：期间不出招；恢复时广播 boss_recover，重新锁定名单上的人，2 秒后出招。
func TestWeaknessLastsThreeSecondsThenAttacks(t *testing.T) {
	r, send := startPoiseRoom(t)
	events := hitBoss(t, r, send, bossPoiseMax)
	weak := hitTickOf(bossPoiseMax)
	recover := weak + bossWeakTicks
	attack := recover + bossFirstAttackDelay
	now := int64(bossPoiseMax * swingEvery())
	events = append(events, stepAndDrain(t, r, send, int(attack-now)+2)...)
	if got := eventTicks(events, "boss_weak"); len(got) != 1 || got[0] != weak {
		t.Fatalf("boss_weak on ticks %v, want [%d]", got, weak)
	}
	if got := eventTicks(events, "boss_recover"); len(got) != 1 || got[0] != recover {
		t.Errorf("boss_recover on ticks %v, want [%d]", got, recover)
	}
	strikes := ofType(events, "boss_strike")
	if len(strikes) != 1 || strikes[0].Tick != attack || strikes[0].PlayerID != 1002 {
		t.Errorf("boss strikes %+v, want the first one on tick %d at a roster member (1002)", strikes, attack)
	}
}

// 虚弱结束时重新随机锁定目标：名单 [1001 1002]，原来锁定 1002。约定恢复时对排好序的名单调用一次 rng.IntN(人数)，
// 找一个让结果落到 1001 的种子，恢复后的第一刀就应该打 1001——证明真的重新选了，而不是沿用原来的目标。
func TestRetargetAfterWeakness(t *testing.T) {
	var seed uint64
	for seed = 0; rand.New(rand.NewPCG(seed, seed)).IntN(2) != 0; seed++ {
	}
	room, sends := startFightRoomStopped(t, phaseFighting, []int{1001, 1002}, []int{1001})
	room.players[1001].stamina = 100000
	room.players[1001].hp = playerMaxHP
	room.players[1002].pos = vector2{35, 35}
	room.boss.target = 1002
	room.boss.wakeAt = 1 << 40
	room.boss.nextAttack = 1 << 40
	room.boss.rng = rand.New(rand.NewPCG(seed, seed))
	go room.Run()
	t.Cleanup(func() { close(room.inbox); <-room.done })
	send := sends[1001]
	events := hitBoss(t, room, send, bossPoiseMax)
	attack := hitTickOf(bossPoiseMax) + bossWeakTicks + bossFirstAttackDelay
	events = append(events, stepAndDrain(t, room, send, int(attack)-bossPoiseMax*swingEvery())...)
	strikes := ofType(events, "boss_strike")
	if len(strikes) != 1 || strikes[0].PlayerID != 1001 {
		t.Errorf("first strike after the weakness %+v, want it aimed at 1001 (re-picked from the roster)", strikes)
	}
}

// 虚弱中照常扣血但不叠层；恢复后 10 秒内也不叠层；到点后再砍 6 刀才又虚弱。
func TestNoPoiseWhileWeakOrCoolingDown(t *testing.T) {
	r, send := startPoiseRoom(t)
	var events []protocol.ResponseJson
	events = append(events, hitBoss(t, r, send, 30)...)
	hits := ofType(events, "attack_result")
	weak := eventTicks(events, "boss_weak")
	if len(weak) < 2 {
		t.Fatalf("boss_weak on ticks %v, want a second weakness after the cooldown", weak)
	}
	recover := weak[0] + bossWeakTicks
	cooldownEnd := recover + bossPoiseCooldown
	// 第二次虚弱 = 从 cooldownEnd 起（含）第 6 次打中。
	var counted []int64
	for _, h := range hits {
		if h.Tick >= cooldownEnd {
			counted = append(counted, h.Tick)
		}
	}
	if len(counted) < bossPoiseMax || weak[1] != counted[bossPoiseMax-1] {
		t.Errorf("second boss_weak on %d, want on the 6th hit from tick %d (hits counted: %v)", weak[1], cooldownEnd, counted)
	}
	// 虚弱中的刀照常扣血。
	for i := 1; i < len(hits); i++ {
		if *hits[i].BossHP != *hits[i-1].BossHP-attackDamage {
			t.Errorf("hit %d did not lower boss hp: %d -> %d", i, *hits[i-1].BossHP, *hits[i].BossHP)
		}
	}
}

// 进入虚弱时打断 boss 正在出的招：先砍 5 刀（boss 还没开始出招），boss 在第 6 刀出手的同一 tick 开始慢刀，
// 第 6 刀在慢刀前摇里打中、boss 虚弱，慢刀的判定不再生效，恢复后也不接着打完。
// boss 会读目标的攻击，所以砍的人（1001）不是目标；目标 1002 站在 boss 另一侧的攻击距离内（同 startPoiseRoom）。
func TestWeaknessInterruptsStrike(t *testing.T) {
	start := int64((bossPoiseMax-1)*swingEvery() + 1) // 第 6 刀出手、boss 开始慢刀的 tick
	r, sends := startFightRoomStopped(t, phaseFighting, []int{1002}, []int{1001})
	r.players[1001] = &playerState{stamina: 100000, pos: inReach, facing: vector2{0, 1}, hp: playerMaxHP} // 6 刀要 120 耐力，连砍时不回耐力
	r.players[1002].pos = vector2{bossSpawnPos.X, bossSpawnPos.Y + 1.2}
	r.boss.target = 1002
	r.boss.nextAttack = start
	r.boss.rng = rngFor(t, []strikeKind{strikeSlow})
	go r.Run()
	t.Cleanup(func() { close(r.inbox); <-r.done })
	send := sends[1001]
	events := hitBoss(t, r, send, bossPoiseMax-1)
	sendAttack(r, 1001)
	weak := hitTickOf(bossPoiseMax)
	if weak >= start+int64(bossStrikes[strikeSlow].startup)+1 {
		t.Fatalf("timing assumption broken: the 6th hit on %d must land before the slow strike's first active tick", weak)
	}
	events = append(events, stepAndDrain(t, r, send, int(weak+bossWeakTicks+bossFirstAttackDelay-1-start+1))...)
	if got := eventTicks(events, "boss_strike"); len(got) != 1 || got[0] != start {
		t.Fatalf("boss strikes on ticks %v, want the slow strike to start on %d", got, start)
	}
	if got := eventTicks(events, "boss_weak"); len(got) != 1 || got[0] != weak {
		t.Fatalf("boss_weak on ticks %v, want [%d]", got, weak)
	}
	if hits := ofType(events, "player_hit"); len(hits) != 0 {
		t.Errorf("the interrupted slow strike still hit: %+v", hits)
	}
}
