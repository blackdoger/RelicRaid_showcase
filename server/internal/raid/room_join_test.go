package raid

import (
	"sync"
	"testing"
	"time"

	"relicraid/internal/protocol"
)

func TestRoomJoinAcknowledgement(t *testing.T) {
	t.Run("state_is_applied_before_confirmation", func(t *testing.T) {
		room := New(t.Name(), Config{})
		joined := make(chan JoinResult, 1)
		kicked := make(chan KickReason, 1)
		go room.Run()
		t.Cleanup(func() {
			close(room.inbox)
			select {
			case <-room.done:
			case <-time.After(2 * time.Second):
				t.Error("room did not stop after acknowledgement")
			}
		})
		room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1001, connID: 41, joined: joined, kicked: kicked}
		select {
		case result, open := <-joined:
			if !open {
				t.Fatal("confirmation channel was closed instead of receiving a signal")
			}
			if result.Err != nil || result.SnapShot.Handled != 0 {
				t.Errorf("first join result=%+v, want success with zero progress", result)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("room did not acknowledge the join")
		}
		if connID, exists := room.playerConn[1001]; !exists || connID != 41 {
			t.Errorf("confirmed player has current connection %d, exists=%t", connID, exists)
		}
		if _, exists := room.connSet[41]; !exists {
			t.Error("confirmed connection has not been registered")
		}
		if notification, exists := room.connKick[41]; !exists || notification != kicked {
			t.Error("confirmed connection has not registered its replacement notification")
		}
		if state := room.players[1001]; state == nil || state.handled != 0 {
			t.Errorf("confirmed player state=%+v, want initialized state with zero handled messages", state)
		}
	})
	t.Run("independent_confirmations_do_not_wait_for_receivers", func(t *testing.T) {
		room := New(t.Name(), Config{})
		firstJoined := make(chan JoinResult, 1)
		secondJoined := make(chan JoinResult, 1)
		room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1001, connID: 41, joined: firstJoined}
		room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1001, connID: 58, joined: secondJoined}
		room.inbox <- roomMsg{kind: roomMsgText, playerID: 1001, connID: 58, data: "after confirmation"}
		close(room.inbox)
		go room.Run()
		select {
		case <-room.done:
		case <-time.After(2 * time.Second):
			t.Fatal("room stalled before confirmation receivers started")
		}
		for _, joined := range []chan JoinResult{firstJoined, secondJoined} {
			if len(joined) != 1 {
				t.Fatalf("buffered confirmations=%d, want one per join", len(joined))
			}
			if result := <-joined; result.Err != nil {
				t.Fatalf("join failed: %v", result.Err)
			}
			select {
			case <-joined:
				t.Error("confirmation was repeated or its channel was closed")
			default:
			}
		}
		if room.playerConn[1001] != 58 || room.handled != 1 {
			t.Errorf("current=%v handled=%d, want player 1001 on connection 58 and one body", room.playerConn, room.handled)
		}
	})
}

func TestRoomJoinSnapshotsAreIndependentValues(t *testing.T) {
	room := New(t.Name(), Config{})
	room.handled = 99
	room.players[1001] = &playerState{handled: 3, disconnectTimeAt: time.Now().Add(-time.Minute)}
	room.players[1002] = &playerState{handled: 7, disconnectTimeAt: time.Now().Add(-time.Minute)}
	firstJoined := make(chan JoinResult, 1)
	otherJoined := make(chan JoinResult, 1)
	replacementJoined := make(chan JoinResult, 1)
	for _, message := range []roomMsg{
		{kind: roomMsgJoin, playerID: 1001, connID: 41, joined: firstJoined},
		{kind: roomMsgText, playerID: 1001, connID: 41, data: "after first snapshot"},
		{kind: roomMsgJoin, playerID: 1002, connID: 63, joined: otherJoined},
		{kind: roomMsgText, playerID: 1002, connID: 63, data: "another player"},
		{kind: roomMsgJoin, playerID: 1001, connID: 58, joined: replacementJoined},
		{kind: roomMsgText, playerID: 1001, connID: 41, data: "stale connection"},
		{kind: roomMsgText, playerID: 1001, connID: 58, data: "after replacement snapshot"},
	} {
		room.inbox <- message
	}
	close(room.inbox)
	go room.Run()
	select {
	case <-room.done:
	case <-time.After(2 * time.Second):
		t.Fatal("room blocked while snapshot receivers were idle")
	}
	for _, expected := range []struct {
		confirmation chan JoinResult
		handled      int
	}{
		{confirmation: firstJoined, handled: 3},
		{confirmation: otherJoined, handled: 7},
		{confirmation: replacementJoined, handled: 4},
	} {
		if len(expected.confirmation) != 1 {
			t.Fatal("each join must produce exactly one buffered snapshot")
		}
		result, open := <-expected.confirmation
		if !open || result.Err != nil || result.SnapShot.Handled != expected.handled {
			t.Errorf("result=%+v open=%t, want success with handled=%d", result, open, expected.handled)
		}
		select {
		case <-expected.confirmation:
			t.Error("snapshot was repeated or its channel was closed")
		default:
		}
	}
	if room.players[1001].handled != 5 || room.players[1002].handled != 8 || room.handled != 102 {
		t.Errorf("final progress differs from expected later updates: players=%d,%d room=%d", room.players[1001].handled, room.players[1002].handled, room.handled)
	}
}

func TestRoomDisconnectTimeLifecycle(t *testing.T) {
	previousDisconnect := time.Now().Add(-time.Minute)
	cases := []struct {
		name          string
		currentConnID int
		initialTime   time.Time
		messages      []roomMsg
		wantConnID    int
		wantTime      time.Time
		wantFreshTime bool
	}{
		{
			name: "current_disconnect", currentConnID: 41,
			messages: []roomMsg{{kind: roomMsgDisconnect, playerID: 1001, connID: 41}}, wantFreshTime: true,
		},
		{
			name: "old_disconnect_after_replacement", currentConnID: 58,
			messages: []roomMsg{{kind: roomMsgDisconnect, playerID: 1001, connID: 41}}, wantConnID: 58,
		},
		{
			name: "repeated_disconnect_keeps_original_time", initialTime: previousDisconnect,
			messages: []roomMsg{{kind: roomMsgDisconnect, playerID: 1001, connID: 41}, {kind: roomMsgDisconnect, playerID: 1001, connID: 41}},
			wantTime: previousDisconnect,
		},
		{
			name: "reconnect_clears_offline_time", initialTime: previousDisconnect,
			messages: []roomMsg{{kind: roomMsgJoin, playerID: 1001, connID: 58}}, wantConnID: 58,
		},
		{
			name: "old_disconnect_after_reconnect", initialTime: previousDisconnect,
			messages:   []roomMsg{{kind: roomMsgJoin, playerID: 1001, connID: 58}, {kind: roomMsgDisconnect, playerID: 1001, connID: 41}},
			wantConnID: 58,
		},
		{
			name: "new_disconnect_starts_new_period", initialTime: previousDisconnect,
			messages:      []roomMsg{{kind: roomMsgJoin, playerID: 1001, connID: 58}, {kind: roomMsgDisconnect, playerID: 1001, connID: 58}},
			wantFreshTime: true,
		},
		{
			name: "unknown_disconnect", currentConnID: 41,
			messages: []roomMsg{{kind: roomMsgDisconnect, playerID: 9999, connID: 0}}, wantConnID: 41,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			room := New(t.Name(), Config{})
			original := &playerState{handled: 3, disconnectTimeAt: testCase.initialTime}
			other := &playerState{handled: 7, disconnectTimeAt: previousDisconnect}
			room.players[1001] = original
			room.players[1002] = other
			if testCase.currentConnID != 0 {
				room.playerConn[1001] = testCase.currentConnID
				room.connSet[testCase.currentConnID] = struct{}{}
			}
			for _, message := range testCase.messages {
				room.inbox <- message
			}
			close(room.inbox)
			started := time.Now()
			go room.Run()
			select {
			case <-room.done:
			case <-time.After(2 * time.Second):
				t.Fatal("room did not finish offline state events")
			}
			finished := time.Now()
			if len(room.players) != 2 || room.players[1001] != original || original.handled != 3 {
				t.Fatal("offline state handling changed player identity or progress")
			}
			if room.players[1002] != other || other.handled != 7 || !other.disconnectTimeAt.Equal(previousDisconnect) {
				t.Error("another player's state was changed")
			}
			actualTime := original.disconnectTimeAt
			if testCase.wantFreshTime {
				if actualTime.Before(started) || actualTime.After(finished) {
					t.Errorf("disconnect time=%v, want a fresh time within [%v, %v]", actualTime, started, finished)
				}
			} else if !actualTime.Equal(testCase.wantTime) {
				t.Errorf("disconnect time=%v, want %v", actualTime, testCase.wantTime)
			}
			current, exists := room.playerConn[1001]
			if current != testCase.wantConnID || exists != (testCase.wantConnID != 0) {
				t.Errorf("current connection=%d exists=%t, want %d", current, exists, testCase.wantConnID)
			}
		})
	}
}

func TestRoomJoinStateRetention(t *testing.T) {
	for _, scenario := range []string{"first_join", "online_replacement", "reconnect_within_retention", "rejoin_after_expiration"} {
		t.Run(scenario, func(t *testing.T) {
			room := New(t.Name(), Config{})
			room.handled = 11
			other := &playerState{handled: 2}
			room.players[1002] = other
			room.playerConn[1002] = 63
			var original *playerState
			if scenario != "first_join" {
				original = &playerState{handled: 7}
				room.players[1001] = original
				switch scenario {
				case "online_replacement":
					room.playerConn[1001] = 41
					room.connSet[41] = struct{}{}
				case "reconnect_within_retention":
					original.disconnectTimeAt = time.Now().Add(-time.Minute)
				case "rejoin_after_expiration":
					original.disconnectTimeAt = time.Now().Add(-4 * time.Minute)
				}
			}
			joined := make(chan JoinResult, 1)
			room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1001, connID: 58, joined: joined}
			go room.Run()
			var finishOnce sync.Once
			finishRoom := func() {
				finishOnce.Do(func() { close(room.inbox) })
				select {
				case <-room.done:
				case <-time.After(2 * time.Second):
					t.Fatal("room failed to stop after retention test")
				}
			}
			t.Cleanup(finishRoom)
			var snapshot protocol.PlayerSnapShot
			select {
			case result := <-joined:
				if result.Err != nil {
					t.Fatalf("join failed: %v", result.Err)
				}
				snapshot = result.SnapShot
			case <-time.After(2 * time.Second):
				t.Fatal("room did not confirm join after retention check")
			}
			state := room.players[1001]
			wantHandled := 0
			if scenario == "online_replacement" || scenario == "reconnect_within_retention" {
				wantHandled = 7
				if state != original {
					t.Error("valid player state was replaced")
				}
			} else if state == original {
				t.Error("new join did not receive a fresh player state")
			}
			if state == nil {
				t.Fatal("confirmed join has no player state")
			}
			if state.handled != wantHandled || !state.disconnectTimeAt.IsZero() {
				t.Errorf("confirmed state=%+v, want handled=%d and no offline timestamp", state, wantHandled)
			}
			if snapshot.Handled != wantHandled {
				t.Errorf("snapshot handled=%d, want %d", snapshot.Handled, wantHandled)
			}
			room.inbox <- roomMsg{kind: roomMsgText, playerID: 1001, connID: 58, data: "after join"}
			finishRoom()
			if state.handled != wantHandled+1 || room.handled != 12 {
				t.Errorf("player count=%d room count=%d, want %d and 12", state.handled, room.handled, wantHandled+1)
			}
			if len(room.players) != 2 || room.players[1002] != other || other.handled != 2 || room.playerConn[1002] != 63 {
				t.Error("join affected another player's state or binding")
			}
		})
	}
}

func TestRoomPlayerStateLifecycle(t *testing.T) {
	for _, existingState := range []bool{false, true} {
		name := "first_join"
		if existingState {
			name = "preserve_existing_progress"
		}
		t.Run(name, func(t *testing.T) {
			room := New(t.Name(), Config{})
			var original *playerState
			if existingState {
				original = &playerState{handled: 3}
				room.players[1001] = original
			}
			for _, message := range []roomMsg{
				{kind: roomMsgJoin, playerID: 1001, connID: 41},
				{kind: roomMsgText, playerID: 1001, connID: 41, data: "before replacement"},
				{kind: roomMsgJoin, playerID: 1002, connID: 63},
				{kind: roomMsgText, playerID: 1002, connID: 63, data: "another player"},
				{kind: roomMsgJoin, playerID: 1001, connID: 58},
				{kind: roomMsgText, playerID: 1001, connID: 41, data: "stale connection"},
				{kind: roomMsgDisconnect, playerID: 1001, connID: 41},
				{kind: roomMsgText, playerID: 1001, connID: 58, data: "after replacement"},
				{kind: roomMsgDisconnect, playerID: 1001, connID: 58},
				{kind: roomMsgText, playerID: 1001, connID: 58, data: "after disconnect"},
				{kind: roomMsgJoin, playerID: 1001, connID: 72},
				{kind: roomMsgText, playerID: 1001, connID: 72, data: "after reconnect"},
				{kind: roomMsgText, playerID: 1001, connID: 63, data: "wrong player connection"},
				{kind: roomMsgDisconnect, playerID: 1001, connID: 72},
			} {
				room.inbox <- message
			}
			close(room.inbox)
			go room.Run()
			select {
			case <-room.done:
			case <-time.After(2 * time.Second):
				t.Fatal("room did not finish player state lifecycle events")
			}
			if len(room.players) != 2 || room.players[1001] == nil || room.players[1002] == nil {
				t.Fatalf("expected both player states to remain, got %v", room.players)
			}
			if room.players[1001] == room.players[1002] {
				t.Error("different players share the same state object")
			}
			wantHandled := 3
			if existingState {
				wantHandled = 6
				if room.players[1001] != original {
					t.Error("replacement or reconnection discarded the original player state")
				}
			}
			if room.players[1001].handled != wantHandled || room.players[1002].handled != 1 {
				t.Errorf("player counts=%d,%d, want %d,1", room.players[1001].handled, room.players[1002].handled, wantHandled)
			}
			if room.handled != 4 {
				t.Errorf("room handled=%d, want four accepted messages", room.handled)
			}
			if _, exists := room.playerConn[1001]; exists {
				t.Error("disconnected player retained its connection binding")
			}
			if room.playerConn[1002] != 63 {
				t.Error("another player's binding was affected")
			}
		})
	}
}

func TestRoomReplacementNotification(t *testing.T) {
	cases := []struct {
		name        string
		connections []int
		nilFirst    bool
		wantClosed  []int
	}{
		{name: "first_join", connections: []int{41}},
		{name: "same_connection", connections: []int{41, 41}},
		{name: "replacement", connections: []int{41, 58}, wantClosed: []int{41}},
		{name: "repeat_current_join", connections: []int{41, 58, 58}, wantClosed: []int{41}},
		{name: "successive_replacements", connections: []int{41, 58, 72}, wantClosed: []int{41, 58}},
		{name: "old_join_without_notification", connections: []int{41, 58}, nilFirst: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			room := New(t.Name(), Config{})
			notifications := map[int]chan KickReason{
				41: make(chan KickReason, 1),
				58: make(chan KickReason, 1),
				63: make(chan KickReason, 1),
				72: make(chan KickReason, 1),
			}
			room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1002, connID: 63, kicked: notifications[63]}
			for index, connID := range testCase.connections {
				var notification chan<- KickReason = notifications[connID]
				if index == 0 && testCase.nilFirst {
					notification = nil
				}
				room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1001, connID: connID, kicked: notification}
			}
			close(room.inbox)
			go room.Run()
			select {
			case <-room.done:
			case <-time.After(2 * time.Second):
				t.Fatal("room stalled while notifying a connection without a receiver")
			}
			closedConnections := make(map[int]bool)
			for _, connID := range testCase.wantClosed {
				closedConnections[connID] = true
			}
			// 房间通过发送原因踢人：被接替的连接第一次接收必须拿到 KickReplaced。
			for connID, notification := range notifications {
				kicked := false
				select {
				case reason, open := <-notification:
					if !open || reason != KickReplaced {
						t.Errorf("connection %d kick=(%d, open=%t), want KickReplaced as a sent value", connID, reason, open)
					}
					kicked = true
				default:
				}
				if kicked != closedConnections[connID] {
					t.Errorf("connection %d kicked=%t, want %t", connID, kicked, closedConnections[connID])
				}
			}
			currentConnID := testCase.connections[len(testCase.connections)-1]
			if room.playerConn[1001] != currentConnID || room.playerConn[1002] != 63 {
				t.Errorf("unexpected current connections: %v", room.playerConn)
			}
			if len(room.connKick) != 2 {
				t.Errorf("notification count=%d, want only the two current connections", len(room.connKick))
			}
			for _, connID := range []int{currentConnID, 63} {
				if notification, exists := room.connKick[connID]; !exists || notification != notifications[connID] {
					t.Errorf("current connection %d notification missing or replaced", connID)
				}
			}
			for _, connID := range testCase.connections {
				if _, exists := room.connSet[connID]; !exists {
					t.Errorf("connection %d was removed before its disconnect event", connID)
				}
			}
		})
	}
}

func TestRoomKickRegistrationLifecycle(t *testing.T) {
	cases := []struct {
		name        string
		departures  []roomMsg
		wantConnIDs []int
	}{
		{
			name: "late_and_repeated_old_disconnect",
			departures: []roomMsg{
				{kind: roomMsgDisconnect, playerID: 1001, connID: 41},
				{kind: roomMsgDisconnect, playerID: 1001, connID: 41},
			},
			wantConnIDs: []int{58, 63},
		},
		{
			name: "current_then_old_disconnect",
			departures: []roomMsg{
				{kind: roomMsgDisconnect, playerID: 1001, connID: 58},
				{kind: roomMsgDisconnect, playerID: 1001, connID: 41},
			},
			wantConnIDs: []int{63},
		},
		{
			name: "other_player_disconnect",
			departures: []roomMsg{
				{kind: roomMsgDisconnect, playerID: 1001, connID: 41},
				{kind: roomMsgDisconnect, playerID: 1002, connID: 63},
			},
			wantConnIDs: []int{58},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			room := New(t.Name(), Config{})
			notifications := map[int]chan KickReason{
				41: make(chan KickReason, 1),
				58: make(chan KickReason, 1),
				63: make(chan KickReason, 1),
			}
			room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1001, connID: 41, kicked: notifications[41]}
			room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1002, connID: 63, kicked: notifications[63]}
			room.inbox <- roomMsg{kind: roomMsgJoin, playerID: 1001, connID: 58, kicked: notifications[58]}
			for _, departure := range testCase.departures {
				room.inbox <- departure
			}
			close(room.inbox)
			go room.Run()
			select {
			case <-room.done:
			case <-time.After(2 * time.Second):
				t.Fatal("room did not finish notification lifecycle events")
			}
			if len(room.connKick) != len(testCase.wantConnIDs) {
				t.Errorf("notification count=%d, want %d", len(room.connKick), len(testCase.wantConnIDs))
			}
			for _, connID := range testCase.wantConnIDs {
				if notification, exists := room.connKick[connID]; !exists || notification != notifications[connID] {
					t.Errorf("connection %d notification missing or replaced", connID)
				}
			}
			for _, connID := range []int{58, 63} {
				select {
				case <-notifications[connID]:
					t.Errorf("connection %d received an unexpected replacement notification", connID)
				default:
				}
			}
		})
	}
}

func TestRoomCurrentConnectionLifecycle(t *testing.T) {
	cases := []struct {
		name            string
		departures      []roomMsg
		wantPlayers     map[int]int
		wantConnections []int
	}{
		{
			name:            "new_connection_replaces_player_binding",
			wantPlayers:     map[int]int{1001: 58, 1002: 63},
			wantConnections: []int{41, 58, 63},
		},
		{
			name:            "late_and_repeated_old_disconnect",
			departures:      []roomMsg{{kind: roomMsgDisconnect, playerID: 1001, connID: 41}, {kind: roomMsgDisconnect, playerID: 1001, connID: 41}},
			wantPlayers:     map[int]int{1001: 58, 1002: 63},
			wantConnections: []int{58, 63},
		},
		{
			name:            "current_disconnect_does_not_restore_old_connection",
			departures:      []roomMsg{{kind: roomMsgDisconnect, playerID: 1001, connID: 58}},
			wantPlayers:     map[int]int{1002: 63},
			wantConnections: []int{41, 63},
		},
		{
			name:            "current_then_old_disconnect",
			departures:      []roomMsg{{kind: roomMsgDisconnect, playerID: 1001, connID: 58}, {kind: roomMsgDisconnect, playerID: 1001, connID: 41}},
			wantPlayers:     map[int]int{1002: 63},
			wantConnections: []int{63},
		},
		{
			name:            "unknown_player_disconnect",
			departures:      []roomMsg{{kind: roomMsgDisconnect, playerID: 9999, connID: 0}},
			wantPlayers:     map[int]int{1001: 58, 1002: 63},
			wantConnections: []int{41, 58, 63},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			room := New(t.Name(), Config{})
			for _, message := range []roomMsg{
				{kind: roomMsgJoin, playerID: 1001, connID: 41},
				{kind: roomMsgJoin, playerID: 1002, connID: 63},
				{kind: roomMsgJoin, playerID: 1001, connID: 58},
			} {
				room.inbox <- message
			}
			for _, message := range testCase.departures {
				room.inbox <- message
			}
			close(room.inbox)
			go room.Run()
			select {
			case <-room.done:
			case <-time.After(2 * time.Second):
				t.Fatal("room did not finish processing lifecycle events")
			}
			if len(room.playerConn) != len(testCase.wantPlayers) {
				t.Errorf("current players=%v, want %v", room.playerConn, testCase.wantPlayers)
			}
			for playerID, connID := range testCase.wantPlayers {
				if current, exists := room.playerConn[playerID]; !exists || current != connID {
					t.Errorf("player %d current=%d exists=%t, want connection %d", playerID, current, exists, connID)
				}
			}
			if len(room.connSet) != len(testCase.wantConnections) {
				t.Errorf("connections=%v, want %v", room.connSet, testCase.wantConnections)
			}
			for _, connID := range testCase.wantConnections {
				if _, exists := room.connSet[connID]; !exists {
					t.Errorf("connection %d was removed unexpectedly", connID)
				}
			}
		})
	}
}

func TestRoomAcceptsOnlyCurrentConnectionText(t *testing.T) {
	oldJoin := roomMsg{kind: roomMsgJoin, playerID: 1001, connID: 41}
	newJoin := roomMsg{kind: roomMsgJoin, playerID: 1001, connID: 58}
	oldText := roomMsg{kind: roomMsgText, playerID: 1001, connID: 41, data: "old"}
	newText := roomMsg{kind: roomMsgText, playerID: 1001, connID: 58, data: "new"}
	oldDisconnect := roomMsg{kind: roomMsgDisconnect, playerID: 1001, connID: 41}
	newDisconnect := roomMsg{kind: roomMsgDisconnect, playerID: 1001, connID: 58}
	cases := []struct {
		name        string
		messages    []roomMsg
		wantHandled int
	}{
		{name: "unbound_player", messages: []roomMsg{oldText}},
		{name: "unbound_zero_connection", messages: []roomMsg{{kind: roomMsgText, playerID: 1001, connID: 0, data: "unbound"}}},
		{name: "current_before_replacement", messages: []roomMsg{oldJoin, oldText}, wantHandled: 1},
		{name: "old_text_after_replacement", messages: []roomMsg{oldJoin, newJoin, oldText}},
		{name: "new_text_after_replacement", messages: []roomMsg{oldJoin, newJoin, newText}, wantHandled: 1},
		{name: "new_text_after_old_disconnect", messages: []roomMsg{oldJoin, newJoin, oldDisconnect, newText}, wantHandled: 1},
		{name: "text_after_current_disconnect", messages: []roomMsg{newJoin, newDisconnect, newText}},
		{name: "old_connection_does_not_regain_control", messages: []roomMsg{oldJoin, newJoin, newDisconnect, oldText}},
		{name: "another_players_connection", messages: []roomMsg{oldJoin, {kind: roomMsgJoin, playerID: 1002, connID: 58}, newText}},
		{name: "other_player_keeps_control", messages: []roomMsg{oldJoin, {kind: roomMsgJoin, playerID: 1002, connID: 63}, newJoin, oldDisconnect, {kind: roomMsgText, playerID: 1002, connID: 63, data: "other"}}, wantHandled: 1},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			room := New(t.Name(), Config{})
			if len(testCase.messages) > cap(room.inbox) {
				t.Fatal("test messages exceed inbox capacity")
			}
			for _, message := range testCase.messages {
				room.inbox <- message
			}
			close(room.inbox)
			go room.Run()
			select {
			case <-room.done:
			case <-time.After(2 * time.Second):
				t.Fatal("room did not finish processing text")
			}
			if room.handled != testCase.wantHandled {
				t.Errorf("handled=%d, want %d", room.handled, testCase.wantHandled)
			}
			totalPlayerHandled := 0
			for _, state := range room.players {
				totalPlayerHandled += state.handled
			}
			if totalPlayerHandled != testCase.wantHandled {
				t.Errorf("players handled=%d, want %d", totalPlayerHandled, testCase.wantHandled)
			}
		})
	}
}

func TestRoomConnectionSet(t *testing.T) {
	room := New(t.Name(), Config{})
	messages := []roomMsg{
		{kind: roomMsgJoin, connID: 1, playerID: 1001},
		{kind: roomMsgJoin, connID: 2, playerID: 1002},
		{kind: roomMsgText, connID: 1, playerID: 1001, data: "before"},
		{kind: roomMsgDisconnect, connID: 1, playerID: 1001},
		{kind: roomMsgDisconnect, connID: 1, playerID: 1001},
		{kind: 99, connID: 2, playerID: 1002},
		{kind: roomMsgText, connID: 2, playerID: 1002, data: "after"},
	}
	if len(messages) > cap(room.inbox) {
		t.Fatal("test messages do not fit in the inbox before Run starts")
	}
	for _, message := range messages {
		room.inbox <- message
	}
	// 测试是唯一发送方；关闭邮箱后让房间 G 排空，收到 done 后才检查状态。
	close(room.inbox)
	go room.Run()
	select {
	case <-room.done:
	case <-time.After(2 * time.Second):
		t.Fatal("room did not drain its inbox and report completion")
	}

	if len(room.connSet) != 1 {
		t.Fatalf("connections=%v, want only connection 2", room.connSet)
	}
	if _, exists := room.connSet[2]; !exists {
		t.Fatalf("connections=%v, connection 2 was removed", room.connSet)
	}
	if room.handled != 2 {
		t.Fatalf("handled=%d, want 2: only before and after are body messages", room.handled)
	}
}
