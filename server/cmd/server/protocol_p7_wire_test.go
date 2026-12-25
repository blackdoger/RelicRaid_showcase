package main

import (
	"encoding/json"
	"strings"
	"testing"

	"relicraid/internal/protocol"
)

// 协议补丁的线上格式：
// ResponseJson 顶层的 boss_max_hp 只在非 0 时出现，
// 所以只有 phase=fighting 带它，其他消息（包括别的 phase）没有这个键。
func TestBossMaxHPWireFormat(t *testing.T) {
	b, _ := json.Marshal(protocol.ResponseJson{Type: "phase", Phase: "fighting", BossMaxHP: 500})
	if !strings.Contains(string(b), `"boss_max_hp":500`) {
		t.Errorf("fighting phase JSON = %s, want \"boss_max_hp\":500", b)
	}
	b, _ = json.Marshal(protocol.ResponseJson{Type: "phase", Phase: "rewarding"})
	if strings.Contains(string(b), "boss_max_hp") {
		t.Errorf("rewarding phase JSON = %s, want no boss_max_hp (omitempty)", b)
	}
	// Boss 血量位于快照的 boss 对象内，hp 和 max_hp 为 0 时也发送。
	b, _ = json.Marshal(protocol.PlayerSnapShot{})
	if strings.Contains(string(b), "boss_hp") || strings.Contains(string(b), "boss_max_hp") {
		t.Errorf("snapshot JSON = %s, want no top-level boss_hp / boss_max_hp", b)
	}
}

// 线上格式：快照的 tick 与 players 总是出现（0 也发、hp/stamina 为 0 也发）；
// player_join 把这个人的信息放在 "player" 对象里，和快照 players 里的一项同一格式；其他消息没有 "player" 键。
func TestPresenceWireFormat(t *testing.T) {
	b, _ := json.Marshal(protocol.PlayerSnapShot{
		Tick:    5,
		Players: []protocol.PlayerJson{{PlayerID: 1001, Pos: protocol.PosJson{X: 10, Y: 10}, Facing: protocol.PosJson{X: 0, Y: 1}}},
	})
	want := `"tick":5,"players":[{"player_id":1001,"pos":{"x":10,"y":10},"facing":{"x":0,"y":1},"hp":0,"stamina":0}]`
	if !strings.Contains(string(b), want) {
		t.Errorf("snapshot JSON = %s, want it to contain %s", b, want)
	}
	b, _ = json.Marshal(protocol.PlayerSnapShot{})
	if !strings.Contains(string(b), `"tick":0`) {
		t.Errorf("snapshot JSON = %s, want \"tick\" even when 0", b)
	}
	b, _ = json.Marshal(protocol.ResponseJson{Type: "player_join", Tick: 3,
		Player: &protocol.PlayerJson{PlayerID: 1002, Pos: protocol.PosJson{X: 10, Y: 30}, HP: 100, Stamina: 100}})
	want = `"player":{"player_id":1002,"pos":{"x":10,"y":30},"facing":{"x":0,"y":0},"hp":100,"stamina":100}`
	if !strings.Contains(string(b), want) {
		t.Errorf("player_join JSON = %s, want it to contain %s", b, want)
	}
	b, _ = json.Marshal(protocol.ResponseJson{Type: "player_leave", Tick: 3, PlayerID: 1002})
	if strings.Contains(string(b), `"player":`) {
		t.Errorf("player_leave JSON = %s, want no \"player\" key (omitempty)", b)
	}
}

// 快照扩充的线上格式：boss 只在 fighting 出现（nil 时省略整个键）；
// boss 里 strike 不在出招时省略，strike_frame、target、weak 总是出现；votes / total / voted / claim 总是出现（0、false 也发）。
func TestSnapshotMoreWireFormat(t *testing.T) {
	b, _ := json.Marshal(protocol.PlayerSnapShot{Claim: "none"})
	if strings.Contains(string(b), `"boss"`) {
		t.Errorf("snapshot JSON = %s, want no \"boss\" key when Boss is nil", b)
	}
	for _, want := range []string{`"votes":0`, `"total":0`, `"voted":false`, `"claim":"none"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("snapshot JSON = %s, want it to contain %s", b, want)
		}
	}
	b, _ = json.Marshal(protocol.BossJson{Pos: protocol.PosJson{X: 20, Y: 20}, Target: 1001})
	for _, want := range []string{`"pos":{"x":20,"y":20}`, `"facing":{"x":0,"y":0}`, `"target":1001`, `"weak":false`, `"strike_frame":0`, `"hp":0`, `"max_hp":0`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("boss JSON = %s, want it to contain %s", b, want)
		}
	}
	if strings.Contains(string(b), `"strike"`) {
		t.Errorf("boss JSON = %s, want no \"strike\" key when not striking", b)
	}
	b, _ = json.Marshal(protocol.BossJson{Strike: "slow", StrikeFrame: 3})
	if !strings.Contains(string(b), `"strike":"slow"`) || !strings.Contains(string(b), `"strike_frame":3`) {
		t.Errorf("boss JSON = %s, want \"strike\":\"slow\" and \"strike_frame\":3", b)
	}
}
