package main

import (
	"reflect"
	"relicraid/internal/drop"
	"relicraid/internal/match"
	"relicraid/internal/raid"
	"slices"
	"testing"
	"time"
)

// runBuilds 让管理 G 处理完 requests 后退出，按房间 ID 返回每次建房的记录，并在测试结束时停掉建出的房间。
func runBuilds(t *testing.T, rooms *Rooms, requests chan RoomRequest) map[string]roomBuild {
	t.Helper()
	builds := recordRoomBuilds(rooms)
	close(requests)
	finished := make(chan struct{})
	go RoomMonitor(requests, rooms, finished)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("manager did not finish")
	}
	t.Cleanup(func() {
		for _, room := range rooms.rooms {
			room.Close()
			<-room.Done()
		}
	})
	byID := make(map[string]roomBuild)
	for len(builds) > 0 {
		build := <-builds
		byID[build.id] = build
	}
	return byID
}

// 管理 G 建的两种房间（create、按名单建房）都拿到 Rooms.settle。
func TestManagerHandsSettleToNewRooms(t *testing.T) {
	settled := make(chan raid.ClaimRequest, 1)
	rooms := NewRoomList()
	rooms.settle = func(req raid.ClaimRequest) ([]drop.Relic, error) {
		settled <- req
		return nil, nil
	}
	requests := make(chan RoomRequest, 2)
	createReply := make(chan BindResult, 1)
	matchReply := make(chan BindResult, 1)
	requests <- RoomRequest{kind: mgrReqKindCreate, connID: 7, request: "CREATE BY USER", reply: createReply, playerID: 1001}
	requests <- RoomRequest{kind: mgrReqKindCreateForMatch, members: leasedPair(t, rooms, 1002, 1003), reply: matchReply}
	builds := runBuilds(t, rooms, requests)
	for name, reply := range map[string]chan BindResult{"create": createReply, "create_for_match": matchReply} {
		result := <-reply
		if !result.ok || result.room == nil {
			t.Fatalf("%s: result = %+v, want a room", name, result)
		}
		// 函数值只能和 nil 比较，所以调用一次，看调到的是不是 rooms.settle。房间自己用不用 cfg.Settle 由 raid 的测试管。
		settle := builds[result.room.ID()].cfg.Settle
		if settle == nil {
			t.Fatalf("%s: room built without a settle function", name)
		}
		settle(raid.ClaimRequest{RoomID: name})
		select {
		case req := <-settled:
			if req.RoomID != name {
				t.Errorf("%s: settle got roomID %q", name, req.RoomID)
			}
		default:
			t.Errorf("%s: room's settle is not Rooms.settle", name)
		}
	}
}

// 开发模式的 boss 血量：管理 G 建的两种房间都拿到 Rooms.bossHP。房间怎么用它由 raid 的测试管。
func TestManagerHandsBossHPToNewRooms(t *testing.T) {
	rooms := NewRoomList()
	rooms.bossHP = 500
	requests := make(chan RoomRequest, 2)
	createReply := make(chan BindResult, 1)
	matchReply := make(chan BindResult, 1)
	requests <- RoomRequest{kind: mgrReqKindCreate, connID: 7, request: "CREATE BY USER", reply: createReply, playerID: 1001}
	requests <- RoomRequest{kind: mgrReqKindCreateForMatch, members: leasedPair(t, rooms, 1002, 1003), reply: matchReply}
	builds := runBuilds(t, rooms, requests)
	for name, reply := range map[string]chan BindResult{"create": createReply, "create_for_match": matchReply} {
		result := <-reply
		if !result.ok || result.room == nil {
			t.Fatalf("%s: result = %+v, want a room", name, result)
		}
		if got := builds[result.room.ID()].cfg.BossHP; got != 500 {
			t.Errorf("%s: room built with BossHP %d, want Rooms.bossHP 500", name, got)
		}
	}
}

// 管理 G 建房时把名单交给房间：create 房间是创建者一人，match 房间是名单上的全部成员。
func TestRoomMonitorSetsRoster(t *testing.T) {
	rooms := NewRoomList()
	requests := make(chan RoomRequest, 2)
	createReply := make(chan BindResult, 1)
	matchReply := make(chan BindResult, 1)
	requests <- RoomRequest{kind: mgrReqKindCreate, connID: 7, request: "CREATE BY USER", reply: createReply, playerID: 1001}
	requests <- RoomRequest{kind: mgrReqKindCreateForMatch, reply: matchReply, members: leasedPair(t, rooms, 1002, 1003)}
	builds := runBuilds(t, rooms, requests)

	created, matched := (<-createReply).room, (<-matchReply).room
	if created == nil || matched == nil {
		t.Fatalf("create room=%v match room=%v, want both built", created, matched)
	}
	createCfg, matchCfg := builds[created.ID()].cfg, builds[matched.ID()].cfg
	for _, tc := range []struct {
		name string
		got  []int
		want []int
	}{
		{name: "create", got: createCfg.Roster, want: []int{1001}},
		{name: "match", got: matchCfg.Roster, want: []int{1002, 1003}},
	} {
		// 匹配房间的名单是遍历 allowedPlayers 得到的，map 遍历顺序不固定，排序后再比。
		got := slices.Sorted(slices.Values(tc.got))
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s roster=%v, want %v", tc.name, got, tc.want)
		}
	}
	for _, cfg := range []raid.Config{createCfg, matchCfg} {
		for _, id := range cfg.Roster {
			if !rooms.occupied.Owns(id, cfg.Leases[id]) {
				t.Fatalf("missing seat for %d", id)
			}
		}
	}
}

func leasedPair(t *testing.T, rooms *Rooms, a, b int) []match.Entry[raidRoom] {
	t.Helper()
	pair := []match.Entry[raidRoom]{{PlayerID: a, ConnID: 41}, {PlayerID: b, ConnID: 58}}
	for i := range pair {
		l, ok := rooms.occupied.Acquire(pair[i].PlayerID)
		if !ok {
			t.Fatal("already occupied")
		}
		pair[i].Lease = l
	}
	return pair
}

// 发往管理 G 的 RoomRequest 种类，数值同样钉死。
func TestMgrReqKindValues(t *testing.T) {
	tests := []struct {
		name string
		got  mgrReqKind
		want int
	}{
		{name: "join", got: mgrReqKindJoin, want: 1},
		{name: "create", got: mgrReqKindCreate, want: 3},
		{name: "pending_end", got: mgrReqKindPendingEnd, want: 4},
		{name: "create_for_match", got: mgrReqKindCreateForMatch, want: 5},
		{name: "login", got: mgrReqKindLogin, want: 6},
		{name: "logout", got: mgrReqKindLogout, want: 7},
	}
	for _, tc := range tests {
		if int(tc.got) != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, tc.got, tc.want)
		}
	}

	var zero RoomRequest
	for _, tc := range tests {
		if zero.kind == tc.got {
			t.Errorf("zero-value RoomRequest.kind matches %s; an unset kind must not be a valid request", tc.name)
		}
	}
}
