using System.Collections.Generic;
using Newtonsoft.Json;

namespace RelicRaid.Net
{
    // 线上格式，逐字段对照服务器 internal/protocol（RequestJson / ResponseJson / PlayerSnapShot）。
    // 服务器那边带 omitempty 的字段，没发时这里是 null：数值字段用 int? / long?，
    // 才能区分"没发"和"发了 0"（例如 remaining_ms 没发 = 这个阶段不限时，boss_hp 发了 0 = boss 死了）。

    public sealed class PosJson
    {
        [JsonProperty("x")] public float X;
        [JsonProperty("y")] public float Y;
    }

    public sealed class RelicJson
    {
        [JsonProperty("quality")] public string Quality; // white / blue / purple / gold
        [JsonProperty("part")] public string Part;       // flower / plume / sands / goblet / circlet
    }

    // 一个玩家的状态：快照 players 的一项，也是 player_join 的 player。
    public sealed class PlayerJson
    {
        [JsonProperty("player_id")] public int PlayerId;
        [JsonProperty("pos")] public PosJson Pos;
        [JsonProperty("facing")] public PosJson Facing;
        [JsonProperty("hp")] public int Hp;           // 0 = 已死亡
        [JsonProperty("stamina")] public int Stamina;
    }

    // joined 里的快照：阶段、boss、自己的 hp，以及房内每个人。
    // 快照里的 boss，只在 fighting 出现。
    public sealed class BossJson
    {
        [JsonProperty("pos")] public PosJson Pos;
        [JsonProperty("facing")] public PosJson Facing;
        [JsonProperty("target")] public int Target;
        [JsonProperty("weak")] public bool Weak;
        [JsonProperty("strike")] public string Strike;          // null = 不在出招中
        [JsonProperty("strike_frame")] public int StrikeFrame;  // 这一刀已进行的帧数：快照 tick − strike_frame = 这一刀 boss_strike 的 tick
        [JsonProperty("hp")] public int Hp;
        [JsonProperty("max_hp")] public int MaxHp;              // 开发模式 RELICRAID_BOSS_HP 会改它
    }

    public sealed class Snapshot
    {
        [JsonProperty("handled")] public int Handled;
        [JsonProperty("phase")] public string Phase;
        [JsonProperty("remaining_ms")] public long? RemainingMs; // null = 当前阶段不限时
        [JsonProperty("hp")] public int Hp;                     // 总是发，0 = 已死亡（观战）
        [JsonProperty("tick")] public long Tick;                // 快照所在的 tick
        [JsonProperty("players")] public List<PlayerJson> Players; // 房内每个人（含自己、含断线保留中的人），按 player_id 升序
        // Boss 血量位于快照的 boss 对象中。
        [JsonProperty("boss")] public BossJson Boss;            // 只在 fighting 有
        [JsonProperty("votes")] public int Votes;               // votes / total / voted 只在 wiped 有值
        [JsonProperty("total")] public int Total;
        [JsonProperty("voted")] public bool Voted;
        [JsonProperty("claim")] public string Claim;            // none / pending / done，自己的领奖状态
    }

    // 服务器发来的任何一条消息。和服务器一样只有一个结构体，按 Type 看哪些字段有意义。
    public sealed class ServerMsg
    {
        [JsonProperty("type")] public string Type;
        [JsonProperty("room_id")] public string RoomId;
        [JsonProperty("code")] public string Code; // type=error 时的错误码
        [JsonProperty("state")] public Snapshot State; // 只有 joined 带
        [JsonProperty("player_id")] public int? PlayerId;
        [JsonProperty("data")] public string Data;
        [JsonProperty("phase")] public string Phase;
        [JsonProperty("boss_hp")] public int? BossHp;
        [JsonProperty("damage")] public int? Damage;
        [JsonProperty("remaining_ms")] public long? RemainingMs;
        [JsonProperty("tick")] public long? Tick;
        [JsonProperty("pos")] public PosJson Pos;
        [JsonProperty("action")] public string Action;
        [JsonProperty("stamina")] public int? Stamina;
        [JsonProperty("hp")] public int? Hp;
        [JsonProperty("votes")] public int? Votes;
        [JsonProperty("total")] public int? Total;
        [JsonProperty("relics")] public List<RelicJson> Relics;
        [JsonProperty("boss_max_hp")] public int? BossMaxHp; // 只有 phase=fighting 带
        [JsonProperty("player")] public PlayerJson Player;   // 只有 player_join 带
    }

    // 客户端发出的消息。null 字段不序列化（NetClient 里 NullValueHandling.Ignore），
    // 所以 X/Y 只在 move 里出现；move 的 0 是 0 不是 null，松开按键时照样发出 x=0,y=0。
    public sealed class ClientMsg
    {
        [JsonProperty("type")] public string Type;
        [JsonProperty("room_id")] public string RoomId;
        [JsonProperty("data")] public string Data;
        [JsonProperty("x")] public float? X;
        [JsonProperty("y")] public float? Y;

        // 首条消息（身份已在握手时验证），三选一。
        public static ClientMsg Create() => new ClientMsg { Type = "create" };
        public static ClientMsg Join(string roomId) => new ClientMsg { Type = "join", RoomId = roomId };
        public static ClientMsg Match() => new ClientMsg { Type = "match" };

        // 正文。没有参数的动作（enter_boss / attack / roll / claim / leave / retry / cancel_match）用 Of。
        public static ClientMsg Move(float x, float y) => new ClientMsg { Type = "move", X = x, Y = y };
        public static ClientMsg Text(string data) => new ClientMsg { Type = "text", Data = data };
        public static ClientMsg Of(string type) => new ClientMsg { Type = type };
    }
}
