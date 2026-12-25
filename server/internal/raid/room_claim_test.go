package raid

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"relicraid/internal/drop"
	"sync"
	"testing"
	"time"

	"relicraid/internal/protocol"
)

// 房间侧结算：
//   - Room.settle func(ClaimRequest) ([]drop.Relic, error)：New 默认 settleUnavailable（直接返回房间自己的 errSettleUnavailable，fail-closed）；
//     管理 G 建房时换成 Rooms.settle（不为 nil 时）；房间测试换成假函数，不连库。
//   - claimed 三态：不在 map 里 = 没领；claimSettling = 结算中；claimDone = 已领。
//   - onClaim（房间 G）：已领 → error already_claimed；结算中 → error claim_pending；
//     没领 → 记 claimSettling、pendingClaims++、claimedAt 取 room.now()，构造 ClaimRequest，然后 go 跑腿 G：
//     调 settle(req)，把结果（playerID + relics + err）发往房间的结果通道。
//     跑腿 G 不碰房间字段。claim 用指针：roomMsg 里放切片就不能再用 == 比较（connection_test.go 在比较）。
//   - Run 里结果通道单独一个 case（不走 handleAction）：先 pendingClaims--；
//     成功 → claimDone，推 claimed（relics 转成线上格式）；任何错误 → 删掉（退回没领），推 error claim_unconfirmed。
//     推给结果到达时该玩家的当前连接（playerConn），没有就不推；不看阶段。
//   - isEmpty：pendingClaims > 0 返回 false。
//   - enterPhase：进 fighting 记 fightStartedAt，进 rewarding 记 clearedAt（都用 room.now()）。

// settleOutcome 是测试交给假结算函数的结果。
type settleOutcome struct {
	relics []drop.Relic
	err    error
}

// fakeSettle 是可控的假结算函数：每次调用先把请求交给测试（calls），再等测试给结果（results）才返回。
// 测试不给结果，调用就一直等，用来模拟"数据库还没回来"。
type fakeSettle struct {
	calls   chan ClaimRequest
	results chan settleOutcome
}

func newFakeSettle() *fakeSettle {
	return &fakeSettle{calls: make(chan ClaimRequest, 8), results: make(chan settleOutcome)}
}

func (f *fakeSettle) settle(req ClaimRequest) ([]drop.Relic, error) {
	f.calls <- req
	out := <-f.results
	return out.relics, out.err
}

// waitCall 等跑腿 G 调用 settle，返回它带来的请求。
func (f *fakeSettle) waitCall(t *testing.T, why string) ClaimRequest {
	t.Helper()
	select {
	case req := <-f.calls:
		return req
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: settle was not called", why)
		return ClaimRequest{}
	}
}

// wantNoCall 断言没有新的 settle 调用。跑腿 G 是异步启动的，所以多等一小会儿再下结论。
func (f *fakeSettle) wantNoCall(t *testing.T, why string) {
	t.Helper()
	select {
	case req := <-f.calls:
		t.Errorf("%s: settle was called again with %+v", why, req)
	case <-time.After(100 * time.Millisecond):
	}
}

// finish 让正在等的那次调用返回 relics, err。
func (f *fakeSettle) finish(t *testing.T, relics []drop.Relic, err error) {
	t.Helper()
	select {
	case f.results <- settleOutcome{relics, err}:
	case <-time.After(2 * time.Second):
		t.Fatal("no settle call was waiting for a result")
	}
}

// settleUntilTestEnds 是旧测试房间（startFightRoom 等）的结算函数：测试结束之前一直不返回，
// errUnconfirmedForTest 代替 store 的 errClaimUnconfirmed（raid 不导入 store）：房间不区分结算错误的种类，
// 任何错误都按"未确认"处理，所以用哪个错误值都一样。
var errUnconfirmedForTest = errors.New("claimed unconfirmed")

// 测试结束时（t.Context() 在 cleanup 之前取消）返回 errUnconfirmedForTest。
// 房间等待在途结算返回后才退出，测试清理时必须解除等待。
// 这与 main 停服同一个顺序：先取消（stopAll），跑腿 G 带着错误回来，再关 inbox、等房间退出。
// 要看结算结果的测试用 startClaimRoom + fakeSettle。
func settleUntilTestEnds(t *testing.T) func(ClaimRequest) ([]drop.Relic, error) {
	ctx := t.Context()
	return func(ClaimRequest) ([]drop.Relic, error) {
		<-ctx.Done()
		return nil, errUnconfirmedForTest
	}
}

var settledRelics = []drop.Relic{{Quality: drop.QualityGold, Part: drop.PartFlower}, {Quality: drop.QualityWhite, Part: drop.PartCirclet}, {Quality: drop.QualityBlue, Part: drop.PartSands}}
var settledWire = []protocol.RelicJson{{Quality: "gold", Part: "flower"}, {Quality: "white", Part: "circlet"}, {Quality: "blue", Part: "sands"}}

// startClaimRoom 启动一个已在领奖阶段的房间 G（不经过战斗），结算换成 f。玩家 p 用连接 p。
// run_id 与种子直接写好；开战/击杀时刻由 TestClaimRequestCarriesRunFacts 走真实战斗来测。
// setups 在 go Run() 之前修改房间。测试中途要读房间字段时，先调用 stops[room]() 让房间 G 退出。
func startClaimRoom(t *testing.T, roster, online []int, f *fakeSettle, setups ...func(*Room)) (*Room, map[int]chan protocol.ResponseJson) {
	t.Helper()
	room, sends := startFightRoomStopped(t, phaseRewarding, roster, online)
	room.settle = f.settle
	room.runID = 7001
	room.seed = testSeed
	for _, setup := range setups {
		setup(room)
	}
	go room.Run()
	var once sync.Once
	stops[room] = func() {
		once.Do(func() {
			close(room.inbox)
			select {
			case <-room.done:
			case <-time.After(2 * time.Second):
				t.Error("room did not stop")
			}
		})
	}
	t.Cleanup(stops[room])
	return room, sends
}
func claim(t *testing.T, room *Room, connID, playerID int) {
	t.Helper()
	room.inbox <- roomMsg{kind: roomMsgClaim, connID: connID, playerID: playerID}
	stepTicks(t, room, 1)
}

// nextClaimReply 读到下一条领奖相关的回复（claimed 或 error），跳过战斗留下的其他事件。
func nextClaimReply(t *testing.T, send <-chan protocol.ResponseJson, who string) protocol.ResponseJson {
	t.Helper()
	for {
		got := next(t, send, who)
		if got.Type == "claimed" || got.Type == "error" {
			return got
		}
	}
}

// recyclable 问房间 G 此刻能不能被回收（recycleCh != nil && isEmpty）。
func recyclable(t *testing.T, room *Room) bool {
	t.Helper()
	answer := make(chan bool, 1)
	room.inbox <- roomMsg{kind: roomMsgRecycleCheck, recycleReply: answer}
	select {
	case ok := <-answer:
		return ok
	case <-time.After(2 * time.Second):
		t.Fatal("room G did not answer the recycle check")
		return false
	}
}

// 走真实的开战与击杀：请求里带着这一局的 run_id、种子、开战时刻、击杀时刻和领奖时刻，全部来自房间 G。
// 开战在 fixedNow，打了 42 秒，击杀后 5 秒领奖。
func TestClaimRequestCarriesRunFacts(t *testing.T) {
	f := newFakeSettle()
	room, sends, clock := startRewardingRoomWith(t, []int{1001, 1002}, 42*time.Second, func(r *Room) {
		r.settle = f.settle
		r.newSeed = func() [16]byte { return testSeed }
	})
	clock.advance(5 * time.Second)
	claim(t, room, 1001, 1001)
	req := f.waitCall(t, "claim in rewarding")
	f.finish(t, settledRelics, nil)
	want := protocol.ResponseJson{Type: "claimed", RoomID: "room_1", PlayerID: 1001, Relics: settledWire}
	if got := nextClaimReply(t, sends[1001], "1001"); !reflect.DeepEqual(got, want) {
		t.Errorf("claim reply = %+v, want %+v", got, want)
	}

	stops[room]()
	if req.RunID == 0 || req.RunID != room.runID {
		t.Errorf("req.runID = %d, want this run's id %d", req.RunID, room.runID)
	}
	if req.RoomID != "room_1" || req.PlayerID != 1001 || req.Seed != testSeed {
		t.Errorf("req room/player/seed = %q/%d/%x, want room_1/1001/%x", req.RoomID, req.PlayerID, req.Seed, testSeed)
	}
	for _, c := range []struct {
		name      string
		got, want time.Time
	}{
		{"startedAt (entered fighting)", req.StartedAt, fixedNow},
		{"finishedAt (entered rewarding)", req.FinishedAt, fixedNow.Add(42 * time.Second)},
		{"claimedAt (room.now() at claim)", req.ClaimedAt, fixedNow.Add(47 * time.Second)},
	} {
		if !c.got.Equal(c.want) {
			t.Errorf("req.%s = %v, want %v", c.name, c.got, c.want)
		}
	}
}

// 结算在跑腿 G 里做：数据库没回来的这段时间，房间照常跑 tick、处理别人的消息。
// 结果只推给领奖者，另一个人收不到。
func TestClaimSettlesOutsideRoomG(t *testing.T) {
	f := newFakeSettle()
	room, sends := startClaimRoom(t, []int{1001, 1002}, []int{1001, 1002}, f)
	claim(t, room, 1001, 1001)
	f.waitCall(t, "1001 claims")
	// 结算还卡着：tick 照样被接收，1002 的 text 照样广播。
	stepTicks(t, room, 3)
	room.inbox <- roomMsg{kind: roomMsgText, connID: 1002, playerID: 1002, data: "while settling"}
	for _, p := range []int{1001, 1002} {
		if got := next(t, sends[p], "text during settle"); got.Type != "text" {
			t.Fatalf("player %d got %+v, want the text broadcast (room G must not wait for the database)", p, got)
		}
	}
	f.finish(t, settledRelics, nil)
	want := protocol.ResponseJson{Type: "claimed", RoomID: "room_1", PlayerID: 1001, Relics: settledWire}
	if got := next(t, sends[1001], "1001"); !reflect.DeepEqual(got, want) {
		t.Errorf("1001 got %+v, want %+v", got, want)
	}
	wantQuiet(t, sends[1002], "the claim result is private to the claimer")
}

// 失败（结果未确认）后退回"没领"：回 claim_unconfirmed，玩家再按一次就是一次新的结算，幂等键不变。
// 不管错误是不是包着 errUnconfirmedForTest，都按"未确认"处理（fail-closed：不确定就不说成功）。
func TestClaimUnconfirmedAllowsRetry(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
	}{
		{"unconfirmed", fmt.Errorf("%w: %w", errUnconfirmedForTest, context.DeadlineExceeded)},
		{"any_other_error", errors.New("driver: bad connection")},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeSettle()
			room, sends := startClaimRoom(t, []int{1001}, []int{1001}, f)
			claim(t, room, 1001, 1001)
			first := f.waitCall(t, "first claim")
			f.finish(t, nil, c.err)
			if got := next(t, sends[1001], "after a failed settle"); !reflect.DeepEqual(got, protocol.ResponseJson{Type: "error", Code: "claim_unconfirmed"}) {
				t.Fatalf("got %+v, want error claim_unconfirmed", got)
			}
			claim(t, room, 1001, 1001)
			second := f.waitCall(t, "claim again after claim_unconfirmed (must not be already_claimed or claim_pending)")
			if second.RunID != first.RunID || second.PlayerID != first.PlayerID {
				t.Errorf("retry key = (%d, %d), want the same (run_id, player_id) = (%d, %d)", second.RunID, second.PlayerID, first.RunID, first.PlayerID)
			}
			f.finish(t, settledRelics, nil)
			if got := next(t, sends[1001], "after retry"); got.Type != "claimed" || !reflect.DeepEqual(got.Relics, settledWire) {
				t.Errorf("got %+v, want claimed with %+v", got, settledWire)
			}
		})
	}
}

// 结算期间断线重连（接替）：结果推给结果到达时的当前连接，不推给发出 claim 的旧连接。
func TestClaimResultGoesToCurrentConnection(t *testing.T) {
	f := newFakeSettle()
	room, sends := startClaimRoom(t, []int{1001}, []int{1001}, f)
	claim(t, room, 1001, 1001)
	f.waitCall(t, "claim on connection 1001")
	newSend := make(chan protocol.ResponseJson, 32)
	joined := make(chan JoinResult, 1)
	room.inbox <- roomMsg{kind: roomMsgJoin, connID: 77, playerID: 1001, joined: joined, kicked: make(chan KickReason, 1), send: newSend}
	select {
	case <-joined:
	case <-time.After(2 * time.Second):
		t.Fatal("rejoin was not confirmed")
	}
	f.finish(t, settledRelics, nil)
	if got := nextClaimReply(t, newSend, "new connection 77"); got.Type != "claimed" {
		t.Errorf("new connection got %+v, want claimed", got)
	}
	for _, e := range drain(sends[1001]) {
		if e.Type == "claimed" {
			t.Errorf("old connection 1001 got %+v; it was replaced before the result arrived", e)
		}
	}
}

// 结算没回来，房间不能回收：全员离开 → finished、连接都断开，回收检查仍是 false；
// 结果到达后计数归零，才能回收。结果到达时已经没有连接，不推送，但状态照样记成已领（不看阶段）。
func TestRoomKeptUntilClaimResultArrives(t *testing.T) {
	f := newFakeSettle()
	room, _ := startClaimRoom(t, []int{1001}, []int{1001}, f, func(r *Room) { r.recycleCh = make(chan *Room, 1) })
	claim(t, room, 1001, 1001)
	f.waitCall(t, "claim")
	room.inbox <- roomMsg{kind: roomMsgLeave, connID: 1001, playerID: 1001}
	stepTicks(t, room, 1)
	room.inbox <- roomMsg{kind: roomMsgDisconnect, connID: 1001, playerID: 1001}
	if recyclable(t, room) {
		t.Fatal("room is recyclable while a claim is still settling (isEmpty must check pendingClaims)")
	}
	f.finish(t, settledRelics, nil)
	deadline := time.Now().Add(2 * time.Second)
	for !recyclable(t, room) {
		if time.Now().After(deadline) {
			t.Fatal("room never became recyclable after the result arrived (pendingClaims not decremented? result dropped by handleAction?)")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stops[room]()
	if room.pendingClaims != 0 {
		t.Errorf("pendingClaims = %d, want 0", room.pendingClaims)
	}
	if room.claimed[1001] != claimDone {
		t.Errorf("claimed[1001] = %v, want claimDone (the result counts even after finished)", room.claimed[1001])
	}
}

// 没注入结算函数的房间：领奖一律"未确认"，不发奖，也不因调用 nil 函数崩溃。
func TestNewRoomSettleFailsClosed(t *testing.T) {
	relics, err := New("room_1", Config{}).settle(ClaimRequest{RunID: 1, PlayerID: 1001})
	if !errors.Is(err, errSettleUnavailable) || relics != nil {
		t.Errorf("default settle = %v, %v; want nil relics and an error wrapping errSettleUnavailable", relics, err)
	}
}

// 结算还没回来时再按领奖：回 claim_pending，不派第二个跑腿 G；结算回来后照常 claimed。
func TestClaimWhileSettlingReturnsClaimPending(t *testing.T) {
	// 1. 准备：假结算函数 + 领奖阶段的房间（1001 在名单上、在线）
	fst := newFakeSettle()
	room, send := startClaimRoom(t, []int{1001}, []int{1001}, fst, func(r *Room) {})
	// 2. 1001 第一次领奖，等 settle 被调用（此刻不调 finish，让它卡着 = 数据库还没回来）
	claim(t, room, 1001, 1001)
	fst.waitCall(t, "claim")
	// 3. 结算没回来时，1001 再领一次
	claim(t, room, 1001, 1001)
	// 4. 断言：1001 收到的回复正好是 {Type: "error", Code: "claim_pending"}
	got := next(t, send[1001], "second claim while settling")
	if !reflect.DeepEqual(got, protocol.ResponseJson{
		Type: "error",
		Code: "claim_pending",
	}) {
		t.Fatalf("claim = %+v, want claim_pending", got)
	}
	// 5. 断言：settle 没有被再调用一次
	fst.wantNoCall(t, "second claim must not start")
	// 6. 让结算成功返回（settledRelics），断言 1001 收到 claimed，Relics 是 settledWire
	fst.finish(t, settledRelics, nil)
	got = next(t, send[1001], "claimed")
	if !reflect.DeepEqual(got, protocol.ResponseJson{
		Type:     "claimed",
		RoomID:   "room_1",
		PlayerID: 1001,
		Relics:   settledWire,
	}) {
		t.Fatalf("claim = %+v, want claimed", got)
	}
}
