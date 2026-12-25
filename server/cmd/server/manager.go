package main

import (
	"errors"
	"fmt"
	"log"
	"relicraid/internal/match"
	"relicraid/internal/occupancy"
	"relicraid/internal/protocol"
	"relicraid/internal/raid"
)

type mgrReqKind int

// 编号 2 已保留，不复用以避免旧日志与测试混淆。
const mgrReqKindJoin mgrReqKind = 1
const mgrReqKindCreate mgrReqKind = 3
const mgrReqKindPendingEnd mgrReqKind = 4
const mgrReqKindCreateForMatch mgrReqKind = 5

// 同账号单设备登录（顶号）：连接 G 认证通过后登记，退出时注销。两者都不需要回复。
const mgrReqKindLogin mgrReqKind = 6
const mgrReqKindLogout mgrReqKind = 7

type RoomRequest struct {
	kind     mgrReqKind
	connID   int
	request  string
	reply    chan<- BindResult
	playerID int
	members  []match.Entry[raidRoom]
	// Login 时附带：这条连接专门接收"被顶号"通知的通道，容量 1，只由管理 G 发送。
	loginKick chan<- raid.KickReason
}

// buildMatchRoom 返回注入给匹配 G 的建房函数（由匹配 G 的跑腿 G 调用，可以阻塞）：向管理 G 请求按名单建房、
// 等待回复，再把 BindResult 转换成 match.Result。两者表示失败的方式不同：BindResult 看 ok、err 可以为空；
// Result 只看 Err（nil 即成功）。所以失败而没带错误时必须补上 InternalError，否则会被当成成功、交出 nil 房间。
func buildMatchRoom(requestCh chan<- RoomRequest) func(members []match.Entry[raidRoom]) match.Result[raidRoom] {
	return func(members []match.Entry[raidRoom]) match.Result[raidRoom] {
		bindResultCh := make(chan BindResult, 1)
		// 回复通道本次专用、容量 1：管理 G 发送后立刻继续，不等任何人接收。
		requestCh <- RoomRequest{
			kind:    mgrReqKindCreateForMatch,
			reply:   bindResultCh,
			members: members,
		}
		bindResult := <-bindResultCh
		var result match.Result[raidRoom]
		if !bindResult.ok {
			var err error
			err = bindResult.err
			if err == nil {
				err = InternalError
			}
			result = match.Result[raidRoom]{
				Err: err,
			}
			return result
		}
		result = match.Result[raidRoom]{
			Room: bindResult.room,
			Err:  nil,
		}
		return result
	}
}

type BindResult struct {
	connID int
	room   raidRoom
	ok     bool
	err    error
}

// managedRoom 是管理 G 房间表里装的东西：连接 G 要用的 raidRoom，加上回收要用的三个方法。
// 拆包后测试看不见 raid.Room 的字段，房间表改装接口，测试才能放进 fakeRoom。
// 注意：回收通道仍是 chan *raid.Room，回收测试只能用真房间。
type managedRoom interface {
	raidRoom
	CanRecycle() bool
	Close()
	Done() <-chan struct{}
}
type Rooms struct {
	//sync.RWMutex
	rooms          map[string]managedRoom
	usedNum        int
	allowedPlayers map[string]map[int]struct{}
	pendingJoins   map[string]map[int]struct{}
	recycleCh      chan *raid.Room
	occupied       *occupancy.Registry // 与匹配入口共享，房间持有本次申请的 Lease
	online         map[int]onlineEntry // playerID → 当前在线的那一条连接；只由管理 G 读写
	settle         raid.SettleFunc
	newRoom        func(id string, cfg raid.Config) *raid.Room //线上用raid.New，测试替换
	bossHP         int                                         //从环境变量读到的boss血量，0代表环境变量未设置
}

// onlineEntry 是某个账号当前在线的那条连接。kick 是它的顶号通知通道。
type onlineEntry struct {
	connID int
	kick   chan<- raid.KickReason
}

func NewRoomList() *Rooms {

	return &Rooms{make(map[string]managedRoom), 0, make(map[string]map[int]struct{}), make(map[string]map[int]struct{}), make(chan *raid.Room), &occupancy.Registry{}, make(map[int]onlineEntry), nil, raid.New, 0}
}

// onLogin 处理一次登录（顶号）：同一账号已有另一条连接在线，就把旧连接挤下线，在线表改记新连接。
// 只在管理 G 中调用。kick 是容量 1 的通道，只有管理 G 往里发，
// 所以"只发一次"要靠在线表来保证：挤掉一条连接之后，它就不再是表里的当前连接。
func (rooms *Rooms) onLogin(playerID, connID int, kick chan<- raid.KickReason) {
	ole, ok := rooms.online[playerID]
	rooms.online[playerID] = onlineEntry{connID, kick}
	if !ok || ole.connID == connID {
		return
	}
	ole.kick <- raid.KickLoggedInElsewhere
}

// onLogout 处理连接退出。只删除"当前登记的正是这条连接"的记录：
// 被顶号的旧连接退出得晚，它的 Logout 到达时表里已经是新连接，不能误删。
func (rooms *Rooms) onLogout(playerID, connID int) {
	if cur, ok := rooms.online[playerID]; ok && cur.connID == connID {
		delete(rooms.online, playerID)
	}
}

func RoomMonitor(requestch <-chan RoomRequest, roomlist *Rooms, done chan<- struct{}) {
	defer close(done)
	for {
		select {
		case request, ok := <-requestch:
			if !ok {
				log.Printf("RoomMonitor channel closed")
				return
			}
			if request.kind == mgrReqKindJoin { //常规连接请求
				var result BindResult
				_, okExist := roomlist.allowedPlayers[request.request][request.playerID]
				if roomlist.rooms[request.request] == nil {
					result = BindResult{connID: request.connID, room: nil, ok: false, err: ErrRoomNotFound}
				} else {
					if !okExist {
						result = BindResult{connID: request.connID, room: nil, ok: false, err: ErrRoomForbidden}
					} else {
						result = BindResult{connID: request.connID, room: roomlist.rooms[request.request], ok: true}
						if roomlist.pendingJoins[request.request] == nil {
							roomlist.pendingJoins[request.request] = make(map[int]struct{})
						}
						roomlist.pendingJoins[request.request][request.connID] = struct{}{}
					}
				}
				request.reply <- result
			}
			if request.kind == mgrReqKindCreate {
				if request.request != "CREATE BY USER" {
					result := BindResult{connID: request.connID, room: nil, ok: false}
					request.reply <- result
					continue
				}
				lease, ok := roomlist.occupied.Acquire(request.playerID)
				if !ok {
					request.reply <- BindResult{connID: request.connID, err: match.ErrAlreadyQueued}
					continue
				}
				roomId := fmt.Sprintf("room_%d", roomlist.usedNum+1)
				roomlist.allowedPlayers[roomId] = make(map[int]struct{})
				roomlist.allowedPlayers[roomId][request.playerID] = struct{}{}
				newRoom := roomlist.newRoom(roomId, raid.Config{
					Roster:    []int{request.playerID},
					Leases:    map[int]occupancy.Lease{request.playerID: lease},
					Settle:    roomlist.settle,
					RecycleCh: roomlist.recycleCh,
					BossHP:    roomlist.bossHP,
				})
				if newRoom == nil {
					lease.Release()
					delete(roomlist.allowedPlayers, roomId)
					request.reply <- BindResult{connID: request.connID, err: InternalError}
					continue
				}
				roomlist.rooms[roomId] = newRoom
				roomlist.usedNum++
				go newRoom.Run()
				result := BindResult{connID: request.connID, room: newRoom, ok: true}
				roomlist.pendingJoins[roomId] = make(map[int]struct{})
				roomlist.pendingJoins[roomId][request.connID] = struct{}{}
				request.reply <- result
			}
			// 按名单建房：每个成员都获得进房资格（重连时 join 需要），每条成员连接都登记 pending（到达前防止回收）。
			if request.kind == mgrReqKindCreateForMatch {
				var result BindResult
				// 匹配 G 已在入队前申请；这里验证归属，不重复申请。失败由 onBuilt 回滚。
				leases := make(map[int]occupancy.Lease, len(request.members))
				for _, m := range request.members {
					if roomlist.occupied.Owns(m.PlayerID, m.Lease) {
						leases[m.PlayerID] = m.Lease
					}
				}
				if len(leases) == 0 || len(leases) != len(request.members) {
					request.reply <- BindResult{connID: -1, err: ErrBadRequest}
					continue
				}
				roomId := fmt.Sprintf("room_%d", roomlist.usedNum+1)
				roomlist.allowedPlayers[roomId] = make(map[int]struct{})
				roster := make([]int, 0, len(leases))
				for player := range leases {
					roomlist.allowedPlayers[roomId][player] = struct{}{}
					roster = append(roster, player)
				}
				newRoom := roomlist.newRoom(roomId, raid.Config{
					Roster:    roster,
					Settle:    roomlist.settle,
					RecycleCh: roomlist.recycleCh,
					Leases:    leases,
					BossHP:    roomlist.bossHP,
				})
				if newRoom == nil {
					delete(roomlist.allowedPlayers, roomId)
					request.reply <- BindResult{connID: request.connID, err: InternalError}
					continue
				}
				roomlist.rooms[roomId] = newRoom
				roomlist.usedNum++
				roomlist.pendingJoins[roomId] = make(map[int]struct{})
				for _, member := range request.members {
					roomlist.pendingJoins[roomId][member.ConnID] = struct{}{}
				}
				go newRoom.Run()
				result = BindResult{room: newRoom, ok: true}
				request.reply <- result
			}
			if request.kind == mgrReqKindPendingEnd { //待接入流程结束
				delete(roomlist.pendingJoins[request.request], request.connID)
			}
			if request.kind == mgrReqKindLogin {
				roomlist.onLogin(request.playerID, request.connID, request.loginKick)
			}
			if request.kind == mgrReqKindLogout {
				roomlist.onLogout(request.playerID, request.connID)
			}
		case recycleRoom := <-roomlist.recycleCh:
			if recycleRoom == nil {
				continue
			}
			if roomlist.rooms[recycleRoom.ID()] != recycleRoom {
				continue
			}
			if len(roomlist.pendingJoins[recycleRoom.ID()]) > 0 {
				continue
			}

			if !recycleRoom.CanRecycle() {
				continue
			}
			delete(roomlist.rooms, recycleRoom.ID())
			delete(roomlist.allowedPlayers, recycleRoom.ID())
			delete(roomlist.pendingJoins, recycleRoom.ID())
			recycleRoom.Close()
			<-recycleRoom.Done()
			fmt.Println(recycleRoom.ID())

		}
	}
}

func Join(first *bool, req protocol.RequestJson, connID int, playerID int, requestch chan<- RoomRequest) (raidRoom, error) {
	if !(*first) {
		return nil, errors.New("!first")
	}
	if req.RoomID == "" && req.Type == "join" {
		return nil, ErrMissingRoomID
	}
	if req.Type != "join" && req.Type != "create" {
		return nil, ErrBadRequest
	}
	if req.Type == "create" && req.RoomID != "" {
		return nil, ErrBadRequest
	}
	if req.Type == "join" && req.RoomID != "" {
		rid := req.RoomID
		resultch := make(chan BindResult)
		bindrequest := RoomRequest{kind: mgrReqKindJoin, connID: connID, request: rid, reply: resultch, playerID: playerID}
		requestch <- bindrequest
		result, ok := <-resultch
		if !ok {
			return nil, errors.New("channel closed")
		}

		if !result.ok {
			if result.err != nil {
				return nil, result.err
			}
			return nil, InternalError
		}

		if result.room == nil {
			return nil, InternalError
		}
		*first = false
		//result.room.playerConn[playerID] = connID
		return result.room, nil
	}
	if req.Type == "create" && req.RoomID == "" {
		resultCh := make(chan BindResult)
		request := RoomRequest{kind: mgrReqKindCreate, connID: connID, request: "CREATE BY USER", reply: resultCh, playerID: playerID}
		requestch <- request
		result, ok := <-resultCh
		if !ok {
			return nil, errors.New("channel closed")
		}
		if !result.ok {
			if result.err != nil {
				return nil, result.err
			}
			return nil, InternalError
		}
		if result.room == nil {
			return nil, InternalError
		}
		*first = false
		//result.room.playerConn[playerID] = connID
		return result.room, nil
	}
	return nil, errors.New("format error")
}
