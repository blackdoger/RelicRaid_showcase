// Package drop 是圣遗物掉落规则：由（主种子, playerID, 规则版本, 第几件, 保底计数）确定地算出一件圣遗物，
// 房间与结算共用。同样的输入永远得到同样的结果，所以结算可以重试、旧局可以重放。
package drop

import (
	"crypto/sha256"
	"encoding/binary"
	"math/rand/v2"
)

type Quality int
type Part int

const QualityWhite Quality = 1
const QualityBlue Quality = 2
const QualityPurple Quality = 3
const QualityGold Quality = 4
const PartFlower Part = 1
const PartPlume Part = 2
const PartSands Part = 3
const PartGoblet Part = 4
const PartCirclet Part = 5

// Relic 是一件圣遗物：品质 + 部位。
type Relic struct {
	Quality Quality
	Part    Part
}
type qualityWeight struct {
	quality Quality
	weight  int
}

var qualityWireNames = map[Quality]string{
	QualityWhite:  "white",
	QualityBlue:   "blue",
	QualityPurple: "purple",
	QualityGold:   "gold",
}
var partWireNames = map[Part]string{
	PartFlower:  "flower",
	PartPlume:   "plume",
	PartSands:   "sands",
	PartGoblet:  "goblet",
	PartCirclet: "circlet",
}

const RuleVersion = 1
const RelicsPerClaim = 3
const pityThreshold = 30

var qualityWeights = []qualityWeight{
	{QualityWhite, 70},
	{QualityBlue, 15},
	{QualityPurple, 10},
	{QualityGold, 5},
}

func dropSeeds(seed [16]byte, playerID, ruleVersion, index int) (uint64, uint64) {
	data := append([]byte("relicraid/drop"), seed[:]...)
	data = binary.BigEndian.AppendUint64(data, uint64(playerID))
	data = binary.BigEndian.AppendUint64(data, uint64(ruleVersion))
	data = binary.BigEndian.AppendUint64(data, uint64(index))
	hash := sha256.Sum256(data)
	up8 := binary.BigEndian.Uint64(hash[0:8])
	next8 := binary.BigEndian.Uint64(hash[8:16])
	return up8, next8
}
func Draw(seed [16]byte, playerID, ruleVersion, index, pity int) Relic {
	//根据以上因素创建一个随机流
	rng := rand.New(rand.NewPCG(dropSeeds(seed, playerID, ruleVersion, index)))
	r := rng.IntN(100)
	nowWeight := 0
	relic := Relic{}
	for _, w := range qualityWeights {
		nowWeight += w.weight
		if nowWeight > r {
			relic.Quality = w.quality
			break
		}
	}
	if pity >= pityThreshold-1 {
		//本次必定出金
		relic.Quality = QualityGold
	}
	p := rng.IntN(5)
	relic.Part = Part(p + 1)
	return relic
}

// QualityName 返回品质的线上名字（"white"…"gold"），数据库里存的也是它；未知品质返回空字符串。
func QualityName(q Quality) string {
	return qualityWireNames[q]
}

// ParseQuality 是 QualityName 的反查；不认识的字符串返回 false。
func ParseQuality(q string) (Quality, bool) {
	for quality, wireName := range qualityWireNames {
		if wireName == q {
			return quality, true
		}
	}
	return 0, false
}

// PartName 返回部位的线上名字（"flower"…"circlet"），数据库里存的也是它；未知部位返回空字符串。
func PartName(p Part) string {
	return partWireNames[p]
}

// ParsePart 是 PartName 的反查；不认识的字符串返回 false。
func ParsePart(p string) (Part, bool) {
	for part, wireName := range partWireNames {
		if wireName == p {
			return part, true
		}
	}
	return 0, false
}
