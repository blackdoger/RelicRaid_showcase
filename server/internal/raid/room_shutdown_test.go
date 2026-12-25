package raid

import (
	"errors"
	"testing"
	"time"
)

// 停服顺序：
//   - 跑腿 G 的结算结果不再发进 inbox，而是发往房间自己的结果通道（New 里创建，无缓冲，从不关闭），
//     元素是新的小结构体（playerID + claimResult）。roomMsg.claim 字段与 roomMsgClaimResult 删除，13 不复用。
//   - Run：inbox 关闭表示"不会再有外部输入"，不再立刻返回。把 Run 里的局部变量 inbox 设成 nil
//     （不改 room.inbox 字段：main 也读它），继续等结果通道；inbox 已关闭且 pendingClaims == 0 才返回。
//     与 matcher.run 的 `requests = nil` + `count == 0 && requests == nil` 同一写法。
//    - main：等待 managerDone 后、关闭 inbox 前调用 stopAll()。
//   - store.DBConfig(dsn)（原 main 的 dbConfig）：mysql.ParseDSN 解析环境变量，再由代码设 ReadTimeout / WriteTimeout = 4s，
//     main 与 openTestDB 都用 sql.OpenDB(mysql.NewConnector(cfg)) 打开。

// stopAsync 像 main 停服那样关闭 inbox（经 stops，所以 cleanup 不会再关一次），在另一个 G 里等房间退出。
// 返回的通道在房间退出（或 stops 等满 2 秒报错）之后关闭。
func stopAsync(room *Room) <-chan struct{} {
	stop := stops[room]
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	return stopped
}

// wantStillRunning 断言房间在一小段时间内没有退出。
func wantStillRunning(t *testing.T, room *Room, why string) {
	t.Helper()
	select {
	case <-room.done:
		t.Fatalf("%s: room exited while a claim was still settling; "+
			"the errand G would later send its result to a room nobody reads", why)
	case <-time.After(200 * time.Millisecond):
	}
}

func waitStopped(t *testing.T, stopped <-chan struct{}, why string) {
	t.Helper()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s: room did not exit", why)
	}
}

// 停服时有一次结算在路上：inbox 关了，房间不能走；结果到了照常处理（推给玩家），然后才退出。
// 旧写法（结果发进 inbox）在这里 panic：send on closed channel。
func TestRoomWaitsForPendingClaimAfterInboxClosed(t *testing.T) {
	f := newFakeSettle()
	room, sends := startClaimRoom(t, []int{1}, []int{1}, f)
	claim(t, room, 1, 1)
	f.waitCall(t, "player 1 claims")

	stopped := stopAsync(room)
	wantStillRunning(t, room, "inbox closed, 1 claim settling")

	f.finish(t, settledRelics, nil)
	waitStopped(t, stopped, "the last claim result arrived")
	if got := nextClaimReply(t, sends[1], "player 1"); got.Type != "claimed" {
		t.Errorf("reply after shutdown = %+v, want claimed (the result is still handled)", got)
	}
}

// 两次结算在路上：第一个结果到了还不能走，要等计数归零。
func TestRoomWaitsForEveryPendingClaim(t *testing.T) {
	f := newFakeSettle()
	room, _ := startClaimRoom(t, []int{1, 2}, []int{1, 2}, f)
	claim(t, room, 1, 1)
	f.waitCall(t, "player 1 claims")
	claim(t, room, 2, 2)
	f.waitCall(t, "player 2 claims")

	stopped := stopAsync(room)
	wantStillRunning(t, room, "inbox closed, 2 claims settling")

	f.finish(t, settledRelics, nil)
	wantStillRunning(t, room, "inbox closed, 1 claim still settling")

	f.finish(t, nil, errors.New("db down"))
	waitStopped(t, stopped, "both claim results arrived")
}

// 结果都回来了（一成一败）之后再停服：计数已归零，关了 inbox 立刻退出。
// 抓的是"失败分支忘了 -1"或"只在成功时 -1"：计数停在 1，房间永远等下去。
func TestRoomStopsAtOnceWhenNoClaimPending(t *testing.T) {
	f := newFakeSettle()
	room, sends := startClaimRoom(t, []int{1, 2}, []int{1, 2}, f)
	claim(t, room, 1, 1)
	f.waitCall(t, "player 1 claims")
	f.finish(t, nil, errors.New("db down"))
	nextClaimReply(t, sends[1], "player 1")
	claim(t, room, 2, 2)
	f.waitCall(t, "player 2 claims")
	f.finish(t, settledRelics, nil)
	nextClaimReply(t, sends[2], "player 2")

	waitStopped(t, stopAsync(room), "no claim pending")
}
