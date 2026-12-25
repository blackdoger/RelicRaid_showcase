package raid

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"relicraid/internal/protocol"
)

// boss 出招。一次出招随机 1~3 刀（等概率），从快刀、普通、慢刀里不重复地抽；
// 判定都是 5 帧；中间的刀判定一结束就在同一 tick 开始下一刀，只有最后一刀有 18 帧收招后摇；
// 收招后等 bossAttackInterval 帧才开始下一次出招。每一刀开始时转向目标、广播 boss_strike。
// 判定帧里，玩家在 boss 的扇形内、不在无敌帧、这一刀还没打中过他，就扣血并广播 player_hit。
//
// 测试约定：boss 开始一次出招时只调用一次 planStrikes(boss.rng) 决定这次的刀；
// 直接构造的 fighting 房间 boss.target 为 0，boss 不出招（旧测试不受影响）。

// startBossRoom 启动一个 fighting 房间，boss 已锁定 1001，在 tick 1 开始第一次出招，这次的刀是 plan。
// 玩家默认站 inReach（boss 正下方 1 格）、满血、满耐力。setup 在 go Run() 之前改房间。
func startBossRoom(t *testing.T, plan []strikeKind, setup func(*Room)) (*Room, chan protocol.ResponseJson) {
	t.Helper()
	room, sends := startFightRoomStopped(t, phaseFighting, []int{1001}, []int{1001})
	room.players[1001].hp = playerMaxHP
	room.boss.target = 1001
	room.boss.nextAttack = 1
	room.boss.rng = rngFor(t, plan)
	if setup != nil {
		setup(room)
	}
	go room.Run()
	t.Cleanup(func() { close(room.inbox); <-room.done })
	return room, sends[1001]
}

// rngFor 找一个种子，让 planStrikes 第一次调用正好返回 want，返回用这个种子新建的随机数源。
func rngFor(t *testing.T, want []strikeKind) *rand.Rand {
	t.Helper()
	for s := uint64(0); s < 100000; s++ {
		if slices.Equal(planStrikes(rand.New(rand.NewPCG(s, s))), want) {
			return rand.New(rand.NewPCG(s, s))
		}
	}
	t.Fatalf("no seed makes planStrikes return %v", want)
	return nil
}

func strikeTicks(events []protocol.ResponseJson) []int64 {
	return ticksOf(ofType(events, "boss_strike"))
}

func TestBossStrikeValues(t *testing.T) {
	want := map[strikeKind]bossStrike{
		strikeFast:   {startup: 12, active: 5, damage: 15},
		strikeNormal: {startup: 20, active: 5, damage: 30},
		strikeSlow:   {startup: 40, active: 5, damage: 50},
		strikeRead:   {startup: 2, active: 5, damage: 15},
	}
	if len(bossStrikes) != len(want) {
		t.Errorf("bossStrikes has %d entries, want %d", len(bossStrikes), len(want))
	}
	for k, w := range want {
		if got := bossStrikes[k]; got != w {
			t.Errorf("strike %d = %+v, want %+v", k, got, w)
		}
	}
	if strikeWireNames[strikeFast] != "fast" || strikeWireNames[strikeNormal] != "normal" || strikeWireNames[strikeSlow] != "slow" || strikeWireNames[strikeRead] != "read" {
		t.Errorf("strikeWireNames=%v, want fast/normal/slow/read", strikeWireNames)
	}
	if bossFinisherRecovery != 18 || bossAttackInterval != 36 || bossFirstAttackDelay != 2*ticksPerSecond {
		t.Errorf("recovery=%d interval=%d first delay=%d, want 18, 36, 2 seconds", bossFinisherRecovery, bossAttackInterval, bossFirstAttackDelay)
	}
	if bossAttackRange != 3 || math.Abs(bossAttackHalfAngle-math.Pi/4) > 1e-12 {
		t.Errorf("range=%v half angle=%v, want 3 and 45° (a 90° fan)", bossAttackRange, bossAttackHalfAngle)
	}
	if playerMaxHP != 100 {
		t.Errorf("playerMaxHP=%d, want 100", playerMaxHP)
	}
}

// 1~3 刀等概率，同一次出招里不重复；同一个种子结果相同；15 种组合都会出现。
func TestPlanStrikes(t *testing.T) {
	const n = 3000
	byLen := map[int]int{}
	combos := map[[3]strikeKind]bool{}
	for s := uint64(0); s < n; s++ {
		plan := planStrikes(rand.New(rand.NewPCG(s, s)))
		if again := planStrikes(rand.New(rand.NewPCG(s, s))); !slices.Equal(plan, again) {
			t.Fatalf("seed %d gave %v then %v, want the same plan", s, plan, again)
		}
		if len(plan) < 1 || len(plan) > 3 {
			t.Fatalf("seed %d: plan %v, want 1 to 3 strikes", s, plan)
		}
		seen := map[strikeKind]bool{}
		var key [3]strikeKind
		for i, k := range plan {
			if _, ok := bossStrikes[k]; !ok {
				t.Fatalf("seed %d: plan %v has unknown strike %d", s, plan, k)
			}
			if seen[k] {
				t.Fatalf("seed %d: plan %v repeats a strike", s, plan)
			}
			seen[k] = true
			key[i] = k
		}
		byLen[len(plan)]++
		combos[key] = true
	}
	for l := 1; l <= 3; l++ {
		if share := float64(byLen[l]) / n; share < 0.28 || share > 0.39 {
			t.Errorf("%d-strike plans: %.1f%%, want about one third", l, share*100)
		}
	}
	if len(combos) != 15 {
		t.Errorf("saw %d different plans, want all 15", len(combos))
	}
}

// 进雾门后第 2 秒 boss 第一次出招，目标是名单上的人；之前不出招。
func TestBossAttacksTwoSecondsIntoFight(t *testing.T) {
	room, sends := startFightRoom(t, phaseWaiting, 0, []int{1001, 1002}, []int{1001, 1002})
	room.inbox <- roomMsg{kind: roomMsgEnterBoss, connID: 1001, playerID: 1001}
	events := stepAndDrain(t, room, sends[1001], 1) // tick 1 开战
	events = append(events, stepAndDrain(t, room, sends[1001], bossFirstAttackDelay)...)
	strikes := ofType(events, "boss_strike")
	if len(strikes) != 1 || strikes[0].Tick != int64(1+bossFirstAttackDelay) {
		t.Fatalf("boss strikes on ticks %v, want the first one on tick %d", ticksOf(strikes), 1+bossFirstAttackDelay)
	}
	if p := strikes[0].PlayerID; p != 1001 && p != 1002 {
		t.Errorf("boss_strike targets %d, want a roster member", p)
	}
	if _, ok := map[string]bool{"fast": true, "normal": true, "slow": true}[strikes[0].Action]; !ok {
		t.Errorf("boss_strike action %q, want a strike name", strikes[0].Action)
	}
}

// 没开战（waiting），或者 boss 没有目标（直接构造的 fighting 房间），boss 都不出招。
func TestBossIdleWithoutFight(t *testing.T) {
	waiting, wsends := startFightRoom(t, phaseWaiting, 0, []int{1001}, []int{1001})
	fighting, fsends := startFightRoom(t, phaseFighting, bossMaxHP, []int{1001}, []int{1001})
	if got := strikeTicks(stepAndDrain(t, waiting, wsends[1001], 200)); len(got) != 0 {
		t.Errorf("waiting room: boss struck on ticks %v", got)
	}
	if got := strikeTicks(stepAndDrain(t, fighting, fsends[1001], 200)); len(got) != 0 {
		t.Errorf("fighting room without a target: boss struck on ticks %v", got)
	}
}

// 时间轴：慢→快→普通。中间的刀判定一结束就接下一刀；最后一刀收招 18 帧，再等 24 帧开始下一次出招。
func TestBossStrikeTimeline(t *testing.T) {
	plan := []strikeKind{strikeSlow, strikeFast, strikeNormal}
	r, send := startBossRoom(t, plan, nil) // 要在攻击范围内才出招，玩家留在 inReach（挨打、硬直不影响 boss 的时间轴）
	slow, fast, normal := bossStrikes[strikeSlow], bossStrikes[strikeFast], bossStrikes[strikeNormal]
	s1 := int64(1)
	s2 := s1 + int64(slow.startup+slow.active)
	s3 := s2 + int64(fast.startup+fast.active)
	next := s3 + int64(normal.startup+normal.active+bossFinisherRecovery+bossAttackInterval)
	var events []protocol.ResponseJson
	for i := 0; i < int(next)/20+1; i++ { // 分批推进、取走，免得下行队列积满
		events = append(events, stepAndDrain(t, r, send, 20)...)
	}
	strikes := ofType(events, "boss_strike")
	if len(strikes) < 4 {
		t.Fatalf("got strikes %v, want at least the 3 of the first attack and the start of the next", ticksOf(strikes))
	}
	if got := ticksOf(strikes[:4]); !slices.Equal(got, []int64{s1, s2, s3, next}) {
		t.Errorf("strikes on ticks %v, want %v", got, []int64{s1, s2, s3, next})
	}
	for i, k := range plan {
		if strikes[i].Action != strikeWireNames[k] || strikes[i].PlayerID != 1001 {
			t.Errorf("strike %d = %+v, want %s at 1001", i+1, strikes[i], strikeWireNames[k])
		}
	}
}

// 判定 5 帧里一直站在扇形内，也只挨一次：判定第一帧扣血，广播 player_hit（谁、伤害、剩余血量、tick）。
func TestBossHitsOncePerStrike(t *testing.T) {
	r, send := startBossRoom(t, []strikeKind{strikeNormal}, nil)
	normal := bossStrikes[strikeNormal]
	events := stepAndDrain(t, r, send, 1+normal.startup+normal.active+bossFinisherRecovery)
	hits := ofType(events, "player_hit")
	if len(hits) != 1 {
		t.Fatalf("got %d player_hit %+v, want exactly one for one strike", len(hits), hits)
	}
	h := hits[0]
	if h.PlayerID != 1001 || h.Damage != normal.damage || h.Tick != int64(1+normal.startup+1) || h.HP == nil || *h.HP != playerMaxHP-normal.damage {
		t.Errorf("hit %+v (hp %v), want 1001 taking %d on tick %d, hp %d", h, derefInt(h.HP), normal.damage, 1+normal.startup+1, playerMaxHP-normal.damage)
	}
}

// 三连每一刀各打中一次，伤害按各自的刀；血量最低到 0，不变负。
func TestBossComboDamageAndHPFloor(t *testing.T) {
	plan := []strikeKind{strikeFast, strikeNormal, strikeSlow}
	r, send := startBossRoom(t, plan, func(r *Room) { r.players[1001].hp = 60 })
	total := 1 + bossFinisherRecovery // 按帧数表计算总时长，避免依赖固定帧数。
	for _, k := range plan {
		total += bossStrikes[k].startup + bossStrikes[k].active
	}
	var events []protocol.ResponseJson
	for i := 0; i < total/20+1; i++ { // 分批推进、取走，免得下行队列积满
		events = append(events, stepAndDrain(t, r, send, 20)...)
	}
	hits := ofType(events, "player_hit")
	if len(hits) != 3 {
		t.Fatalf("got %d hits %+v, want one per strike", len(hits), hits)
	}
	wantHP := []int{60 - 15, 60 - 15 - 30, 0}
	for i, h := range hits {
		if h.Damage != bossStrikes[plan[i]].damage || h.HP == nil || *h.HP != wantHP[i] {
			t.Errorf("hit %d = %+v (hp %v), want damage %d, hp %d", i+1, h, derefInt(h.HP), bossStrikes[plan[i]].damage, wantHP[i])
		}
	}
}

// 每一刀开始时转向目标：boss 原本背对玩家，照样打中。
func TestBossTurnsToTarget(t *testing.T) {
	r, send := startBossRoom(t, []strikeKind{strikeFast}, func(r *Room) { r.boss.facing = vector2{0, 1} }) // 玩家在 -Y
	if hits := ofType(stepAndDrain(t, r, send, 40), "player_hit"); len(hits) != 1 {
		t.Errorf("got %+v, want the boss to turn and hit", hits)
	}
}

// 无敌帧盖住整段判定就躲开；不滚就挨打。boss 贴着下墙站，后跳被墙挡住、原地不动，排除"滚出了范围"。
func TestRollDodgesBossStrike(t *testing.T) {
	slow := bossStrikes[strikeSlow]
	first := 1 + slow.startup + 1 // 判定第一帧
	for _, roll := range []bool{false, true} {
		r, send := startBossRoom(t, []strikeKind{strikeSlow}, func(r *Room) {
			r.boss.pos = vector2{20, 1}
			r.players[1001].pos = vector2{20, 0}
			r.players[1001].facing = vector2{0, 1}
		})
		// 翻滚第 startup+1..startup+active 帧无敌：在 tick R 出手，无敌覆盖 R+5..R+16；要盖住 first..first+4，取 R = first-6。
		rollTick := first - 6
		events := stepAndDrain(t, r, send, rollTick-1)
		if roll {
			sendRoll(r, 1001)
		}
		events = append(events, stepAndDrain(t, r, send, 30)...)
		hits := ofType(events, "player_hit")
		if roll && len(hits) != 0 {
			t.Errorf("rolled through the strike but got hit: %+v", hits)
		}
		if !roll && len(hits) != 1 {
			t.Errorf("stood still and got %d hits, want 1", len(hits))
		}
	}
}

// 新玩家满血进场。
func TestNewPlayerHasFullHP(t *testing.T) {
	room := New("room_1", Config{})
	room.roster[1001] = struct{}{}
	joined := make(chan JoinResult, 1)
	room.inbox <- roomMsg{kind: roomMsgJoin, connID: 41, playerID: 1001, joined: joined, kicked: make(chan KickReason, 1), send: make(chan protocol.ResponseJson, 32)}
	manualTicks(room)
	go room.Run()
	<-joined
	close(room.inbox)
	<-room.done
	if got := room.players[1001].hp; got != playerMaxHP {
		t.Errorf("new player hp=%d, want %d", got, playerMaxHP)
	}
}
