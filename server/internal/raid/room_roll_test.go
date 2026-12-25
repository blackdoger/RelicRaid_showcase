package raid

import (
	"testing"

	"relicraid/internal/protocol"
)

// 翻滚的时间轴：下蹲 startup、滚动 active、起身 recovery，和攻击共用推进与预输入。
// 滚动段同时是无敌段和位移段：每个滚动 tick 走 rollDistance/active，按轴夹在场地内。
// 有方向输入就朝那个方向滚（朝向随之改变）；没有就向朝向的反方向后跳（朝向不变）。
func rollSpec() actionSpec { return actionSpecs[roomMsgRoll] }
func rollTotal() int       { return rollSpec().total() }

func sendRoll(room *Room, player int) {
	room.inbox <- roomMsg{kind: roomMsgRoll, connID: player, playerID: player}
}

func actionTicks(events []protocol.ResponseJson, name string) []int64 {
	var out []int64
	for _, e := range ofType(events, "action") {
		if e.Action == name {
			out = append(out, e.Tick)
		}
	}
	return out
}

// 翻滚帧数据：4-12-4，消耗 15 耐力，位移 3 个单位。
func TestRollSpecValues(t *testing.T) {
	s := rollSpec()
	if s.startup != 4 || s.active != 12 || s.recovery != 4 || s.stamina != 15 {
		t.Errorf("roll spec %+v, want startup 4, active 12, recovery 4, stamina 15", s)
	}
	if rollDistance != 3 {
		t.Errorf("rollDistance=%v, want 3", rollDistance)
	}
}

// 无敌只在滚动段：第 startup+1 到第 startup+active 个动作 tick。下蹲、起身、攻击、空闲都不无敌。
func TestIsInvincibleOnlyWhileRolling(t *testing.T) {
	s, total := rollSpec(), rollTotal()
	for f := 0; f <= total; f++ {
		want := f > s.startup && f <= s.startup+s.active
		if got := isInvincible(&playerState{action: roomMsgRoll, actionFrame: f}); got != want {
			t.Errorf("rolling on frame %d: invincible=%t, want %t", f, got, want)
		}
	}
	for f := 0; f <= attackTotal(); f++ {
		if isInvincible(&playerState{action: roomMsgAttack, actionFrame: f}) {
			t.Errorf("attacking on frame %d is invincible, want not", f)
		}
	}
	if isInvincible(&playerState{}) {
		t.Error("an idle player is invincible, want not")
	}
}

// 出手那个 tick 广播 action roll、扣 15 耐力；翻滚不打 boss。
// 有方向就朝方向滚：位移只发生在滚动段，方向在出手那一刻锁定，滚到一半改方向不影响；
// 翻滚结束后的下一个 tick 按当时的方向接着走。
func TestRollMovesOnlyDuringActiveFrames(t *testing.T) {
	s, total := rollSpec(), rollTotal()
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, func(r *Room) { r.players[1001].pos = vector2{20, 20} })
	sendMove(room, 1001, 1, 0)
	sendRoll(room, 1001)
	events := stepAndDrain(t, room, sends[1001], 1) // tick 1：先走一步，再出手
	if len(events) != 2 || events[0].Type != "pos" || events[1].Type != "action" || events[1].Action != "roll" ||
		events[1].Tick != 1 || events[1].Stamina == nil || *events[1].Stamina != staminaMax-s.stamina {
		t.Fatalf("tick 1 got %+v, want pos then action roll with stamina %d", events, staminaMax-s.stamina)
	}
	turnTick := 1 + s.startup + 2 // 滚动段的第二个 tick 前改方向
	// 一直按着方向：3b-2 起翻滚在取消窗口第一帧（第 total-cancelable+1 个动作 tick）被移动取消，下一个 tick 开始走。
	walkTick := 1 + (total - s.cancelable + 1) + 1
	events = stepAndDrain(t, room, sends[1001], turnTick-2)
	sendMove(room, 1001, 0, 1)
	events = append(events, stepAndDrain(t, room, sends[1001], walkTick-turnTick+1)...)

	poses := ofType(events, "pos")
	var want []int64
	for k := s.startup + 1; k <= s.startup+s.active; k++ {
		want = append(want, int64(1+k))
	}
	want = append(want, int64(walkTick))
	if got := ticksOf(poses); len(got) != len(want) || got[0] != want[0] || got[len(got)-1] != want[len(want)-1] || len(got) != s.active+1 {
		t.Fatalf("pos events on ticks %v, want %v (only the rolling frames, then walking resumes)", got, want)
	}
	rolled := poses[s.active-1]
	if !nearly(rolled.Pos.X, 20+stepDist+rollDistance) || !nearly(rolled.Pos.Y, 20) {
		t.Errorf("after the roll at %+v, want (%.4f, 20): the direction is locked when the roll starts", *rolled.Pos, 20+stepDist+rollDistance)
	}
	walked := poses[s.active]
	if !nearly(walked.Pos.X, 20+stepDist+rollDistance) || !nearly(walked.Pos.Y, 20+stepDist) {
		t.Errorf("first walk after the roll at %+v, want one step along the new direction", *walked.Pos)
	}
	if hits := ofType(events, "attack_result"); len(hits) != 0 {
		t.Errorf("a roll hit the boss: %+v", hits)
	}
}

// 没有方向输入时后跳：朝朝向的反方向移动，朝向不变（连续两次后跳都往同一边退）。新玩家面朝 +Y。
func TestBackstepMovesAgainstFacing(t *testing.T) {
	total := rollTotal()
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, func(r *Room) { r.players[1001].pos = vector2{20, 20} })
	sendRoll(room, 1001)
	stepAndDrain(t, room, sends[1001], 1+total)
	sendRoll(room, 1001)
	poses := ofType(stepAndDrain(t, room, sends[1001], 1+total), "pos")
	if len(poses) == 0 {
		t.Fatal("the second backstep did not move")
	}
	if last := poses[len(poses)-1].Pos; !nearly(last.X, 20) || !nearly(last.Y, 20-2*rollDistance) {
		t.Errorf("after two backsteps at %+v, want (20, %.1f)", *last, 20-2*rollDistance)
	}
}

// 朝向只在真正走了一步的 tick 更新：攻击中按方向键不转身（那几帧没走），松手后后跳仍按最后走的方向退。
func TestFacingFollowsLastStepNotHeldInput(t *testing.T) {
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, func(r *Room) { r.players[1001].pos = vector2{20, 20} })
	sendMove(room, 1001, -1, 0)
	stepAndDrain(t, room, sends[1001], 1) // tick 1：向左走一步，面朝 -X
	sendMove(room, 1001, 0, 0)
	sendAttack(room, 1001)
	stepAndDrain(t, room, sends[1001], 1) // tick 2：出刀
	sendMove(room, 1001, 0, 1)            // 攻击中按上：不走，所以不转身
	stepAndDrain(t, room, sends[1001], 3)
	sendMove(room, 1001, 0, 0)
	stepAndDrain(t, room, sends[1001], attackTotal()-3) // 攻击在 tick 2+total 结束
	sendRoll(room, 1001)
	poses := ofType(stepAndDrain(t, room, sends[1001], 1+rollTotal()), "pos")
	if len(poses) == 0 {
		t.Fatal("the backstep did not move")
	}
	if last := poses[len(poses)-1].Pos; !nearly(last.X, 20-stepDist+rollDistance) || !nearly(last.Y, 20) {
		t.Errorf("backstep ended at %+v, want (%.4f, 20): away from the last walked direction (-X)", *last, 20-stepDist+rollDistance)
	}
}

// 朝某个方向翻滚后，朝向变成那个方向：攻击中按住右（不走、不转身），预输入的翻滚在攻击结束时朝右滚，
// 之后松手后跳，应往左退回原处。如果翻滚没有改朝向，后跳会沿出生朝向（+Y）的反方向退。
func TestRollTurnsFacingToRollDirection(t *testing.T) {
	total := attackTotal()
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, func(r *Room) { r.players[1001].pos = vector2{20, 20} })
	sendAttack(room, 1001)
	stepAndDrain(t, room, sends[1001], 1)
	sendMove(room, 1001, 1, 0)
	queueTick := total - preInputWindow + 1
	stepAndDrain(t, room, sends[1001], queueTick-2)
	sendRoll(room, 1001) // 进预输入槽，攻击在 tick 1+total 结束时朝右滚出
	events := stepAndDrain(t, room, sends[1001], 1+total-queueTick+1)
	if got := actionTicks(events, "roll"); len(got) != 1 || got[0] != int64(1+total) {
		t.Fatalf("roll started on ticks %v, want [%d]", got, 1+total)
	}
	sendMove(room, 1001, 0, 0)
	stepAndDrain(t, room, sends[1001], rollTotal())
	sendRoll(room, 1001)
	poses := ofType(stepAndDrain(t, room, sends[1001], 1+rollTotal()), "pos")
	if len(poses) == 0 {
		t.Fatal("the backstep did not move")
	}
	if last := poses[len(poses)-1].Pos; !nearly(last.X, 20) || !nearly(last.Y, 20) {
		t.Errorf("after rolling right then backstepping at %+v, want back at (20, 20)", *last)
	}
}

// 客户端发来的方向不一定是单位向量（moveDir 存原始值）。翻滚距离和之后的朝向都按归一化后的方向算：
// 朝 (3, 4) 滚完 3 个单位，再后跳退回原处。若朝向存了原始的 (3, 4)，后跳会退 5 倍远。
func TestRollNormalizesRawDirection(t *testing.T) {
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, func(r *Room) { r.players[1001].pos = vector2{20, 20} })
	r := rollTotal()
	sendMove(room, 1001, 3, 4)
	sendRoll(room, 1001)
	stepAndDrain(t, room, sends[1001], 1) // tick 1：先走一步（0.6, 0.8 方向），再出手
	sendMove(room, 1001, 0, 0)
	poses := ofType(stepAndDrain(t, room, sends[1001], r), "pos")
	if len(poses) == 0 {
		t.Fatal("the roll did not move")
	}
	afterWalk := vector2{20 + 0.6*stepDist, 20 + 0.8*stepDist}
	if last := poses[len(poses)-1].Pos; !nearly(last.X, afterWalk.X+0.6*rollDistance) || !nearly(last.Y, afterWalk.Y+0.8*rollDistance) {
		t.Fatalf("rolled to %+v, want %.4f, %.4f: a raw (3, 4) must roll %v units, not %v", *last, afterWalk.X+0.6*rollDistance, afterWalk.Y+0.8*rollDistance, rollDistance, 5*rollDistance)
	}
	sendRoll(room, 1001)
	poses = ofType(stepAndDrain(t, room, sends[1001], 1+r), "pos")
	if len(poses) == 0 {
		t.Fatal("the backstep did not move")
	}
	if last := poses[len(poses)-1].Pos; !nearly(last.X, afterWalk.X) || !nearly(last.Y, afterWalk.Y) {
		t.Errorf("backstepped to %+v, want back at %+v: facing must be the normalized roll direction", *last, afterWalk)
	}
}

// 翻滚和走路一样按轴夹在场地里。
func TestRollClampedAtWall(t *testing.T) {
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, func(r *Room) { r.players[1001].pos = vector2{arenaSize - 0.5, 20} })
	sendMove(room, 1001, 1, 0)
	sendRoll(room, 1001)
	poses := ofType(stepAndDrain(t, room, sends[1001], 1+rollTotal()), "pos")
	if len(poses) == 0 {
		t.Fatal("no pos events")
	}
	if last := poses[len(poses)-1].Pos; last.X != arenaSize || !nearly(last.Y, 20) {
		t.Errorf("rolled into the wall, ended at %+v, want (%v, 20)", *last, arenaSize)
	}
}

// 四面墙都要夹：X、Y 两个轴各自的上下界。只测一面墙时，另一个轴写错了也看不出来。
func TestRollClampedAtEveryWall(t *testing.T) {
	cases := []struct {
		name  string
		start vector2
		dir   vector2
		want  vector2
	}{
		{"right", vector2{arenaSize - 0.5, 20}, vector2{1, 0}, vector2{arenaSize, 20}},
		{"left", vector2{0.5, 20}, vector2{-1, 0}, vector2{0, 20}},
		{"top", vector2{20, arenaSize - 0.5}, vector2{0, 1}, vector2{20, arenaSize}},
		{"bottom", vector2{20, 0.5}, vector2{0, -1}, vector2{20, 0}},
	}
	for _, c := range cases {
		start := c.start
		room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, func(r *Room) { r.players[1001].pos = start })
		sendMove(room, 1001, c.dir.X, c.dir.Y)
		sendRoll(room, 1001)
		poses := ofType(stepAndDrain(t, room, sends[1001], 1+rollTotal()), "pos")
		if len(poses) == 0 {
			t.Errorf("%s wall: no pos events", c.name)
			continue
		}
		if last := poses[len(poses)-1].Pos; !nearly(last.X, c.want.X) || !nearly(last.Y, c.want.Y) {
			t.Errorf("%s wall: ended at %+v, want %+v", c.name, *last, c.want)
		}
	}
}

// 翻滚和攻击共用一个预输入槽：先按的翻滚占住，后按的攻击丢掉。
func TestRollSharesPreInputSlotWithAttack(t *testing.T) {
	total := attackTotal()
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, nil)
	queueTick := total - preInputWindow + 1
	sendAttack(room, 1001)
	events := stepAndDrain(t, room, sends[1001], queueTick-1)
	sendRoll(room, 1001)
	events = append(events, stepAndDrain(t, room, sends[1001], 1)...)
	sendAttack(room, 1001) // 槽已被翻滚占住
	events = append(events, stepAndDrain(t, room, sends[1001], 1+total-queueTick-1)...)
	events = append(events, stepAndDrain(t, room, sends[1001], rollTotal()+5)...)
	if got := actionTicks(events, "attack"); len(got) != 1 || got[0] != 1 {
		t.Errorf("attacks started on ticks %v, want [1]: the second attack found the slot taken", got)
	}
	if got := actionTicks(events, "roll"); len(got) != 1 || got[0] != int64(1+total) {
		t.Errorf("rolls started on ticks %v, want [%d]", got, 1+total)
	}
}

// 耐力为 0 时不能翻滚（和攻击同一条规则）。
func TestRollNeedsStamina(t *testing.T) {
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, func(r *Room) { r.players[1001].stamina = 0 })
	sendRoll(room, 1001)
	if got := ofType(stepAndDrain(t, room, sends[1001], 1), "action"); len(got) != 0 {
		t.Errorf("rolled with 0 stamina: %+v", got)
	}
}

// 只要能动就能翻滚：waiting、rewarding 里也行。
func TestRollOutsideFighting(t *testing.T) {
	for _, phase := range []roomPhase{phaseWaiting, phaseRewarding} {
		room, sends := startMoveRoom(t, phase, []int{1001}, vector2{20, 20})
		sendRoll(room, 1001)
		events := stepAndDrain(t, room, sends[1001], 1+rollTotal())
		if got := actionTicks(events, "roll"); len(got) != 1 {
			t.Errorf("phase %s: rolls %v, want one", phaseNames[phase], got)
		}
		if errs := ofType(events, "error"); len(errs) != 0 {
			t.Errorf("phase %s: got errors %+v", phaseNames[phase], errs)
		}
	}
}
