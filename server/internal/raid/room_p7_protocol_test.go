package raid

import "testing"

// 协议补丁：客户端要知道 boss 最大血量才能画血条比例，开发模式 Config.BossHP 会改它。
// 用 Config.BossHP = attackDamage（不是默认值）：写死常量 bossMaxHP 的实现在这里会被抓住；一刀就能打完，顺带看 rewarding。

// phase=fighting 带 boss_max_hp；其他阶段不带（0，线上被 omitempty 省略）。
func TestPhaseCarriesBossMaxHPOnlyWhenFighting(t *testing.T) {
	room, sends := startFightRoomWith(t, Config{BossHP: attackDamage}, phaseWaiting, 0, []int{1001}, []int{1001})
	room.inbox <- roomMsg{kind: roomMsgEnterBoss, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	got := next(t, sends[1001], "1001")
	if got.Type != "phase" || got.Phase != "fighting" {
		t.Fatalf("first message %+v, want phase=fighting", got)
	}
	if got.BossMaxHP != attackDamage {
		t.Fatalf("phase=fighting boss_max_hp=%d, want Config.BossHP=%d", got.BossMaxHP, attackDamage)
	}

	room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
	stepTicks(t, room, attackSpec().startup+2) // 与 TestFightStartsWithConfiguredBossHP 同一时机：这一刀落下，boss 归零
	for {
		got = next(t, sends[1001], "1001")
		if got.Type == "phase" {
			break // 跳过 action、attack_result
		}
	}
	if got.Phase != "rewarding" {
		t.Fatalf("next phase %+v, want rewarding", got)
	}
	if got.BossMaxHP != 0 {
		t.Errorf("phase=rewarding boss_max_hp=%d, want 0 (only fighting carries it)", got.BossMaxHP)
	}
}

// Boss 仅在 fighting 时出现在快照中，hp 为当前血量，max_hp 取自房间配置。
// 两个值故意不同（320 / 500）：填反了能被抓住。
func TestSnapshotCarriesBossHPAndMaxHP(t *testing.T) {
	room, _ := startFightRoomWith(t, Config{BossHP: 500}, phaseFighting, 320, []int{1001, 1002}, []int{1001})
	result := joinRoom(t, room, 77, 1002)
	if result.Err != nil {
		t.Fatalf("join: %v", result.Err)
	}
	b := result.SnapShot.Boss
	if b == nil || b.HP != 320 || b.MaxHP != 500 {
		t.Errorf("fighting snapshot boss = %+v, want hp 320 and max_hp Config.BossHP=500", b)
	}
}
