package raid

import "testing"

// 协议和日志里出现的是 kind 的数值，测试里还有故意构造的非法值（如 99），
// 常量的数值一旦被挪动或插队，这些约定会静默失效。这里把数值钉死。
func TestRoomMsgKindValues(t *testing.T) {
	tests := []struct {
		name string
		got  roomMsgKind
		want int
	}{
		{name: "join", got: roomMsgJoin, want: 1},
		{name: "text", got: roomMsgText, want: 2},
		{name: "disconnect", got: roomMsgDisconnect, want: 3},
		{name: "recycle_check", got: roomMsgRecycleCheck, want: 4},
		{name: "enter_boss", got: roomMsgEnterBoss, want: 5},
		{name: "attack", got: roomMsgAttack, want: 6},
		{name: "claim", got: roomMsgClaim, want: 7},
		{name: "leave", got: roomMsgLeave, want: 8},
		{name: "move", got: roomMsgMove, want: 9},
		{name: "roll", got: roomMsgRoll, want: 10},
		{name: "stagger", got: roomMsgStagger, want: 11},
		{name: "retry", got: roomMsgRetry, want: 12},
		// 13 保留不复用；结算结果走房间独立通道，不进入 inbox。
	}
	for _, tc := range tests {
		if int(tc.got) != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, tc.got, tc.want)
		}
	}

	var zero roomMsg
	for _, tc := range tests {
		if zero.kind == tc.got {
			t.Errorf("zero-value roomMsg.kind matches %s; an unset kind must not be a valid message", tc.name)
		}
	}
}

// 踢出原因：零值不能是合法原因（读到已关闭通道或未赋值时得到零值），两个原因必须可区分。
func TestKickedReasonValues(t *testing.T) {
	reasons := map[string]KickReason{"replaced": KickReplaced, "too_slow": KickTooSlow, "left": KickLeft, "run_over": KickRunOver, "logged_in_elsewhere": KickLoggedInElsewhere}
	seen := make(map[KickReason]string)
	var zero KickReason
	for name, reason := range reasons {
		if reason == zero {
			t.Errorf("%s equals the zero value", name)
		}
		if other, dup := seen[reason]; dup {
			t.Errorf("%s and %s are indistinguishable", name, other)
		}
		seen[reason] = name
	}
}
