package raid

import (
	"errors"
	"reflect"
	"relicraid/internal/protocol"
	"sync"
	"testing"
	"time"
)

func TestRoomCapacityAdmission(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		playerID int
		expired  bool
		online   bool
		wantFull bool
	}{
		{name: "retained_seats_reject_new_player", playerID: 1003, wantFull: true},
		{name: "online_seats_reject_new_player", playerID: 1003, online: true, wantFull: true},
		{name: "retained_player_reuses_seat", playerID: 1001},
		{name: "replacement_reuses_seat", playerID: 1001, online: true},
		{name: "expired_seat_admits_new_player", playerID: 1003, expired: true},
		{name: "expired_player_gets_fresh_state", playerID: 1001, expired: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			room := New(t.Name(), Config{})
			first := &playerState{handled: 7, disconnectTimeAt: time.Now().Add(-time.Minute)}
			second := &playerState{handled: 9, disconnectTimeAt: time.Now().Add(-time.Minute)}
			room.players[1001] = first
			room.players[1002] = second
			oldKick := make(chan KickReason, 1)
			if scenario.expired {
				first.disconnectTimeAt = time.Now().Add(-4 * time.Minute)
			}
			if scenario.online {
				first.disconnectTimeAt = time.Time{}
				second.disconnectTimeAt = time.Time{}
				room.playerConn[1001] = 41
				room.playerConn[1002] = 42
				room.connSet[41] = struct{}{}
				room.connSet[42] = struct{}{}
				room.connKick[41] = oldKick
			}
			beforeFirst, beforeSecond := *first, *second
			joined := make(chan JoinResult, 1)
			newKick := make(chan KickReason, 1)
			room.inbox <- roomMsg{kind: roomMsgJoin, connID: 58, playerID: scenario.playerID, joined: joined, kicked: newKick}
			if scenario.wantFull {
				room.inbox <- roomMsg{kind: roomMsgJoin, connID: 59, playerID: 1004}
				room.inbox <- roomMsg{kind: roomMsgText, connID: 58, playerID: scenario.playerID, data: "rejected text"}
				room.inbox <- roomMsg{kind: roomMsgDisconnect, connID: 58, playerID: scenario.playerID}
			}
			close(room.inbox)
			go room.Run()
			select {
			case <-room.Done():
			case <-time.After(2 * time.Second):
				t.Fatal("room did not finish capacity admission")
			}
			if len(joined) != 1 {
				t.Fatal("join did not produce exactly one result")
			}
			result := <-joined
			if len(room.players) != roomCapacity || room.players[1002] != second || *second != beforeSecond {
				t.Fatal("admission changed capacity or unrelated player state")
			}
			if scenario.wantFull {
				if !errors.Is(result.Err, ErrRoomFull) || !reflect.DeepEqual(result.SnapShot, protocol.PlayerSnapShot{}) {
					t.Errorf("full room returned %+v", result)
				}
				if room.players[1001] != first || *first != beforeFirst || room.handled != 0 {
					t.Error("rejection changed retained player or progress")
				}
				wantConnections := 0
				wantKicks := 0
				if scenario.online {
					wantConnections = 2
					wantKicks = 1
				}
				if len(room.playerConn) != wantConnections || len(room.connSet) != wantConnections || len(room.connKick) != wantKicks {
					t.Error("rejected join left connection registrations")
				}
			} else {
				wantHandled := 0
				if scenario.playerID == 1001 && !scenario.expired {
					wantHandled = 7
					if room.players[1001] != first {
						t.Error("reconnect replaced retained state")
					}
				}
				if result.Err != nil || result.SnapShot.Handled != wantHandled || room.playerConn[scenario.playerID] != 58 || room.connKick[58] != newKick {
					t.Errorf("admission failed or registered wrong connection: %+v", result)
				}
				if !room.players[scenario.playerID].disconnectTimeAt.IsZero() {
					t.Error("admitted player remains marked offline")
				}
			}
			select {
			case reason := <-oldKick:
				if reason != KickReplaced {
					t.Errorf("old connection kick reason=%d, want KickReplaced", reason)
				}
				if !scenario.online || scenario.playerID != 1001 {
					t.Error("unrelated old connection was kicked")
				}
			default:
				if scenario.online && scenario.playerID == 1001 {
					t.Error("replacement did not kick old connection")
				}
			}
		})
	}
}

func TestRoomCapacityConcurrentLastSeat(t *testing.T) {
	room := New(t.Name(), Config{})
	room.players[1001] = &playerState{disconnectTimeAt: time.Now().Add(-time.Minute)}
	go room.Run()
	t.Cleanup(func() {
		close(room.inbox)
		select {
		case <-room.Done():
		case <-time.After(2 * time.Second):
			t.Error("room did not stop")
		}
	})
	start := make(chan struct{})
	results := make(chan JoinResult, 2)
	var senders sync.WaitGroup
	for _, playerID := range []int{1002, 1003} {
		senders.Add(1)
		go func(playerID int) {
			defer senders.Done()
			<-start
			room.inbox <- roomMsg{kind: roomMsgJoin, playerID: playerID, connID: playerID, joined: results}
		}(playerID)
	}
	close(start)
	senders.Wait()
	successes, rejections := 0, 0
	for received := 0; received < 2; received++ {
		select {
		case result := <-results:
			if result.Err == nil {
				successes++
			} else if errors.Is(result.Err, ErrRoomFull) {
				rejections++
			} else {
				t.Fatalf("unexpected admission error: %v", result.Err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent join did not receive a result")
		}
	}
	if successes != 1 || rejections != 1 {
		t.Errorf("successes=%d full=%d, want one each", successes, rejections)
	}
}
