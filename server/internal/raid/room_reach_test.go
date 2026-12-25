package raid

import (
	"math"
	"testing"
)

// 位置与判定：boss 站场地中心；玩家按 playerID 顺序出生在两角；
// 攻击要看距离和朝向。判定函数只认"攻击者的位置与朝向 + 目标位置"，boss 打人、人打 boss 共用。

func TestReachValues(t *testing.T) {
	if bossSpawnPos != (vector2{20, 20}) {
		t.Errorf("bossSpawnPos=%+v, want the arena centre (20, 20)", bossSpawnPos)
	}
	if len(playerSpawns) != roomCapacity || playerSpawns[0] != (vector2{10, 10}) || playerSpawns[1] != (vector2{10, 30}) {
		t.Errorf("playerSpawns=%v, want [(10,10) (10,30)], one per seat", playerSpawns)
	}
	if bossMaxHP != 10000 || attackDamage != 100 {
		t.Errorf("bossMaxHP=%d attackDamage=%d, want 10000 and 100", bossMaxHP, attackDamage)
	}
	if playerAttackRange != 2 {
		t.Errorf("playerAttackRange=%v, want 2", playerAttackRange)
	}
}

// 扇形：距离不超过半径，且目标方向与朝向的夹角不超过半角。边界上算打中；与攻击者重合也算打中。
// 朝向不必是单位向量（函数自己归一化）。
func TestInFan(t *testing.T) {
	half := math.Pi / 3 // 60°
	at := vector2{0, 0}
	up := vector2{0, 1}
	cases := []struct {
		name   string
		facing vector2
		target vector2
		want   bool
	}{
		{"straight ahead", up, vector2{0, 1.5}, true},
		{"exactly at the radius", up, vector2{0, 2}, true},
		{"just past the radius", up, vector2{0, 2.0001}, false},
		{"behind", up, vector2{0, -1}, false},
		{"to the side, 90°", up, vector2{1, 0}, false},
		{"inside the half angle, 45°", up, vector2{1, 1}, true},
		{"on the half angle, 60°", up, vector2{math.Sin(half), math.Cos(half)}, true},
		{"past the half angle, 61°", up, vector2{math.Sin(half + math.Pi/180), math.Cos(half + math.Pi/180)}, false},
		{"on top of the attacker", up, vector2{0, 0}, true},
		{"unnormalized facing", vector2{0, 5}, vector2{0, 1.5}, true},
	}
	for _, c := range cases {
		if got := inFan(at, c.facing, 2, half, c.target); got != c.want {
			t.Errorf("%s: inFan=%t, want %t", c.name, got, c.want)
		}
	}
	// 攻击者不在原点时同样成立（用的是相对位置）。
	if !inFan(vector2{20, 20}, vector2{-1, 0}, 3, half, vector2{18, 20}) {
		t.Error("boss at (20,20) facing -X should hit (18,20)")
	}
}

// 圆形：以攻击者为中心，距离不超过半径就打中，不看朝向。
func TestInCircle(t *testing.T) {
	c := vector2{20, 20}
	if !inCircle(c, 3, vector2{23, 20}) || !inCircle(c, 3, vector2{20, 17}) {
		t.Error("points exactly at the radius must be hit")
	}
	if inCircle(c, 3, vector2{23.0001, 20}) {
		t.Error("a point past the radius must not be hit")
	}
	if !inCircle(c, 3, c) {
		t.Error("the centre must be hit")
	}
}

// 开战时 boss 回到场地中心（以后重开一局也走这里）。
func TestBossSpawnsAtCentreWhenFightStarts(t *testing.T) {
	room, sends := startFightRoomStopped(t, phaseWaiting, []int{1001}, []int{1001})
	room.boss.pos = vector2{1, 1}
	go room.Run()
	room.inbox <- roomMsg{kind: roomMsgEnterBoss, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	drain(sends[1001])
	close(room.inbox)
	<-room.done // 房间 G 退出后再读它的字段
	if room.boss.pos != bossSpawnPos {
		t.Errorf("boss at %+v after the fight started, want %+v", room.boss.pos, bossSpawnPos)
	}
}

// 够不着就打不中：出手照常（广播 action、扣耐力），判定帧不扣血、不发 attack_result。
func TestAttackMissesOutOfReach(t *testing.T) {
	cases := []struct {
		name   string
		pos    vector2
		facing vector2
	}{
		{"too far", vector2{bossSpawnPos.X, bossSpawnPos.Y - playerAttackRange - 0.5}, vector2{0, 1}},
		{"boss behind the player", inReach, vector2{0, -1}},
	}
	for _, c := range cases {
		pos, facing := c.pos, c.facing
		room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, func(r *Room) {
			r.players[1001].pos = pos
			r.players[1001].facing = facing
		})
		sendAttack(room, 1001)
		events := stepAndDrain(t, room, sends[1001], attackTotal()+1)
		if got := actionTicks(events, "attack"); len(got) != 1 {
			t.Errorf("%s: attacks %v, want the swing to start anyway", c.name, got)
		}
		if hits := ofType(events, "attack_result"); len(hits) != 0 {
			t.Errorf("%s: got %+v, want no hit", c.name, hits)
		}
	}
}

// 判定用的是判定帧那一刻的站位：攻击期间不走路，所以出手时够得着就打得中。
// 这里从一个够得着的位置出手，结果正常扣血。
func TestAttackHitsWithinReach(t *testing.T) {
	room, sends := startCombatRoom(t, []int{1001}, bossMaxHP, func(r *Room) {
		r.players[1001].pos = vector2{bossSpawnPos.X - 1.5, bossSpawnPos.Y}
		r.players[1001].facing = vector2{1, 0}
	})
	sendAttack(room, 1001)
	hits := ofType(stepAndDrain(t, room, sends[1001], attackTotal()+1), "attack_result")
	if len(hits) != 1 || hits[0].BossHP == nil || *hits[0].BossHP != bossMaxHP-attackDamage {
		t.Errorf("got %+v, want one hit leaving %d", hits, bossMaxHP-attackDamage)
	}
}
