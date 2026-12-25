package main

import (
	"relicraid/internal/protocol"
	"testing"
	"time"
)

const testPlayer = 2001
const teammate = 2002

var t0 = time.Unix(1_000_000, 0)

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }

// types 只取请求类型，便于比较
func types(reqs []protocol.RequestJson) []string {
	var out []string
	for _, r := range reqs {
		out = append(out, r.Type)
	}
	return out
}

func expectSend(t *testing.T, label string, got []protocol.RequestJson, want ...string) {
	t.Helper()
	g := types(got)
	if len(g) != len(want) {
		t.Fatalf("%s: 发出 %v，期望 %v", label, g, want)
	}
	for i := range g {
		if g[i] != want[i] {
			t.Fatalf("%s: 发出 %v，期望 %v", label, g, want)
		}
	}
}

func phaseMsg(p string) protocol.ResponseJson { return protocol.ResponseJson{Type: "phase", Phase: p} }

func actionMsg(player int, action string) protocol.ResponseJson {
	return protocol.ResponseJson{Type: "action", PlayerID: player, Action: action}
}

// fightingBot 返回一个已进入 fighting、还没发过 attack 的机器人
func fightingBot() *bot {
	b := newBot(testPlayer)
	b.onMessage(protocol.ResponseJson{Type: "joined", State: &protocol.PlayerSnapShot{Phase: "waiting"}}, t0)
	b.onMessage(phaseMsg("fighting"), t0)
	return b
}

func TestBotPongInAnyPhase(t *testing.T) {
	b := newBot(testPlayer)
	expectSend(t, "进房前", b.onMessage(protocol.ResponseJson{Type: "ping"}, t0), "pong")
	b = fightingBot()
	expectSend(t, "fighting", b.onMessage(protocol.ResponseJson{Type: "ping"}, t0), "pong")
}

func TestBotSendsNothingBeforeJoined(t *testing.T) {
	b := newBot(testPlayer)
	expectSend(t, "进房前", b.onTick(t0))
}

func TestBotWaitingRetriesEnterBoss(t *testing.T) {
	b := newBot(testPlayer)
	b.onMessage(protocol.ResponseJson{Type: "joined", State: &protocol.PlayerSnapShot{Phase: "waiting"}}, t0)
	expectSend(t, "第一拍", b.onTick(t0), "enter_boss")
	// not_all_present 是 error，机器人不回复，阶段不变
	expectSend(t, "not_all_present", b.onMessage(protocol.ResponseJson{Type: "error", Code: "not_all_present"}, t0.Add(ms(5))))
	expectSend(t, "100ms 后", b.onTick(t0.Add(ms(100))))
	expectSend(t, "600ms 后", b.onTick(t0.Add(ms(600))), "enter_boss")
	b.onMessage(phaseMsg("fighting"), t0.Add(ms(650)))
	expectSend(t, "开战后", b.onTick(t0.Add(ms(1200))), "attack")
}

func TestBotAttackRecordsOwnActionLatency(t *testing.T) {
	b := fightingBot()
	sent := t0.Add(ms(100))
	expectSend(t, "第一刀", b.onTick(sent), "attack")
	expectSend(t, "等结果时", b.onTick(sent.Add(ms(100))))

	b.onMessage(actionMsg(teammate, "attack"), sent.Add(ms(10)))
	b.onMessage(actionMsg(testPlayer, "stagger"), sent.Add(ms(15)))
	if len(b.samples) != 0 {
		t.Fatalf("队友的 attack、自己的 stagger 不应记样本，得到 %+v", b.samples)
	}

	b.onMessage(actionMsg(testPlayer, "attack"), sent.Add(ms(21)))
	if len(b.samples) != 1 {
		t.Fatalf("样本数 = %d，期望 1", len(b.samples))
	}
	got := b.samples[0]
	want := sample{sentAt: sent, action: "attack", latency: ms(21), ok: true}
	if got != want {
		t.Fatalf("样本 = %+v，期望 %+v", got, want)
	}
}

func TestBotWaitsIntervalAfterAttackStarts(t *testing.T) {
	b := fightingBot()
	sent := t0.Add(ms(100))
	b.onTick(sent)
	started := sent.Add(ms(300)) // 延迟大时，间隔仍从服务器开始执行算起
	b.onMessage(actionMsg(testPlayer, "attack"), started)

	for d := 100; d <= 1400; d += 100 {
		expectSend(t, "间隔内", b.onTick(started.Add(ms(d))))
	}
	expectSend(t, "满 1.5 秒后", b.onTick(started.Add(ms(1600))), "attack")
	if len(b.samples) != 1 {
		t.Fatalf("间隔期间不应多出样本，得到 %d 个：%+v", len(b.samples), b.samples)
	}
}

func TestBotOwnHitRestartsInterval(t *testing.T) {
	b := fightingBot()
	b.onTick(t0)
	b.onMessage(actionMsg(testPlayer, "attack"), t0.Add(ms(20)))

	hit := t0.Add(ms(1000))
	b.onMessage(protocol.ResponseJson{Type: "player_hit", PlayerID: testPlayer}, hit)
	expectSend(t, "按上一刀算已满 1.5 秒，但刚被打中", b.onTick(t0.Add(ms(1700))))
	expectSend(t, "被打中后满 1.5 秒", b.onTick(hit.Add(ms(1600))), "attack")
}

func TestBotTeammateHitDoesNotDelayMe(t *testing.T) {
	b := fightingBot()
	b.onTick(t0)
	b.onMessage(actionMsg(testPlayer, "attack"), t0.Add(ms(20)))
	b.onMessage(protocol.ResponseJson{Type: "player_hit", PlayerID: teammate}, t0.Add(ms(1000)))
	expectSend(t, "队友被打中不影响我", b.onTick(t0.Add(ms(1600))), "attack")
}

func TestBotTimeoutRecordsFailure(t *testing.T) {
	b := fightingBot()
	sent := t0.Add(ms(100))
	b.onTick(sent)
	expectSend(t, "1.9 秒未超时", b.onTick(sent.Add(ms(1900))))
	if len(b.samples) != 0 {
		t.Fatalf("未超时不应记样本，得到 %+v", b.samples)
	}

	b.onTick(sent.Add(ms(2100)))
	want := []sample{{sentAt: sent, action: "attack", ok: false}}
	if len(b.samples) != 1 || b.samples[0] != want[0] {
		t.Fatalf("样本 = %+v，期望 %+v", b.samples, want)
	}

	// 超时后不卡死：之后还能再发 attack
	sentAgain := false
	for d := 2200; d <= 4000; d += 100 {
		if len(b.onTick(sent.Add(ms(d)))) > 0 {
			sentAgain = true
			break
		}
	}
	if !sentAgain {
		t.Fatal("超时后再也不发 attack")
	}
	if len(b.samples) != 1 {
		t.Fatalf("超时只应记一次失败，得到 %d 个：%+v", len(b.samples), b.samples)
	}
}

func TestBotLateActionAfterTimeoutNotRecorded(t *testing.T) {
	b := fightingBot()
	b.onTick(t0)
	b.onTick(t0.Add(ms(2100)))
	b.onMessage(actionMsg(testPlayer, "attack"), t0.Add(ms(2500)))
	if len(b.samples) != 1 || b.samples[0].ok {
		t.Fatalf("超时后迟到的 action 不应再记成功样本，得到 %+v", b.samples)
	}
}

func TestBotDeadStopsAttackingAndDropsPending(t *testing.T) {
	b := fightingBot()
	b.onTick(t0)
	b.onMessage(protocol.ResponseJson{Type: "player_dead", PlayerID: testPlayer}, t0.Add(ms(50)))
	for d := 100; d <= 5000; d += 100 {
		expectSend(t, "死亡后", b.onTick(t0.Add(ms(d))))
	}
	// 团灭重开后：死前那一刀不能在复活后被当成超时，也不能挡住新的 attack
	b.onMessage(phaseMsg("wiped"), t0.Add(ms(5000)))
	b.onMessage(phaseMsg("waiting"), t0.Add(ms(8000)))
	b.onMessage(protocol.ResponseJson{Type: "player_revive", PlayerID: testPlayer}, t0.Add(ms(8000)))
	b.onMessage(phaseMsg("fighting"), t0.Add(ms(8100)))
	expectSend(t, "复活后第一拍", b.onTick(t0.Add(ms(8200))), "attack")
	if len(b.samples) != 0 {
		t.Fatalf("死前那一刀既不算成功也不算失败，得到 %+v", b.samples)
	}
}

func TestBotTeammateDeathDoesNotStopMe(t *testing.T) {
	b := fightingBot()
	b.onMessage(protocol.ResponseJson{Type: "player_dead", PlayerID: teammate}, t0)
	expectSend(t, "队友死亡后", b.onTick(t0.Add(ms(100))), "attack")
}

func TestBotRetryOncePerWipe(t *testing.T) {
	b := fightingBot()
	b.onMessage(protocol.ResponseJson{Type: "player_dead", PlayerID: testPlayer}, t0)
	b.onMessage(phaseMsg("wiped"), t0)
	expectSend(t, "第一次团灭", b.onTick(t0.Add(ms(100))), "retry")
	expectSend(t, "团灭后下一拍", b.onTick(t0.Add(ms(200))))

	// 回到 waiting、复活，重新开打
	b.onMessage(phaseMsg("waiting"), t0.Add(ms(3000)))
	b.onMessage(protocol.ResponseJson{Type: "player_revive", PlayerID: testPlayer}, t0.Add(ms(3000)))
	expectSend(t, "重开后 waiting", b.onTick(t0.Add(ms(3100))), "enter_boss")
	b.onMessage(phaseMsg("fighting"), t0.Add(ms(3200)))
	expectSend(t, "复活后 fighting", b.onTick(t0.Add(ms(3300))), "attack")

	b.onMessage(protocol.ResponseJson{Type: "player_dead", PlayerID: testPlayer}, t0.Add(ms(4000)))
	b.onMessage(phaseMsg("wiped"), t0.Add(ms(4000)))
	expectSend(t, "第二次团灭", b.onTick(t0.Add(ms(4100))), "retry")
}

func TestBotRewardingClaimsOnce(t *testing.T) {
	b := fightingBot()
	expectSend(t, "发起领奖", b.onMessage(phaseMsg("rewarding"), t0), "claim")
	for d := 100; d <= 3000; d += 100 {
		expectSend(t, "rewarding", b.onTick(t0.Add(ms(d))))
	}
}

// 失败样本的 hit 只反映"这一刀等结果期间"有没有被打中，用来区分规则丢刀与服务器没处理
func TestBotFailureMarksHitWhilePending(t *testing.T) {
	ownHit := protocol.ResponseJson{Type: "player_hit", PlayerID: testPlayer}
	mateHit := protocol.ResponseJson{Type: "player_hit", PlayerID: teammate}

	t.Run("等待中被打中", func(t *testing.T) {
		b := fightingBot()
		b.onTick(t0)
		b.onMessage(ownHit, t0.Add(ms(30)))
		b.onTick(t0.Add(ms(2100)))
		if len(b.samples) != 1 || b.samples[0].ok || !b.samples[0].hit {
			t.Fatalf("样本 = %+v，期望一个 hit=true 的失败", b.samples)
		}
	})

	t.Run("队友被打中不算", func(t *testing.T) {
		b := fightingBot()
		b.onTick(t0)
		b.onMessage(mateHit, t0.Add(ms(30)))
		b.onTick(t0.Add(ms(2100)))
		if len(b.samples) != 1 || b.samples[0].hit {
			t.Fatalf("样本 = %+v，期望一个 hit=false 的失败", b.samples)
		}
	})

	t.Run("发出前被打中不算", func(t *testing.T) {
		b := fightingBot()
		b.onMessage(ownHit, t0)
		sent := t0.Add(ms(1600))
		expectSend(t, "被打中后满 1.5 秒", b.onTick(sent), "attack")
		b.onTick(sent.Add(ms(2100)))
		if len(b.samples) != 1 || b.samples[0].hit {
			t.Fatalf("样本 = %+v，期望一个 hit=false 的失败", b.samples)
		}
	})

	t.Run("上一刀被打中但成功了，下一刀的失败不算", func(t *testing.T) {
		b := fightingBot()
		b.onTick(t0)
		b.onMessage(ownHit, t0.Add(ms(30)))
		b.onMessage(actionMsg(testPlayer, "attack"), t0.Add(ms(900))) // 预输入在硬直后执行
		sent := t0.Add(ms(2500))
		expectSend(t, "第二刀", b.onTick(sent), "attack")
		b.onTick(sent.Add(ms(2100)))
		if len(b.samples) != 2 || !b.samples[0].ok || b.samples[1].ok || b.samples[1].hit {
			t.Fatalf("样本 = %+v，期望 [成功, hit=false 的失败]", b.samples)
		}
	})

	t.Run("上一刀被打中后超时，下一刀的失败不算", func(t *testing.T) {
		b := fightingBot()
		b.onTick(t0)
		b.onMessage(ownHit, t0.Add(ms(30)))
		b.onTick(t0.Add(ms(2100))) // 第一刀超时，hit=true
		sent := t0.Add(ms(2200))
		expectSend(t, "第二刀", b.onTick(sent), "attack")
		b.onTick(sent.Add(ms(2100)))
		if len(b.samples) != 2 || !b.samples[0].hit || b.samples[1].hit {
			t.Fatalf("样本 = %+v，期望 [hit=true 的失败, hit=false 的失败]", b.samples)
		}
	})

	t.Run("等待中被打中后死亡，复活后的失败不算", func(t *testing.T) {
		b := fightingBot()
		b.onTick(t0)
		b.onMessage(ownHit, t0.Add(ms(30)))
		b.onMessage(protocol.ResponseJson{Type: "player_dead", PlayerID: testPlayer}, t0.Add(ms(60)))
		b.onMessage(protocol.ResponseJson{Type: "player_revive", PlayerID: testPlayer}, t0.Add(ms(3000)))
		sent := t0.Add(ms(3100))
		expectSend(t, "复活后", b.onTick(sent), "attack")
		b.onTick(sent.Add(ms(2100)))
		if len(b.samples) != 1 || b.samples[0].hit {
			t.Fatalf("样本 = %+v，期望一个 hit=false 的失败", b.samples)
		}
	})
}
