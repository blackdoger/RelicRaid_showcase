package raid

import (
	"crypto/sha256"
	"encoding/binary"
	"math/rand/v2"
	"testing"
)

// 主种子：
//   - 每次进入 fighting，用 room.newSeed() 生成这一局的 16 字节主种子，存进 room.seed（New 默认用 crypto/rand）；
//   - boss.rng 不再用 run_id，改用 bossSeeds(主种子) 派生的两个 uint64 建 PCG：
//     SHA-256("relicraid/boss" ‖ 主种子)，前 8 字节、次 8 字节各按大端序转成 uint64。

var testSeed = [16]byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
var otherSeed = [16]byte{0xde, 0xad, 0xbe, 0xef, 15: 0x01}

// 写死的结果：以后谁改了派生方式（前缀、字节序、取哪几个字节），这里会失败——旧局的 boss 出招就没法重放了。
func TestBossSeedsGolden(t *testing.T) {
	s1, s2 := bossSeeds(testSeed)
	const w1, w2 = 0x2c216e6ec76a1831, 0xfc4269b0a2624064
	if s1 != w1 || s2 != w2 {
		t.Errorf("bossSeeds(testSeed) = %#x, %#x, want %#x, %#x", s1, s2, uint64(w1), uint64(w2))
	}
}

// 按约定逐字节重算一遍：前缀 "relicraid/boss" 接 16 字节种子，SHA-256 后取前 16 字节、大端。
func TestBossSeedsFollowSpec(t *testing.T) {
	for _, seed := range [][16]byte{{}, testSeed, otherSeed} {
		sum := sha256.Sum256(append([]byte("relicraid/boss"), seed[:]...))
		w1, w2 := binary.BigEndian.Uint64(sum[0:8]), binary.BigEndian.Uint64(sum[8:16])
		if s1, s2 := bossSeeds(seed); s1 != w1 || s2 != w2 {
			t.Errorf("bossSeeds(%x) = %#x, %#x, want %#x, %#x", seed, s1, s2, w1, w2)
		}
	}
}

// wantBossStream 检查 got 与"用 bossSeeds(seed) 新建的 PCG"产生同样的随机数序列。
func wantBossStream(t *testing.T, got *rand.Rand, seed [16]byte) {
	t.Helper()
	if got == nil {
		t.Fatal("boss.rng is nil after the fight started")
	}
	want := rand.New(rand.NewPCG(bossSeeds(seed)))
	for i := 0; i < 8; i++ {
		if g, w := got.Uint64(), want.Uint64(); g != w {
			t.Fatalf("boss.rng draw %d = %#x, want %#x: boss.rng must be built from bossSeeds(room.seed)", i, g, w)
		}
	}
}

// 每次开战调用一次 newSeed，种子存进 room.seed，boss 用它派生的流（与 run_id 无关）；重开再要一个新种子。
// 房间里没有玩家：pickTarget 不抽随机数，boss.rng 还停在开头。
func TestFightStartDrawsNewSeed(t *testing.T) {
	room := New("room_1", Config{})
	if room.seed != ([16]byte{}) {
		t.Fatalf("new room seed=%x, want zero before any fight", room.seed)
	}
	seeds := [][16]byte{testSeed, otherSeed}
	calls := 0
	room.newSeed = func() [16]byte {
		s := seeds[calls%len(seeds)]
		calls++
		return s
	}
	for i, want := range seeds {
		room.enterPhase(phaseFighting)
		if calls != i+1 || room.seed != want {
			t.Fatalf("fight %d: newSeed called %d times, room.seed=%x, want %d calls and seed %x", i+1, calls, room.seed, i+1, want)
		}
		wantBossStream(t, room.boss.rng, want)
	}
}

// 默认的 newSeed 每次给出不同的、非零的 16 字节（crypto/rand）。
func TestDefaultNewSeedIsRandom(t *testing.T) {
	room := New("room_1", Config{})
	if room.newSeed == nil {
		t.Fatal("New left newSeed nil")
	}
	a, b := room.newSeed(), room.newSeed()
	if a == ([16]byte{}) || a == b {
		t.Errorf("newSeed gave %x then %x, want two different random seeds", a, b)
	}
}

// 前缀不同：同一个主种子，掉落流和 boss 流不能是同一条。
// 重算第一组掉落种子（playerID、ruleVersion、index 全为 0）。
func TestDropSeedsDifferFromBoss(t *testing.T) {
	b1, b2 := bossSeeds(testSeed)
	data := append([]byte("relicraid/drop"), testSeed[:]...)
	for range 3 {
		data = binary.BigEndian.AppendUint64(data, 0)
	}
	sum := sha256.Sum256(data)
	d1, d2 := binary.BigEndian.Uint64(sum[0:8]), binary.BigEndian.Uint64(sum[8:16])
	if d1 == b1 && d2 == b2 {
		t.Errorf("dropSeeds and bossSeeds gave the same seeds %#x, %#x: prefixes must differ", d1, d2)
	}
}
