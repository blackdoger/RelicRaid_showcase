// Package protocol 协议包，包含所有与客户端交互用到的类型
package protocol

type RequestJson struct {
	Type   string  `json:"type"`
	RoomID string  `json:"room_id"`
	Data   string  `json:"data"`
	Token  string  `json:"token,omitempty"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
}
type RelicJson struct {
	Quality string `json:"quality"`
	Part    string `json:"part"`
}
type ResponseJson struct {
	Type     string          `json:"type"`
	RoomID   string          `json:"room_id,omitempty"`
	Code     string          `json:"code,omitempty"`
	State    *PlayerSnapShot `json:"state,omitempty"`
	PlayerID int             `json:"player_id,omitempty"` // 事件的发起者；服务器认证得到的身份，不是客户端自报
	Data     string          `json:"data,omitempty"`
	Phase    string          `json:"phase,omitempty"`
	// BossHP 用指针：最后一刀的 boss_hp 是 0，int 加 omitempty 会把 0 当成"没有"而省略，客户端就收不到"血量清空"。
	BossHP      *int        `json:"boss_hp,omitempty"`
	Damage      int         `json:"damage,omitempty"`
	RemainingMs int64       `json:"remaining_ms,omitempty"` // 当前阶段剩余毫秒。跨机器传剩余时长而不是截止时刻：不受两端时钟差影响
	Tick        int64       `json:"tick,omitempty"`
	Pos         *PosJson    `json:"pos,omitempty"`
	Action      string      `json:"action,omitempty"`
	Stamina     *int        `json:"stamina,omitempty"`
	HP          *int        `json:"hp,omitempty"`
	Votes       int         `json:"votes,omitempty"`
	Total       int         `json:"total,omitempty"`
	Relics      []RelicJson `json:"relics,omitempty"`
	BossMaxHP   int         `json:"boss_max_hp,omitempty"`
	Player      *PlayerJson `json:"player,omitempty"`
}

// PlayerSnapShot 是进房、重连时交给接收者的状态快照，客户端用它整体覆盖本地镜像。
// 交给连接 G 之后房间 G 不再碰它：字段只放值；Players 是 snapshot()
//
//	每次新建的切片、元素是复制出来的值，不与房间内部数据共用内存。
type PlayerSnapShot struct {
	Handled     int          `json:"handled"`
	Phase       string       `json:"phase"`
	RemainingMs int64        `json:"remaining_ms,omitempty"`
	HP          int          `json:"hp"`
	Tick        int64        `json:"tick"`
	Players     []PlayerJson `json:"players"`
	Boss        *BossJson    `json:"boss,omitempty"`
	Votes       int          `json:"votes"`
	Total       int          `json:"total"`
	Voted       bool         `json:"voted"`
	Claim       string       `json:"claim"`
}

// PosJson 原本的变量“Vector2”被认为是游戏逻辑层的变量，我们现在需要一个交互层的变量，两者之间通过转换函数
type PosJson struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// PlayerJson 是一个玩家的线上状态：快照 players 的一项，也是 player_join 的 player
type PlayerJson struct {
	PlayerID int     `json:"player_id"`
	Pos      PosJson `json:"pos"`
	Facing   PosJson `json:"facing"`
	HP       int     `json:"hp"`
	Stamina  int     `json:"stamina"`
}

// BossJson 在处于fighting阶段时重连，发送带上BossJson字段
type BossJson struct {
	Pos         PosJson `json:"pos"`
	Facing      PosJson `json:"facing"`
	Target      int     `json:"target"`
	Weak        bool    `json:"weak"`
	Strike      string  `json:"strike,omitempty"`
	StrikeFrame int     `json:"strike_frame"`
	HP          int     `json:"hp"`
	MaxHP       int     `json:"max_hp"`
}
