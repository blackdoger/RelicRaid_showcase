// Package match 是匹配 G：排队、按玩家去重、两两配对，记住谁正被占用（排队中、建房中、在房里）。
// 建房由注入的 build 完成（跑腿 G 调用，匹配 G 自己从不等待建房），结果转发给两名成员。
// match 从不调用房间的方法，只转发：房间类型是类型参数 R，由组装方（main）决定。
package match

import (
	"container/list"
	"errors"
	"log"
	"relicraid/internal/occupancy"
)

// ErrAlreadyQueued：该玩家已被占用（排队中、建房中或有保留席位），本次排队被拒绝。
var ErrAlreadyQueued = errors.New("already queued")

// ErrMatchCancelled：取消成功（排队者还在队里时被删掉）。取消晚了一步（已配对）时收到的是建房结果。
var ErrMatchCancelled = errors.New("match cancelled")

// errInconsistent：occupied 与队列对不上（不应发生）。不导出，连接 G 映射为 internal_error。
var errInconsistent = errors.New("match queue inconsistent")

// Entry 是一次排队申请。按 PlayerID 去重，ConnID 用于识别是哪一条连接在排队。
// 每次申请的 Reply 恰好收到一个 Result：被拒绝、取消成功，或建房结果。
type Entry[R any] struct {
	Lease    occupancy.Lease // 由匹配 G 填写，建房成功后交给房间
	PlayerID int
	ConnID   int
	Reply    chan<- Result[R] // 匹配结果交给这条连接 G；必须容量 1，匹配 G 只发不等
}

// Result 是一次排队申请的结果。Err == nil 即成功，Room 是匹配房间；失败时 Room 为零值。
type Result[R any] struct {
	Room R
	Err  error
}

// matchReqKind 是发给匹配 G 的请求种类，与 roomMsgKind、mgrReqKind 互不可赋值。
type matchReqKind int

const matchReqEnqueue matchReqKind = 1
const matchReqCancel matchReqKind = 2

// matchRequest 由连接 G 发给匹配 G。
type matchRequest[R any] struct {
	kind  matchReqKind
	entry Entry[R] // cancel 只用 PlayerID 与 ConnID
}

// matchBuilt 是跑腿 G 交回匹配 G 的一次建房结果；members 原样带回，匹配 G 据此转发或释放。
type matchBuilt[R any] struct {
	members []Entry[R]
	result  Result[R]
}

// matchQueue 只由匹配 G 访问：链表保持先来后到，byPlayer 支持按玩家 O(1) 找到并删除节点。
type matchQueue[R any] struct {
	order    *list.List
	byPlayer map[int]*list.Element // playerID → order 中的节点，节点的 Value 是 Entry
}

func newMatchQueue[R any]() *matchQueue[R] {
	return &matchQueue[R]{order: list.New(), byPlayer: make(map[int]*list.Element)}
}

// add 把排队者放到队尾。同一玩家已在队中时拒绝，返回 false。
func (q *matchQueue[R]) add(entry Entry[R]) bool {
	if _, queued := q.byPlayer[entry.PlayerID]; queued {
		return false
	}
	q.byPlayer[entry.PlayerID] = q.order.PushBack(entry)
	return true
}

func (q *matchQueue[R]) len() int {
	return q.order.Len()
}

// cancel 只在该玩家在队中、且排队的正是 connID 这条连接时删除，返回是否删除。
// 旧连接的迟到取消不能删掉同一玩家新连接的排队记录。
func (q *matchQueue[R]) cancel(playerID, connID int) (Entry[R], bool) {
	e, queued := q.byPlayer[playerID]
	if !queued {
		return Entry[R]{}, false
	}
	if e.Value.(Entry[R]).ConnID != connID {
		return Entry[R]{}, false
	}
	record := e.Value.(Entry[R])
	delete(q.byPlayer, playerID)
	q.order.Remove(e)
	return record, true
}

// popPair 按先来后到取出队头两人；不足两人时不改动队列，返回 ok=false。
func (q *matchQueue[R]) popPair() (first, second Entry[R], ok bool) {
	if q.order.Len() <= 1 {
		return Entry[R]{}, Entry[R]{}, false
	}
	first = q.order.Front().Value.(Entry[R])
	q.order.Remove(q.order.Front())
	second = q.order.Front().Value.(Entry[R])
	q.order.Remove(q.order.Front())
	delete(q.byPlayer, first.PlayerID)
	delete(q.byPlayer, second.PlayerID)
	return first, second, true
}

// Matcher 是匹配 G。用法：New → go Run()；连接 G 调用 Enqueue / Cancel；停服时 main 在所有连接 G 退出后
// 调用 Close，再等 Done。队列与跑腿计数只在 Run 所在的 G 中修改；其余字段 New 之后不再改动，可被任何 G 读取。
type Matcher[R any] struct {
	queue    *matchQueue[R]
	occupied *occupancy.Registry
	spawn    func(members []Entry[R])           // 凑够一对时调用；默认 goBuild，测试中替换
	count    int                                // 已出发、尚未交回结果的跑腿 G 数量；只在匹配 G 内增减，停服时等它归零
	requests chan matchRequest[R]               // 连接 G → 匹配 G；Close 关闭
	build    func(members []Entry[R]) Result[R] // 阻塞建房，由 main 注入，只在跑腿 G 里调用
	built    chan matchBuilt[R]                 // 跑腿 G → 匹配 G
	done     chan struct{}                      // Run 退出时关闭
}

// New 和 create 入口必须共用同一张占用表。
func New[R any](build func(members []Entry[R]) Result[R], occupied *occupancy.Registry) *Matcher[R] {
	m := &Matcher[R]{
		queue:    newMatchQueue[R](),
		occupied: occupied,
		requests: make(chan matchRequest[R]),
		build:    build,
		built:    make(chan matchBuilt[R]),
		done:     make(chan struct{}),
	}
	m.spawn = m.goBuild
	return m
}

// goBuild 是 spawn 的默认实现：派一个跑腿 G 调用 build（阻塞建房），把结果连同 members 交回匹配 G。
// count 在匹配 G 里加，不能挪进跑腿 G。
func (m *Matcher[R]) goBuild(members []Entry[R]) {
	m.count++
	go func() {
		result := m.build(members)
		m.built <- matchBuilt[R]{
			members: members,
			result:  result,
		}
	}()
}

// Enqueue 由连接 G 调用：申请排队，结果稍后从 e.Reply 收到（恰好一个）。
func (m *Matcher[R]) Enqueue(e Entry[R]) {
	m.requests <- matchRequest[R]{kind: matchReqEnqueue, entry: e}
}

// Cancel 由连接 G 调用：放弃这条连接的排队。不返回结果，结果仍从当初 Enqueue 的 Reply 收到。
// 旧连接的迟到取消（connID 不是正在排队的那条）不会删掉同一玩家新连接的排队。
func (m *Matcher[R]) Cancel(playerID, connID int) {
	m.requests <- matchRequest[R]{kind: matchReqCancel, entry: Entry[R]{PlayerID: playerID, ConnID: connID}}
}

// Close 关闭请求通道。main 必须在所有连接 G 退出之后调用（之后再 Enqueue/Cancel 会 panic）。
func (m *Matcher[R]) Close() {
	close(m.requests)
}

// Done 在 Run 退出后关闭：请求通道已关闭，且外面的跑腿 G 全部交回了结果。
// main 必须等它关闭之后才能关闭管理 G 的请求通道，否则跑腿 G 向已关闭通道发送会 panic。
func (m *Matcher[R]) Done() <-chan struct{} {
	return m.done
}

// onEnqueue 处理一次排队请求。
func (m *Matcher[R]) onEnqueue(entry Entry[R]) {
	lease, ok := m.occupied.Acquire(entry.PlayerID)
	if !ok {
		result := Result[R]{Err: ErrAlreadyQueued}
		entry.Reply <- result
		return
	}
	entry.Lease = lease
	okAdd := m.queue.add(entry)
	if !okAdd {
		lease.Release()
		log.Printf("exist inconsistent")
		result := Result[R]{Err: errInconsistent}
		entry.Reply <- result
		return
	}
	first, second, okPop := m.queue.popPair()
	if okPop {
		m.spawn([]Entry[R]{first, second})
	}
}

// onCancel 处理取消排队（主动取消、排队超时、连接断开都走这里）。只有真的从队列中删掉
// （排队的正是这条连接）才释放占用；已被配对、正在建房的玩家取消晚了一步，占用保留。
func (m *Matcher[R]) onCancel(playerID int, connID int) {

	if entry, ok := m.queue.cancel(playerID, connID); ok {
		entry.Lease.Release()
		entry.Reply <- Result[R]{Err: ErrMatchCancelled}
	}
}

// onBuilt 处理跑腿 G 交回的建房结果：结果发给每个成员；建房失败时成员不在任何阶段，释放占用。
func (m *Matcher[R]) onBuilt(built matchBuilt[R]) {
	if built.result.Err != nil {
		for _, mem := range built.members {
			mem.Lease.Release()
		}
	}
	for _, mem := range built.members {
		mem.Reply <- built.result
	}
}

// Run 在停服时等已发出的建房请求全部返回。
// 停服：Close 之后，Run 等仍在外面的跑腿 G 全部交回结果才关闭 done（见 Done）。
// requests 用局部变量：关闭后置 nil 只改局部，m.requests 字段从不改动——连接 G 的 Enqueue/Cancel 会并发读这个字段。
func (m *Matcher[R]) Run() {
	defer close(m.done)
	built := m.built
	requests := m.requests
	for {
		select {
		case req, ok := <-requests:
			if !ok {
				requests = nil
			}
			if req.kind == matchReqEnqueue {
				//这一步是排队，如果满了就拿出来给管理G发建房请求
				m.onEnqueue(req.entry)
			}
			if req.kind == matchReqCancel {
				m.onCancel(req.entry.PlayerID, req.entry.ConnID)
			}
		case bu := <-built:
			//建房结果，无论成功与否，必须经过匹配G。原因是要更新occupied和匹配队列的状态
			m.count--
			m.onBuilt(bu)
		}
		if m.count == 0 && requests == nil {
			return
		}
	}
}
