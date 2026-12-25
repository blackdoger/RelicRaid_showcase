package main

import (
	"sync"
	"testing"
	"time"

	"relicraid/internal/protocol"
	"relicraid/internal/raid"
)

// freshHP 是真房间给新玩家的血量（raid 里的 playerMaxHP，未导出）。只在需要真房间快照的测试里用。
const freshHP = 100

type roomCallKind string

const (
	callJoin       roomCallKind = "join"
	callText       roomCallKind = "text"
	callDisconnect roomCallKind = "disconnect"
	callMove       roomCallKind = "move"
	callAct        roomCallKind = "act"
)

// roomCall 是假房间记下的一次调用。拆包前测试直接读 room.inbox 检查连接 G 发了什么；
// 房间搬进 internal/raid 后 inbox 不可见，改由假房间把每次调用记成一条 roomCall。
type roomCall struct {
	kind     roomCallKind
	connID   int
	playerID int
	data     string
	x, y     float64
	act      raid.Action
	joined   chan<- raid.JoinResult
	kicked   chan<- raid.KickReason
	send     chan<- protocol.ResponseJson
}

// fakeRoom 实现 managedRoom，把每次调用按顺序放进 calls。
// calls 的容量决定调用会不会阻塞：容量 0 模拟"不处理消息的房间"，调用方停在调用上，直到测试读走。
type fakeRoom struct {
	id    string
	calls chan roomCall
	// autoJoin：Join 记下后立刻回复空的 JoinResult。
	autoJoin bool
	// inner 非 nil：记下后再转给真房间，用于既要检查调用、又要真房间回快照和广播的测试。真房间由测试自己 Run。
	inner *raid.Room
	// manualJoin：Join 只记下不转发，由测试自己调用 inner.Join（可以换掉 joined，截下房间的回复）。
	manualJoin bool
	closeOnce  sync.Once
	done       chan struct{}
}

var _ managedRoom = (*fakeRoom)(nil)

func newFakeRoom(id string, capacity int) *fakeRoom {
	return &fakeRoom{id: id, calls: make(chan roomCall, capacity), done: make(chan struct{})}
}

// newRecordingRoom 记下每次调用，再转给真房间 inner。
func newRecordingRoom(inner *raid.Room) *fakeRoom {
	room := newFakeRoom(inner.ID(), 16)
	room.inner = inner
	return room
}

func (room *fakeRoom) ID() string { return room.id }

func (room *fakeRoom) Join(connID, playerID int, joined chan<- raid.JoinResult, kicked chan<- raid.KickReason, send chan<- protocol.ResponseJson) {
	room.calls <- roomCall{kind: callJoin, connID: connID, playerID: playerID, joined: joined, kicked: kicked, send: send}
	if room.autoJoin {
		joined <- raid.JoinResult{}
	}
	if room.inner != nil && !room.manualJoin {
		room.inner.Join(connID, playerID, joined, kicked, send)
	}
}

func (room *fakeRoom) Move(connID, playerID int, x, y float64) {
	room.calls <- roomCall{kind: callMove, connID: connID, playerID: playerID, x: x, y: y}
	if room.inner != nil {
		room.inner.Move(connID, playerID, x, y)
	}
}

func (room *fakeRoom) Chat(connID, playerID int, text string) {
	room.calls <- roomCall{kind: callText, connID: connID, playerID: playerID, data: text}
	if room.inner != nil {
		room.inner.Chat(connID, playerID, text)
	}
}

func (room *fakeRoom) Act(connID, playerID int, act raid.Action) {
	room.calls <- roomCall{kind: callAct, connID: connID, playerID: playerID, act: act}
	if room.inner != nil {
		room.inner.Act(connID, playerID, act)
	}
}

func (room *fakeRoom) Disconnect(connID, playerID int) {
	room.calls <- roomCall{kind: callDisconnect, connID: connID, playerID: playerID}
	if room.inner != nil {
		room.inner.Disconnect(connID, playerID)
	}
}

// CanRecycle：管理 G 只对回收通道送来的 *raid.Room 调用它，假房间进不了回收通道，所以一律 false。
func (room *fakeRoom) CanRecycle() bool {
	if room.inner != nil {
		return room.inner.CanRecycle()
	}
	return false
}

func (room *fakeRoom) Close() {
	if room.inner != nil {
		room.inner.Close()
		return
	}
	room.closeOnce.Do(func() { close(room.done) })
}

func (room *fakeRoom) Done() <-chan struct{} {
	if room.inner != nil {
		return room.inner.Done()
	}
	return room.done
}

// waitCall 等下一次调用，2 秒没有就失败。
func waitCall(t *testing.T, room *fakeRoom) roomCall {
	t.Helper()
	select {
	case call := <-room.calls:
		return call
	case <-time.After(2 * time.Second):
		t.Fatalf("room %s received no call", room.id)
		return roomCall{}
	}
}

// takeCalls 取出已经记下的全部调用。只在调用方（连接 G）退出之后用，否则可能漏掉还没发出的调用。
func takeCalls(room *fakeRoom) []roomCall {
	var got []roomCall
	for {
		select {
		case call := <-room.calls:
			got = append(got, call)
		default:
			return got
		}
	}
}

// assertRoomCall 比较一次调用。Join 带的三个通道只检查容量（joined、kicked 为 1，send 为 32），不比较值。
func assertRoomCall(t *testing.T, index int, got roomCall, want roomCall) {
	t.Helper()
	if want.kind == callJoin {
		if got.joined == nil || cap(got.joined) != 1 {
			t.Fatalf("room call %d must carry a confirmation channel with capacity 1", index)
		}
		got.joined = nil
		if got.kicked == nil || cap(got.kicked) != 1 {
			t.Fatalf("room call %d must carry a kick channel with capacity 1", index)
		}
		got.kicked = nil
		// 下行队列容量与真实连接保持一致。
		if got.send != nil && cap(got.send) != 32 {
			t.Fatalf("room call %d send queue capacity=%d, want 32", index, cap(got.send))
		}
		got.send = nil
	}
	if got != want {
		t.Fatalf("room call %d=%+v, want %+v", index, got, want)
	}
}

// assertCalls 逐条比较调用序列。
func assertCalls(t *testing.T, got []roomCall, want []roomCall) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("room received %d calls %+v, want %d", len(got), got, len(want))
	}
	for i := range want {
		assertRoomCall(t, i, got[i], want[i])
	}
}

// roomBuild 是管理 G 一次建房的记录：传给建房函数的参数和建出的真房间。
type roomBuild struct {
	id   string
	cfg  raid.Config
	room *raid.Room
}

// recordRoomBuilds 把 rooms.newRoom 换成"先记下再 raid.New"。记录在管理 G 里写进通道、测试 G 读，没有数据竞争。
func recordRoomBuilds(rooms *Rooms) <-chan roomBuild {
	builds := make(chan roomBuild, 16)
	rooms.newRoom = func(id string, cfg raid.Config) *raid.Room {
		room := raid.New(id, cfg)
		builds <- roomBuild{id: id, cfg: cfg, room: room}
		return room
	}
	return builds
}

// newStoppedTimer 给直接调用 handlingText 的测试用：心跳计时器只会被 Reset，不会真的到期触发。
func newStoppedTimer() *time.Timer {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	return timer
}
