package raid

import "testing"

// 开发模式的 boss 血量：Config.BossHP 非 0 时开战血量用它，0 时用默认 bossMaxHP。
// 走真实的 enter_boss → enterPhase(fighting)，再砍一刀，看 attack_result 里的 boss_hp。
// 开战后 boss 前 bossFirstAttackDelay 不动（也不读指令），这一刀一定能落下。
func TestFightStartsWithConfiguredBossHP(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bossHP int
		want   int
	}{
		{"zero uses default", 0, bossMaxHP - attackDamage},
		{"configured", 500, 500 - attackDamage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			room, sends := startFightRoomWith(t, Config{BossHP: tc.bossHP}, phaseWaiting, 0, []int{1001}, []int{1001})
			room.inbox <- roomMsg{kind: roomMsgEnterBoss, connID: 1001, playerID: 1001}
			stepTicks(t, room, 1)
			room.inbox <- roomMsg{kind: roomMsgAttack, connID: 1001, playerID: 1001}
			stepTicks(t, room, attackSpec().startup+2) // tick 2 出手，判定第一帧在 tick 2+startup+1
			for {
				got := next(t, sends[1001], "1001")
				if got.Type != "attack_result" {
					continue // 跳过 phase、action 等
				}
				if got.BossHP == nil {
					t.Fatalf("Config.BossHP=%d: attack_result without boss_hp", tc.bossHP)
				}
				if *got.BossHP != tc.want {
					t.Fatalf("Config.BossHP=%d: first hit boss_hp=%d, want %d", tc.bossHP, *got.BossHP, tc.want)
				}
				return
			}
		})
	}
}
