package raid

import (
	"maps"
	"math"
	"relicraid/internal/protocol"
	"slices"
)

const arenaSize = 40.0
const moveSpeed = 2.0

var bossSpawnPos = vector2{20, 20}
var playerSpawns = [roomCapacity]vector2{{10, 10}, {10, 30}}

const playerAttackRange = 2.0
const playerAttackHalfAngle = math.Pi / 3

type vector2 struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

func (room *Room) tickMovement() {
	if room.phase != phaseFinished {
		//以下为移动相关逻辑
		idsp := slices.Sorted(maps.Keys(room.players))
		for _, id := range idsp {
			player := room.players[id]
			oldPos := player.pos
			md := player.moveDir
			if (md.X == 0 && md.Y == 0) || player.action != 0 {
				continue
			}
			leVector := math.Hypot(md.X, md.Y)
			md.X = md.X / leVector
			md.Y = md.Y / leVector
			player.pos.X = max(0, min(arenaSize, player.pos.X+md.X*(moveSpeed/ticksPerSecond)))
			player.pos.Y = max(0, min(arenaSize, player.pos.Y+md.Y*(moveSpeed/ticksPerSecond)))
			player.facing = md
			p := switchVectorToPosJson(player.pos)
			resp := protocol.ResponseJson{
				Type:     "pos",
				PlayerID: id,
				Tick:     room.tick,
				Pos:      &p,
			}
			if oldPos == player.pos {
				continue
			}
			for connID, _ := range room.connSend {
				room.pushTo(connID, resp)
			}
		}
	}
}
func inCircle(center vector2, radius float64, target vector2) bool {
	distance := math.Hypot(center.X-target.X, center.Y-target.Y)
	if distance > radius {
		return false
	}
	return true
}
func inFan(at, facing vector2, radius, halfAngle float64, target vector2) bool {
	if !inCircle(at, radius, target) {
		return false
	}
	if d := math.Hypot(at.X-target.X, at.Y-target.Y); d == 0 {
		return true
	}
	vct := vector2{target.X - at.X, target.Y - at.Y}
	mulp := vct.X*facing.X + vct.Y*facing.Y
	muldis := math.Hypot(vct.X, vct.Y) * math.Hypot(facing.X, facing.Y)
	cos := mulp / muldis
	if cos >= math.Cos(halfAngle)-1e-9 {
		return true
	}
	return false
}
func switchVectorToPosJson(v vector2) protocol.PosJson {
	pos := protocol.PosJson{
		X: v.X,
		Y: v.Y,
	}
	return pos
}
