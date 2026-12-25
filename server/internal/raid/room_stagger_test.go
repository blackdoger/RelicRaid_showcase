package raid

import (
	"testing"

	"relicraid/internal/protocol"
)

// 玩家硬直：被 boss 打中立即打断当前动作，进入 playerStagger 帧硬直。
// 硬直作为玩家动作表里的一项（roomMsgStagger）：不耗耐力、不能取消、不无敌，复用推进、结束与预输入。
// 硬直中不能走路、不能出手；硬直中再挨打重新计时；挨打不清空预输入（黑魂 3：挨打前按的翻滚在硬直结束时滚出），
// 硬直中新按的键按预输入窗口（最后 preInputWindow 帧）进槽。
//
// 时间轴：在 tick H 被打中，硬直第 k 帧在 tick H+k，第 playerStagger 帧（tick H+playerStagger）结束，
// 槽里有动作就在同一 tick 开始。客户端看到 player_hit 就知道进入硬直，不另发事件。

func staggerSpec() actionSpec { return actionSpecs[roomMsgStagger] }

func hitTicks(events []protocol.ResponseJson) []int64 { return ticksOf(ofType(events, "player_hit")) }

func TestStaggerValues(t *testing.T) {
	if playerStagger != 21 {
		t.Errorf("playerStagger=%d, want 21", playerStagger)
	}
	s := staggerSpec()
	if s.total() != playerStagger || s.stamina != 0 || s.cancelable != 0 {
		t.Errorf("stagger spec %+v, want %d frames in total, no stamina cost, not cancelable", s, playerStagger)
	}
	if isInvincible(&playerState{action: roomMsgStagger, actionFrame: 5}) {
		t.Error("a staggered player is invincible, want not")
	}
}

// 设计约束：命中后接上来的下一刀，前摇短于硬直就躲不掉（快刀、普通必中），否则有机会躲（慢刀）。
// 改了硬直或刀的帧数，这里会提醒手感变了。
func TestStaggerDecidesWhichFollowUpsAreTrueCombos(t *testing.T) {
	for k, wantTrue := range map[strikeKind]bool{strikeFast: true, strikeNormal: true, strikeSlow: false} {
		if got := bossStrikes[k].startup < playerStagger; got != wantTrue {
			t.Errorf("%s (startup %d) after a hit: true combo=%t, want %t (stagger %d)", strikeWireNames[k], bossStrikes[k].startup, got, wantTrue, playerStagger)
		}
	}
}

// 挨打打断攻击：那一刀不再造成伤害；硬直中按住方向也不走，硬直结束后的下一个 tick 才开始走。
func TestHitInterruptsAttackAndFreezes(t *testing.T) {
	r, send := startBossRoom(t, []strikeKind{strikeFast}, nil)
	fast := bossStrikes[strikeFast]
	hit := int64(1 + fast.startup + 1)
	press := int(hit) - attackSpec().startup // 出刀后本该在 hit+1 打中 boss，比 boss 的快刀晚一个 tick
	events := stepAndDrain(t, r, send, press-1)
	sendAttack(r, 1001)
	events = append(events, stepAndDrain(t, r, send, 1)...)
	sendMove(r, 1001, -1, 0)
	events = append(events, stepAndDrain(t, r, send, int(hit)+playerStagger+1-press)...)
	if got := hitTicks(events); len(got) != 1 || got[0] != hit {
		t.Fatalf("player hit on ticks %v, want [%d]", got, hit)
	}
	if res := ofType(events, "attack_result"); len(res) != 0 {
		t.Errorf("the interrupted attack still landed: %+v", res)
	}
	poses := ofType(events, "pos")
	if len(poses) != 1 || poses[0].Tick != hit+int64(playerStagger)+1 {
		t.Errorf("walked on ticks %v, want the first step on tick %d (right after the stagger)", ticksOf(poses), hit+int64(playerStagger)+1)
	}
}

// 命中那个 tick 先广播 player_hit，再广播 action stagger：客户端先看到挨打，再看到进入硬直。
// 任何 action 事件都必须带动作名（空名字客户端不知道播什么）。
func TestHitThenStaggerEvents(t *testing.T) {
	r, send := startBossRoom(t, []strikeKind{strikeFast}, nil)
	hit := int64(1 + bossStrikes[strikeFast].startup + 1)
	events := stepAndDrain(t, r, send, int(hit))
	var atHit []string
	for _, e := range events {
		if e.Type == "action" && e.Action == "" {
			t.Errorf("action event without a name: %+v", e)
		}
		if e.Tick == hit && (e.Type == "player_hit" || e.Type == "action") {
			atHit = append(atHit, e.Type+":"+e.Action)
		}
	}
	if len(atHit) != 2 || atHit[0] != "player_hit:" || atHit[1] != "action:stagger" {
		t.Errorf("events on the hit tick %v, want [player_hit: action:stagger]", atHit)
	}
}

// 硬直中按的翻滚：前段按的丢掉，最后 preInputWindow 帧里按的进槽，硬直结束那个 tick 滚出。
func TestPreInputDuringStagger(t *testing.T) {
	r, send := startBossRoom(t, []strikeKind{strikeFast}, nil)
	hit := 1 + bossStrikes[strikeFast].startup + 1
	early := hit + 1                                 // 硬直第 1 帧：还剩 playerStagger-1 帧，窗口没开
	inWindow := hit + playerStagger - preInputWindow // 还剩 preInputWindow 帧：窗口刚开
	events := stepAndDrain(t, r, send, early-1)
	sendRoll(r, 1001)
	events = append(events, stepAndDrain(t, r, send, inWindow-early)...)
	sendRoll(r, 1001)
	events = append(events, stepAndDrain(t, r, send, playerStagger+2)...)
	if got := actionTicks(events, "roll"); len(got) != 1 || got[0] != int64(hit+playerStagger) {
		t.Errorf("rolls started on ticks %v, want only the in-window press, on tick %d", got, hit+playerStagger)
	}
}

// 挨打不清空预输入：攻击后摇里排上的翻滚，被打断后在硬直结束时滚出。
func TestPreInputSurvivesHit(t *testing.T) {
	r, send := startBossRoom(t, []strikeKind{strikeSlow}, nil)
	hit := 1 + bossStrikes[strikeSlow].startup + 1
	press := hit - attackTotal() + preInputWindow/2 // 让慢刀落在攻击的预输入窗口之后、攻击结束之前
	queue := press + attackTotal() - preInputWindow + 1
	if queue >= hit || press+attackTotal() <= hit {
		t.Fatalf("timing assumption broken: queue on %d must come before the hit on %d, which must land before the attack ends on %d", queue, hit, press+attackTotal())
	}
	events := stepAndDrain(t, r, send, press-1)
	sendAttack(r, 1001)
	events = append(events, stepAndDrain(t, r, send, queue-press)...)
	sendRoll(r, 1001) // 进攻击的预输入槽
	events = append(events, stepAndDrain(t, r, send, hit+playerStagger+2-queue)...)
	if got := hitTicks(events); len(got) != 1 || got[0] != int64(hit) {
		t.Fatalf("player hit on ticks %v, want [%d]", got, hit)
	}
	if got := actionTicks(events, "roll"); len(got) != 1 || got[0] != int64(hit+playerStagger) {
		t.Errorf("rolls started on ticks %v, want the queued roll on tick %d, when the stagger ends", got, hit+playerStagger)
	}
}

// 硬直中再挨打重新计时：普通→快，快刀落在第一次硬直里，硬直从第二次命中重新算 playerStagger 帧。
func TestRehitRestartsStagger(t *testing.T) {
	r, send := startBossRoom(t, []strikeKind{strikeNormal, strikeFast}, nil)
	normal, fast := bossStrikes[strikeNormal], bossStrikes[strikeFast]
	first := 1 + normal.startup + 1
	second := 1 + normal.startup + normal.active + fast.startup + 1
	if second >= first+playerStagger {
		t.Fatalf("timing assumption broken: second hit %d must land inside the first stagger (ends %d)", second, first+playerStagger)
	}
	events := stepAndDrain(t, r, send, first)
	sendMove(r, 1001, -1, 0) // 第一次命中后按住方向
	events = append(events, stepAndDrain(t, r, send, second+playerStagger+1-first)...)
	if got := hitTicks(events); len(got) != 2 || got[0] != int64(first) || got[1] != int64(second) {
		t.Fatalf("player hit on ticks %v, want [%d %d]", got, first, second)
	}
	if poses := ofType(events, "pos"); len(poses) != 1 || poses[0].Tick != int64(second+playerStagger+1) {
		t.Errorf("walked on ticks %v, want the first step on tick %d (stagger restarted by the second hit)", ticksOf(poses), second+playerStagger+1)
	}
}

// 普通→慢：命中后慢刀可以躲，但要等一等再手动翻滚；挨打时乱按、在硬直结束就滚出去的翻滚，无敌结束得太早，会吃到慢刀。
// boss 贴着下墙站，后跳被墙挡住、原地不动，排除"滚出范围"。
func TestSlowFollowUpPunishesEarlyRoll(t *testing.T) {
	normal, slow := bossStrikes[strikeNormal], bossStrikes[strikeSlow]
	first := 1 + normal.startup + 1
	slowHit := 1 + normal.startup + normal.active + slow.startup + 1 // 慢刀判定第一帧
	staggerEnd := first + playerStagger
	cases := []struct {
		name     string
		press    int // 0 表示不按
		wantHits int
	}{
		{"no roll", 0, 2},
		{"roll queued during the stagger", staggerEnd - 2, 2},
		{"roll timed by hand", slowHit - 6, 1}, // 无敌覆盖 slowHit-1 .. slowHit+6，盖住整段判定
	}
	for _, c := range cases {
		r, send := startBossRoom(t, []strikeKind{strikeNormal, strikeSlow}, func(r *Room) {
			r.boss.pos = vector2{20, 1}
			r.players[1001].pos = vector2{20, 0}
			r.players[1001].facing = vector2{0, 1}
		})
		var events []protocol.ResponseJson
		if c.press > 0 {
			events = stepAndDrain(t, r, send, c.press-1)
			sendRoll(r, 1001)
			events = append(events, stepAndDrain(t, r, send, slowHit+10-(c.press-1))...)
		} else {
			events = stepAndDrain(t, r, send, slowHit+10)
		}
		if got := hitTicks(events); len(got) != c.wantHits {
			t.Errorf("%s: hit on ticks %v, want %d hits", c.name, got, c.wantHits)
		}
	}
}
