package main

import (
	"reflect"
	"sync"
	"testing"
	"time"

	"relicraid/internal/protocol"
	"relicraid/internal/raid"
)

// 满员与过期席位由房间判断（raid 的 TestRoomCapacityAdmission）。这里测连接 G 一侧：
// 房间回满员时连接写 room_full 并断开，回快照时写 joined；两种情况都先登记 pending、最后结束 pending 并 Disconnect。
func TestResponseWsRoomCapacity(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "retained_room_full"
		verdict := raid.JoinResult{Err: raid.ErrRoomFull}
		if expired {
			name = "expired_seat_available"
			verdict = raid.JoinResult{SnapShot: protocol.PlayerSnapShot{Phase: "waiting", HP: freshHP}}
		}
		t.Run(name, func(t *testing.T) {
			server, client := newWebSocketTestPair(t)
			rooms := NewRoomList()
			room := newFakeRoom("capacity", 16)
			rooms.rooms[room.ID()] = room
			rooms.allowedPlayers[room.ID()] = map[int]struct{}{1003: {}}
			requests := make(chan RoomRequest)
			managerDone := make(chan struct{})
			connectionDone := make(chan struct{})
			go RoomMonitor(requests, rooms, managerDone)
			var group sync.WaitGroup
			group.Add(1)
			go func() {
				defer close(connectionDone)
				responseWs(server, 58, &group, make(chan struct{}), requests, 1003, nil)
			}()
			t.Cleanup(func() {
				client.Close()
				server.Close()
				select {
				case <-connectionDone:
				case <-time.After(2 * time.Second):
					t.Error("capacity connection did not stop")
					return
				}
				close(requests)
				select {
				case <-managerDone:
				case <-time.After(2 * time.Second):
					t.Error("manager did not finish pending cleanup")
					return
				}
				if len(rooms.pendingJoins[room.ID()]) != 0 {
					t.Error("admission left pending records")
				}
				assertCalls(t, takeCalls(room), []roomCall{{kind: callDisconnect, connID: 58, playerID: 1003}})
			})
			if err := client.WriteJSON(protocol.RequestJson{Type: "join", RoomID: room.ID(), Token: "third-token"}); err != nil {
				t.Fatal(err)
			}
			join := waitCall(t, room)
			assertRoomCall(t, 0, join, roomCall{kind: callJoin, connID: 58, playerID: 1003})
			join.joined <- verdict
			client.SetReadDeadline(time.Now().Add(2 * time.Second))
			var reply protocol.ResponseJson
			if err := client.ReadJSON(&reply); err != nil {
				t.Fatal(err)
			}
			want := protocol.ResponseJson{Type: "error", Code: "room_full"}
			if expired {
				want = protocol.ResponseJson{Type: "joined", RoomID: room.ID(), PlayerID: 1003, State: &protocol.PlayerSnapShot{Phase: "waiting", HP: freshHP}}
			}
			if !reflect.DeepEqual(reply, want) {
				t.Errorf("capacity reply=%+v, want %+v", reply, want)
			}
			if !expired {
				select {
				case <-connectionDone:
				case <-time.After(2 * time.Second):
					t.Fatal("full-room rejection did not close connection")
				}
			}
		})
	}
}
