package raid

import (
	"sync"
	"time"
)

// run_id 用雪花 ID：一个 int64，从高到低是 41 位毫秒时间戳、10 位机器号、12 位同毫秒序号。
// 一局一个（每次进入 fighting 生成），结算以 (run_id, player_id) 作幂等键；room_id 重启后会复用，不能代替。

// runIDEpoch 是时间戳的起点。41 位毫秒约 69 年，可用到 2095 年前后。
var runIDEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const runIDSeqBits = 12
const runIDMachineBits = 10
const runIDMaxSeq = 1<<runIDSeqBits - 1 // 同一毫秒内最多 4096 个 ID

// runIDGen 生成 run_id，可被多个房间 G 并发调用：状态只有两个整数、临界区几十纳秒，用锁而不是单独的 G，
// 免得房间 G 为一个号码去等别的 G（房间 → 别人的方向必须永不阻塞）。
//
// 时间戳用"单调锚定"：创建时读一次墙上时间作锚点（baseMs），之后的时间 = 锚点 + 单调时钟经过的时间。
// 进程运行期间时间戳只会往前走，不受 NTP 校时、手动改时间影响；重启时重新对表，起点比上次晚。
// 已知漏洞：重启时系统时间恰好被往回调过，新进程的起点可能早于旧进程用过的时间，这时可能重复。
type runIDGen struct {
	mu      sync.Mutex
	machine int64
	baseMs  int64                // 锚点：创建时的墙上时间，换算成从 runIDEpoch 起的毫秒数
	elapsed func() time.Duration // 从锚点起经过的时间（单调时钟）；测试可替换
	lastMs  int64                // 上一次生成用的毫秒数；-1 表示还没生成过
	seq     int64                // lastMs 这一毫秒里已经用到的序号
}

func newRunIDGen(machine int64) *runIDGen {
	anchor := time.Now()
	return &runIDGen{
		machine: machine,
		baseMs:  anchor.UnixMilli() - runIDEpoch.UnixMilli(),
		elapsed: func() time.Duration { return time.Since(anchor) },
		lastMs:  -1,
	}
}

// nowMs 是当前时间戳（毫秒）。只能在持有 g.mu 时调用：读时间与"和上次比较、记下这次"必须在同一把锁里，
// 否则两个 G 可能先后读到时间、却按相反的顺序拿到锁。
func (g *runIDGen) nowMs() int64 {
	return g.baseMs + g.elapsed().Milliseconds()
}

func composeRunID(ms, machine, seq int64) int64 {
	return ms<<(runIDMachineBits+runIDSeqBits) | machine<<runIDSeqBits | seq
}

// Next 生成一个新的 run_id。
func (g *runIDGen) Next() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	secondCnt := g.nowMs()
	if secondCnt == g.lastMs { //毫秒和上一个一样
		g.seq++
		if g.seq > runIDMaxSeq {
			for {
				secondCnt = g.nowMs()
				if secondCnt > g.lastMs {
					g.seq = 0
					break
				}
			}
		}
	} else {
		g.seq = 0
	}
	g.lastMs = secondCnt
	return composeRunID(secondCnt, g.machine, g.seq)
}

// runIDs 是全服唯一的生成器。目前只有一台机器，机器号固定为 0；以后多机部署时每台必须配不同的号。
var runIDs = newRunIDGen(0)
