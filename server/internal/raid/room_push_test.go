package raid

import (
	"reflect"
	"testing"
	"time"

	"relicraid/internal/protocol"
)

// pushTo 在房间 G 中调用；这里不启动 Run，直接在测试 G 里操作同一个 Room，没有并发访问。
func TestRoomPushToDeliversWhenQueueHasRoom(t *testing.T) {
	room := New(t.Name(), Config{})
	send := make(chan protocol.ResponseJson, 2)
	kicked := make(chan KickReason, 1)
	room.connSend[41] = send
	room.connKick[41] = kicked

	room.pushTo(41, protocol.ResponseJson{Type: "text", RoomID: room.id})

	select {
	case got := <-send:
		if got.Type != "text" || got.RoomID != room.id {
			t.Fatalf("delivered %+v, want type=text room_id=%s", got, room.id)
		}
	default:
		t.Fatal("message was not placed in the send queue")
	}
	select {
	case <-kicked:
		t.Fatal("connection was kicked although its queue had room")
	default:
	}
	if _, ok := room.connSend[41]; !ok {
		t.Fatal("connSend entry removed although delivery succeeded")
	}
}

func TestRoomPushToKicksSlowConsumer(t *testing.T) {
	room := New(t.Name(), Config{})
	slowSend := make(chan protocol.ResponseJson, 1)
	slowKick := make(chan KickReason, 1)
	fastSend := make(chan protocol.ResponseJson, 1)
	fastKick := make(chan KickReason, 1)
	room.connSend[41] = slowSend
	room.connKick[41] = slowKick
	room.connSend[58] = fastSend
	room.connKick[58] = fastKick
	slowSend <- protocol.ResponseJson{Type: "backlog"}

	room.pushTo(41, protocol.ResponseJson{Type: "overflow"})

	select {
	case reason := <-slowKick:
		if reason != KickTooSlow {
			t.Errorf("slow connection kick reason=%d, want KickTooSlow", reason)
		}
	default:
		t.Fatal("slow connection was not kicked when its queue was full")
	}
	if _, ok := room.connSend[41]; ok {
		t.Error("connSend still holds the kicked connection; later pushes would keep targeting it")
	}
	if _, ok := room.connKick[41]; ok {
		t.Error("connKick still holds the closed channel; a later close would panic")
	}
	if len(slowSend) != 1 {
		t.Errorf("slow queue length = %d, want 1 (backlog untouched, overflow not forced in)", len(slowSend))
	}

	// 被踢之后、kind=3 到达之前，房间可能继续向它推送：不能 panic，也不能阻塞。
	room.pushTo(41, protocol.ResponseJson{Type: "after_kick"})

	// 同房间的另一条连接不受影响。
	room.pushTo(58, protocol.ResponseJson{Type: "text"})
	select {
	case <-fastSend:
	default:
		t.Fatal("healthy connection did not receive its message")
	}
	select {
	case <-fastKick:
		t.Fatal("healthy connection was kicked")
	default:
	}
}

func TestRoomPushToUnknownOrUnkickableConnection(t *testing.T) {
	room := New(t.Name(), Config{})

	// 未登记的连接：静默忽略。
	room.pushTo(99, protocol.ResponseJson{Type: "text"})

	// 有 send 但没有可关闭的 kick 通道（内部消息可能如此）：满了也不能 panic 或阻塞。
	full := make(chan protocol.ResponseJson, 1)
	full <- protocol.ResponseJson{Type: "backlog"}
	room.connSend[7] = full
	room.pushTo(7, protocol.ResponseJson{Type: "overflow"})
	if _, ok := room.connSend[7]; ok {
		t.Error("connSend entry kept for a full queue without kick channel")
	}
}

// connSend 的登记与清理和 connKick 保持同一生命周期。
// 41 与 58 是玩家 1001 的先后两条连接（58 接替 41），63 属于玩家 1002。
func TestRoomSendRegistrationLifecycle(t *testing.T) {
	cases := []struct {
		name        string
		departures  []roomMsg
		wantConnIDs []int
	}{
		{
			name:        "replacement_drops_old_queue",
			wantConnIDs: []int{58, 63},
		},
		{
			name: "late_and_repeated_old_disconnect",
			departures: []roomMsg{
				{kind: roomMsgDisconnect, playerID: 1001, connID: 41},
				{kind: roomMsgDisconnect, playerID: 1001, connID: 41},
			},
			wantConnIDs: []int{58, 63},
		},
		{
			name: "current_disconnect",
			departures: []roomMsg{
				{kind: roomMsgDisconnect, playerID: 1001, connID: 58},
			},
			wantConnIDs: []int{63},
		},
		{
			name: "other_player_disconnect",
			departures: []roomMsg{
				{kind: roomMsgDisconnect, playerID: 1002, connID: 63},
			},
			wantConnIDs: []int{58},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			room := New(t.Name(), Config{})
			queues := map[int]chan protocol.ResponseJson{
				41: make(chan protocol.ResponseJson, 1),
				58: make(chan protocol.ResponseJson, 1),
				63: make(chan protocol.ResponseJson, 1),
			}
			room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1001, connID: 41, kicked: make(chan KickReason, 1), send: queues[41]}
			room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1002, connID: 63, kicked: make(chan KickReason, 1), send: queues[63]}
			room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1001, connID: 58, kicked: make(chan KickReason, 1), send: queues[58]}
			for _, departure := range testCase.departures {
				room.inbox <- departure
			}
			close(room.inbox)
			go room.Run()
			select {
			case <-room.done:
			case <-time.After(2 * time.Second):
				t.Fatal("room did not finish send registration events")
			}
			if len(room.connSend) != len(testCase.wantConnIDs) {
				t.Errorf("registered queues=%d, want %d (connSend=%v)", len(room.connSend), len(testCase.wantConnIDs), keysOf(room.connSend))
			}
			for _, connID := range testCase.wantConnIDs {
				if queue, exists := room.connSend[connID]; !exists || queue != queues[connID] {
					t.Errorf("connection %d queue missing or replaced", connID)
				}
			}
			if _, exists := room.connSend[41]; exists {
				t.Error("replaced connection 41 still registered; it would keep receiving room broadcasts")
			}
		})
	}
}

// 不带 send 的接入消息（内部或旧测试构造）不能登记 nil 队列：
// 对 nil 通道的非阻塞发送永远走 default，会让 pushTo 误把正常连接当成慢消费者踢掉。
func TestRoomJoinWithoutSendQueueIsNotKicked(t *testing.T) {
	room := New(t.Name(), Config{})
	kicked := make(chan KickReason, 1)
	room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1001, connID: 41, kicked: kicked}
	close(room.inbox)
	go room.Run()
	<-room.done

	if _, exists := room.connSend[41]; exists {
		t.Fatal("nil send queue was registered")
	}
	room.pushTo(41, protocol.ResponseJson{Type: "text"})
	select {
	case <-kicked:
		t.Fatal("connection without a send queue was kicked by pushTo")
	default:
	}
}

func keysOf[V any](m map[int]V) []int {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// textsIn 取空一条已关闭房间的下行队列，只留 text。进房时的 player_join 不是这些测试要看的。
func textsIn(queue chan protocol.ResponseJson) []protocol.ResponseJson {
	var texts []protocol.ResponseJson
	for len(queue) > 0 {
		if m := <-queue; m.Type == "text" {
			texts = append(texts, m)
		}
	}
	return texts
}

// 当前连接的正文广播给房间内每条有下行队列的连接，包括发送者自己；
// 被接替的旧连接发来的正文不广播，也不会收到广播。
func TestRoomBroadcastsText(t *testing.T) {
	room := New(t.Name(), Config{})
	queues := map[int]chan protocol.ResponseJson{
		41: make(chan protocol.ResponseJson, 4), // 1001 的旧连接，稍后被 58 接替
		58: make(chan protocol.ResponseJson, 4),
		63: make(chan protocol.ResponseJson, 4),
	}
	room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1001, connID: 41, kicked: make(chan KickReason, 1), send: queues[41]}
	room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1002, connID: 63, kicked: make(chan KickReason, 1), send: queues[63]}
	room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1001, connID: 58, kicked: make(chan KickReason, 1), send: queues[58]}
	room.inbox <- roomMsg{kind: roomMsgText, playerID: 1001, connID: 41, data: "stale"}
	room.inbox <- roomMsg{kind: roomMsgText, playerID: 1001, connID: 58, data: "hello"}
	room.inbox <- roomMsg{kind: roomMsgText, playerID: 1002, connID: 63, data: "hi"}
	close(room.inbox)
	go room.Run()
	select {
	case <-room.done:
	case <-time.After(2 * time.Second):
		t.Fatal("room did not finish")
	}

	want := []protocol.ResponseJson{
		{Type: "text", RoomID: room.id, PlayerID: 1001, Data: "hello"},
		{Type: "text", RoomID: room.id, PlayerID: 1002, Data: "hi"},
	}
	for _, connID := range []int{58, 63} {
		got := textsIn(queues[connID])
		if len(got) != len(want) {
			t.Fatalf("connection %d received %d texts, want %d", connID, len(got), len(want))
		}
		for i, w := range want {
			if !reflect.DeepEqual(got[i], w) {
				t.Errorf("connection %d text %d=%+v, want %+v (every receiver must see the room's order)", connID, i, got[i], w)
			}
		}
	}
	if got := textsIn(queues[41]); len(got) != 0 {
		t.Errorf("replaced connection 41 received %d text broadcasts, want 0", len(got))
	}
	if room.players[1001].handled != 1 || room.players[1002].handled != 1 {
		t.Errorf("handled 1001=%d 1002=%d, want 1 and 1 (stale text must not count)", room.players[1001].handled, room.players[1002].handled)
	}
}

// 一个接收者的队列满了，只踢它自己；同一次广播里其他人照常收到，房间也不阻塞。
func TestRoomBroadcastKicksOnlySlowReceiver(t *testing.T) {
	room := New(t.Name(), Config{})
	// slow 先积压 1 条，再收两人进房的 player_join 正好满 3 条，满在 text 这次广播上。
	slow := make(chan protocol.ResponseJson, 3)
	slowKick := make(chan KickReason, 1)
	fast := make(chan protocol.ResponseJson, 4)
	slow <- protocol.ResponseJson{Type: "backlog"}
	room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1001, connID: 41, kicked: slowKick, send: slow}
	room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1002, connID: 63, kicked: make(chan KickReason, 1), send: fast}
	room.inbox <- roomMsg{kind: roomMsgText, playerID: 1002, connID: 63, data: "hi"}
	close(room.inbox)
	go room.Run()
	select {
	case <-room.done:
	case <-time.After(2 * time.Second):
		t.Fatal("room blocked on a slow receiver")
	}
	select {
	case reason := <-slowKick:
		if reason != KickTooSlow {
			t.Errorf("slow receiver kick reason=%d, want KickTooSlow", reason)
		}
	default:
		t.Error("slow receiver was not kicked")
	}
	if got := textsIn(fast); len(got) != 1 {
		t.Errorf("fast receiver got %d texts, want 1", len(got))
	}
	if _, ok := room.connSend[41]; ok {
		t.Error("kicked receiver still registered")
	}
}
