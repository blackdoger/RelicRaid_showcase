package main

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"relicraid/internal/match"
	"relicraid/internal/protocol"
	"relicraid/internal/raid"
)

// 管理 G 的顶号规则（直接调用，不起 G）：同一账号第二次登录时，旧连接收到一次 raid.KickLoggedInElsewhere，
// 在线表改记新连接；新连接没有被通知。不同账号互不影响。
func TestOnLoginReplacesOlderConnection(t *testing.T) {
	rooms := NewRoomList()
	kickA := make(chan raid.KickReason, 1)
	kickB := make(chan raid.KickReason, 1)
	kickOther := make(chan raid.KickReason, 1)

	rooms.onLogin(1001, 41, kickA)
	rooms.onLogin(1002, 58, kickOther)
	if got := rooms.online[1001]; got.connID != 41 {
		t.Fatalf("first login: online[1001].connID=%d, want 41", got.connID)
	}
	wantSilent(t, "A after its own first login", kickA)

	rooms.onLogin(1001, 42, kickB)
	if got := rooms.online[1001]; got.connID != 42 {
		t.Errorf("after the second device logged in: online[1001].connID=%d, want 42", got.connID)
	}
	select {
	case reason := <-kickA:
		if reason != raid.KickLoggedInElsewhere {
			t.Errorf("old connection got reason %d, want raid.KickLoggedInElsewhere", reason)
		}
	default:
		t.Error("old connection was not told it was logged in elsewhere")
	}
	wantSilent(t, "the new connection", kickB)
	wantSilent(t, "another player's connection", kickOther)
	if got := rooms.online[1002]; got.connID != 58 {
		t.Errorf("another player's login changed: online[1002].connID=%d, want 58", got.connID)
	}
}

// 三台设备依次登录：每次只挤掉"当时在线的那一台"。已经被挤掉的 A 不能再收到第二次通知——
// 它的通道容量只有 1，第二次发送会把管理 G 卡死。
func TestOnLoginNotifiesEachConnectionAtMostOnce(t *testing.T) {
	rooms := NewRoomList()
	kicks := []chan raid.KickReason{make(chan raid.KickReason, 1), make(chan raid.KickReason, 1), make(chan raid.KickReason, 1)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i, kick := range kicks {
			rooms.onLogin(1001, 41+i, kick)
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("onLogin blocked: an already replaced connection was notified a second time")
	}
	for i, kick := range kicks[:2] {
		if got := len(kick); got != 1 {
			t.Errorf("device %d received %d notifications, want exactly 1", i, got)
		}
	}
	wantSilent(t, "the latest device", kicks[2])
	if got := rooms.online[1001].connID; got != 43 {
		t.Errorf("online[1001].connID=%d, want the latest device 43", got)
	}
}

// 同一条连接重复登录（不会正常发生，但不能因此把自己挤掉）。
func TestOnLoginSameConnectionTwice(t *testing.T) {
	rooms := NewRoomList()
	kick := make(chan raid.KickReason, 1)
	rooms.onLogin(1001, 41, kick)
	rooms.onLogin(1001, 41, kick)
	wantSilent(t, "a connection logging in twice", kick)
	if got := rooms.online[1001].connID; got != 41 {
		t.Errorf("online[1001].connID=%d, want 41", got)
	}
}

// 注销只删自己：被挤掉的旧连接迟到的 Logout 不能把新连接的登记删掉。
func TestOnLogoutOnlyRemovesCurrentConnection(t *testing.T) {
	rooms := NewRoomList()
	rooms.onLogin(1001, 41, make(chan raid.KickReason, 1))
	rooms.onLogin(1001, 42, make(chan raid.KickReason, 1))
	rooms.onLogout(1001, 41)
	if got, ok := rooms.online[1001]; !ok || got.connID != 42 {
		t.Fatalf("old connection's late logout: online[1001]=%+v ok=%t, want the new connection 42", got, ok)
	}
	rooms.onLogout(1001, 42)
	if _, ok := rooms.online[1001]; ok {
		t.Error("current connection logged out but its entry remains")
	}
	rooms.onLogout(1001, 42) // 重复注销无害
	rooms.onLogout(9999, 1)  // 不存在的账号无害
}

func wantSilent(t *testing.T, who string, kick chan raid.KickReason) {
	t.Helper()
	select {
	case reason := <-kick:
		t.Errorf("%s was kicked (reason %d), want no notification", who, reason)
	default:
	}
}

type observedQueue struct {
	matchmaker
	enqueued chan struct{}
}

func (q observedQueue) Enqueue(e match.Entry[raidRoom]) {
	q.matchmaker.Enqueue(e)
	close(q.enqueued)
}

// 端到端：旧设备 A 不管在哪个阶段，同一账号的新设备 B 一登录，A 就收到 4005 并断开，B 正常继续。
// 走真实的连接 G、管理 G、匹配 G、房间 G。
func TestLoginElsewhereKicksOldDevice(t *testing.T) {
	for _, where := range []string{"in_room", "queued"} {
		t.Run(where, func(t *testing.T) {
			rooms := NewRoomList()
			requests := make(chan RoomRequest)
			managerDone := make(chan struct{})
			stop := make(chan struct{})
			// 两个连接已通过同一账号的鉴权。

			go RoomMonitor(requests, rooms, managerDone)
			matcher := match.New(buildMatchRoom(requests), rooms.occupied)
			go matcher.Run()

			serverA, clientA := newWebSocketTestPair(t)
			serverB, clientB := newWebSocketTestPair(t)
			var group sync.WaitGroup
			doneA, doneB := make(chan struct{}), make(chan struct{})
			queue := observedQueue{matcher, make(chan struct{})}
			group.Add(1)
			go func() { defer close(doneA); responseWs(serverA, 41, &group, stop, requests, 1001, queue) }()
			connections := []chan struct{}{doneA}
			t.Cleanup(func() {
				close(stop)
				clientA.Close()
				clientB.Close()
				for _, done := range connections {
					select {
					case <-done:
					case <-time.After(3 * time.Second):
						t.Error("connection did not finish")
						return
					}
				}
				group.Wait()
				matcher.Close()
				waitDone(t, matcher.Done(), "matcher shutdown")
				close(requests)
				waitDone(t, managerDone, "manager shutdown")
				// 管理 G 已退出，才读它的表：两条连接都已注销，在线表为空。
				if len(rooms.online) != 0 {
					t.Errorf("online=%v after both connections ended, want empty", rooms.online)
				}
				for id, pending := range rooms.pendingJoins {
					if len(pending) != 0 {
						t.Errorf("pendingJoins[%s]=%v, want empty", id, pending)
					}
				}
				for _, room := range rooms.rooms {
					room.Close()
				}
				for _, room := range rooms.rooms {
					waitDone(t, room.Done(), "room shutdown")
				}
			})

			read := func(c *websocket.Conn) (protocol.ResponseJson, error) {
				c.SetReadDeadline(time.Now().Add(2 * time.Second))
				var r protocol.ResponseJson
				err := readNonPresence(c, &r)
				return r, err
			}

			var roomID string
			first := protocol.RequestJson{Type: "create", Token: "device-a"}
			if where == "queued" {
				first = protocol.RequestJson{Type: "match", Token: "device-a"}
			}
			if err := clientA.WriteJSON(first); err != nil {
				t.Fatal(err)
			}
			if where == "in_room" {
				if r, err := read(clientA); err != nil || r.Type != "joined" {
					t.Fatalf("A create: %+v %v", r, err)
				} else {
					roomID = r.RoomID
				}
			} else {
				waitDone(t, queue.enqueued, "A enqueue")
			}
			// B 只建连，不发首包，A 就应收到 4005。
			group.Add(1)
			connections = append(connections, doneB)
			go func() { defer close(doneB); responseWs(serverB, 42, &group, stop, requests, 1001, matcher) }()
			_, errA := read(clientA)
			var closeErr *websocket.CloseError
			if !errors.As(errA, &closeErr) || closeErr.Code != 4005 {
				t.Fatalf("A after B logged in: err=%v, want a close frame with code 4005", errA)
			}
			select {
			case <-doneA:
			case <-time.After(2 * time.Second):
				t.Fatal("A's connection G did not exit after being logged in elsewhere")
			}

			next := protocol.RequestJson{Type: "create"}
			if where == "in_room" {
				next = protocol.RequestJson{Type: "join", RoomID: roomID}
			}
			if err := clientB.WriteJSON(next); err != nil {
				t.Fatal(err)
			}
			r, err := read(clientB)
			if err != nil || r.Type != "joined" {
				t.Fatalf("B should log in normally: %+v %v", r, err)
			}

			// B 不受影响。
			if err := clientB.WriteJSON(protocol.RequestJson{Type: "text", Data: "B is the only device"}); err != nil {
				t.Fatal(err)
			}
			if echo, err := read(clientB); err != nil || echo.Type != "text" || echo.PlayerID != 1001 {
				t.Errorf("B after A was kicked: %+v %v", echo, err)
			}
		})
	}
}
