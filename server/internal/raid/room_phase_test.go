package raid

import (
	"testing"
)

// 阶段数值钉死；零值不能是合法阶段（忘了初始化的房间要能被发现）。
func TestRoomPhaseValues(t *testing.T) {
	phases := map[string]roomPhase{
		"waiting":   phaseWaiting,
		"fighting":  phaseFighting,
		"rewarding": phaseRewarding,
		"finished":  phaseFinished,
		"wiped":     phaseWiped,
	}
	seen := make(map[roomPhase]string)
	var zero roomPhase
	for name, phase := range phases {
		if phase == zero {
			t.Errorf("%s equals the zero value", name)
		}
		if other, dup := seen[phase]; dup {
			t.Errorf("%s and %s share value %d", name, other, phase)
		}
		seen[phase] = name
	}
}

func TestNewRoomStartsWaitingWithEmptyRoster(t *testing.T) {
	room := New("room_1", Config{})
	if room.phase != phaseWaiting {
		t.Errorf("phase=%d, want waiting", room.phase)
	}
	if room.roster == nil || len(room.roster) != 0 {
		t.Errorf("roster=%v, want an empty non-nil map", room.roster)
	}
}
