package drop

import (
	"crypto/sha256"
	"encoding/binary"
	"math/rand/v2"
	"testing"
)

// 一抽：
//   - dropSeeds(主种子, playerID, ruleVersion, index) = SHA-256("relicraid/drop" ‖ 主种子 ‖ playerID ‖ ruleVersion ‖ index)，
//     后三者各转成 uint64 写 8 字节大端；结果前 8 字节、次 8 字节各按大端转 uint64；
//   - Draw 用 dropSeeds 建 PCG，先 IntN(100) 定品质（线性扫描 白 70 / 蓝 15 / 紫 10 / 金 5，
//     即 [0,70) 白、[70,85) 蓝、[85,95) 紫、[95,100) 金），再 IntN(5) 定部位（0→生之花 … 4→理之冠）；
//   - 保底：pity >= pityThreshold-1 时品质改为金；品质的随机数照抽，所以部位不受保底影响。

// 与 cmd/server/room_seed_test.go 的两个种子取值相同；拆包后测试不能跨包共用变量，各留一份。
var testSeed = [16]byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
var otherSeed = [16]byte{0xde, 0xad, 0xbe, 0xef, 15: 0x01}

func TestDropConstants(t *testing.T) {
	if RuleVersion != 1 || RelicsPerClaim != 3 || pityThreshold != 30 {
		t.Errorf("RuleVersion=%d RelicsPerClaim=%d pityThreshold=%d, want 1, 3, 30", RuleVersion, RelicsPerClaim, pityThreshold)
	}
	qualities := map[Quality]string{QualityWhite: "white", QualityBlue: "blue", QualityPurple: "purple", QualityGold: "gold"}
	for q, want := range qualities {
		if got := qualityWireNames[q]; got != want {
			t.Errorf("qualityWireNames[%d] = %q, want %q", q, got, want)
		}
	}
	parts := map[Part]string{PartFlower: "flower", PartPlume: "plume", PartSands: "sands", PartGoblet: "goblet", PartCirclet: "circlet"}
	for p, want := range parts {
		if got := partWireNames[p]; got != want {
			t.Errorf("partWireNames[%d] = %q, want %q", p, got, want)
		}
	}
	if QualityWhite != 1 || QualityGold != 4 || PartFlower != 1 || PartCirclet != 5 {
		t.Errorf("enum values: white=%d gold=%d flower=%d circlet=%d, want 1, 4, 1, 5", QualityWhite, QualityGold, PartFlower, PartCirclet)
	}
}

// 写死的结果（已用 Python hashlib 独立核对）：改了派生方式，旧局的掉落就没法重算了。
func TestDropSeedsGolden(t *testing.T) {
	cases := []struct {
		playerID, version, index int
		w1, w2                   uint64
	}{
		{1001, 1, 0, 0xf5fef864a953caaa, 0xd756d2daaf6a99b6},
		{1002, 1, 2, 0xcedfd3806a002366, 0x88ed393cfe3ed58a},
	}
	for _, c := range cases {
		if s1, s2 := dropSeeds(testSeed, c.playerID, c.version, c.index); s1 != c.w1 || s2 != c.w2 {
			t.Errorf("dropSeeds(testSeed, %d, %d, %d) = %#x, %#x, want %#x, %#x", c.playerID, c.version, c.index, s1, s2, c.w1, c.w2)
		}
	}
}

// 按约定逐字节重算。
func TestDropSeedsFollowSpec(t *testing.T) {
	for _, seed := range [][16]byte{{}, testSeed, otherSeed} {
		for _, in := range [][3]int{{1001, 1, 0}, {1001, 1, 1}, {1002, 1, 0}, {1001, 2, 0}, {1 << 40, 7, 99}} {
			data := append([]byte("relicraid/drop"), seed[:]...)
			data = binary.BigEndian.AppendUint64(data, uint64(in[0]))
			data = binary.BigEndian.AppendUint64(data, uint64(in[1]))
			data = binary.BigEndian.AppendUint64(data, uint64(in[2]))
			sum := sha256.Sum256(data)
			w1, w2 := binary.BigEndian.Uint64(sum[0:8]), binary.BigEndian.Uint64(sum[8:16])
			if s1, s2 := dropSeeds(seed, in[0], in[1], in[2]); s1 != w1 || s2 != w2 {
				t.Errorf("dropSeeds(%x, %d, %d, %d) = %#x, %#x, want %#x, %#x", seed, in[0], in[1], in[2], s1, s2, w1, w2)
			}
		}
	}
}

// specDraw 按约定独立实现一遍，用来对照。
func specDraw(seed [16]byte, playerID, version, index, pity int) Relic {
	rng := rand.New(rand.NewPCG(dropSeeds(seed, playerID, version, index)))
	r := rng.IntN(100)
	q := QualityGold
	switch {
	case r < 70:
		q = QualityWhite
	case r < 85:
		q = QualityBlue
	case r < 95:
		q = QualityPurple
	}
	if pity >= pityThreshold-1 {
		q = QualityGold
	}
	return Relic{Quality: q, Part: Part(rng.IntN(5) + 1)}
}

// 写死的结果：以后改了抽取顺序、阈值、部位编号，这里会失败。
func TestDrawRelicGolden(t *testing.T) {
	cases := []struct {
		playerID, index, pity int
		want                  Relic
	}{
		{1001, 0, 0, Relic{Quality: QualityWhite, Part: PartSands}},
		{1001, 1, 0, Relic{Quality: QualityWhite, Part: PartGoblet}},
		{1001, 2, 0, Relic{Quality: QualityBlue, Part: PartCirclet}},
		{1001, 11, 0, Relic{Quality: QualityPurple, Part: PartPlume}},
		{1001, 29, 0, Relic{Quality: QualityGold, Part: PartCirclet}}, // 自然出金
		{1002, 0, 0, Relic{Quality: QualityWhite, Part: PartFlower}},
		{1002, 1, 0, Relic{Quality: QualityWhite, Part: PartSands}},
		{1001, 0, 29, Relic{Quality: QualityGold, Part: PartSands}}, // 保底：品质改金，部位与 pity 0 时相同
	}
	for _, c := range cases {
		if got := Draw(testSeed, c.playerID, RuleVersion, c.index, c.pity); got != c.want {
			t.Errorf("Draw(testSeed, %d, 1, %d, %d) = %+v, want %+v", c.playerID, c.index, c.pity, got, c.want)
		}
	}
}

func TestDrawRelicFollowsSpec(t *testing.T) {
	for _, seed := range [][16]byte{testSeed, otherSeed} {
		for index := 0; index < 300; index++ {
			for _, pity := range []int{0, 28, 29} {
				want := specDraw(seed, 1001, RuleVersion, index, pity)
				if got := Draw(seed, 1001, RuleVersion, index, pity); got != want {
					t.Fatalf("Draw(%x, 1001, 1, %d, %d) = %+v, want %+v", seed, index, pity, got, want)
				}
			}
		}
	}
}

// 纯函数：同样的参数调用 1000 次，结果都一样（不能用全局 rand、不能有隐藏状态）。
func TestDrawRelicDeterministic(t *testing.T) {
	first := Draw(testSeed, 1001, RuleVersion, 0, 0)
	for i := 0; i < 1000; i++ {
		if got := Draw(testSeed, 1001, RuleVersion, 0, 0); got != first {
			t.Fatalf("call %d = %+v, first call = %+v", i, got, first)
		}
	}
}

// 10 万抽（index 0..99999，不触发保底）：品质接近 70/15/10/5，部位各接近 20%。
// 种子固定，结果是确定的；容差 0.5 个百分点，阈值差 1（比如 r <= 70）就会超出。
func TestDrawRelicDistribution(t *testing.T) {
	const n = 100000
	qualityCount := map[Quality]int{}
	partCount := map[Part]int{}
	for i := 0; i < n; i++ {
		r := Draw(otherSeed, 1001, RuleVersion, i, 0)
		if r.Quality < QualityWhite || r.Quality > QualityGold || r.Part < PartFlower || r.Part > PartCirclet {
			t.Fatalf("draw %d = %+v: quality must be 1..4 and part 1..5", i, r)
		}
		qualityCount[r.Quality]++
		partCount[r.Part]++
	}
	check := func(name string, count int, want float64) {
		if got := float64(count) / n; got < want-0.005 || got > want+0.005 {
			t.Errorf("%s: %.4f of draws, want %.2f ± 0.005", name, got, want)
		}
	}
	check("white", qualityCount[QualityWhite], 0.70)
	check("blue", qualityCount[QualityBlue], 0.15)
	check("purple", qualityCount[QualityPurple], 0.10)
	check("gold", qualityCount[QualityGold], 0.05)
	for p := PartFlower; p <= PartCirclet; p++ {
		check(partWireNames[p], partCount[p], 0.20)
	}
}

// 保底边界：pity 0..28 不影响结果；29 起（这是第 30 件）必金，部位与不保底时相同。
func TestDrawRelicPity(t *testing.T) {
	for index := 0; index < 200; index++ {
		base := Draw(testSeed, 1001, RuleVersion, index, 0)
		for _, pity := range []int{1, 27, 28} {
			if got := Draw(testSeed, 1001, RuleVersion, index, pity); got != base {
				t.Fatalf("index %d pity %d = %+v, want %+v (same as pity 0: not forced yet)", index, pity, got, base)
			}
		}
		for _, pity := range []int{29, 30, 100} {
			want := Relic{Quality: QualityGold, Part: base.Part}
			if got := Draw(testSeed, 1001, RuleVersion, index, pity); got != want {
				t.Fatalf("index %d pity %d = %+v, want %+v (forced gold, part unchanged)", index, pity, got, want)
			}
		}
	}
}

// 不同的人、不同的抽、不同的规则版本，用的是不同的流：200 抽里不能全部相同。
func TestDrawRelicStreamsDiffer(t *testing.T) {
	type key struct{ playerID, version, offset int }
	variants := []key{{1002, RuleVersion, 0}, {1001, RuleVersion + 1, 0}, {1001, RuleVersion, 1}}
	for _, v := range variants {
		same := 0
		for index := 0; index < 200; index++ {
			if Draw(testSeed, 1001, RuleVersion, index, 0) == Draw(testSeed, v.playerID, v.version, index+v.offset, 0) {
				same++
			}
		}
		if same == 200 {
			t.Errorf("variant %+v gave the same 200 relics as player 1001 version 1: playerID, version and index must all feed dropSeeds", v)
		}
	}
}
