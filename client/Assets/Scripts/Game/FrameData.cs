using UnityEngine;

namespace RelicRaid.Game
{
    // 客户端复制的一份帧数表。不是秘密：服务器只发 boss_strike 的刀名，
    // 前摇多长、什么时候该滚，客户端按这张表自己算。改服务器数值时这里要一起改。
    //
    // 帧号规则：出招 / 出手的 tick 是第 0 帧，第 1..startup 帧前摇，第 startup+1 帧起判定。
    public static class FrameData
    {
        public const int StrikeActive = 5; // boss 每刀判定 5 帧（room_boss.go:41–44）

        // boss 各刀的前摇帧数（room_boss.go:41–44）。
        public static int StrikeStartup(string kind)
        {
            switch (kind)
            {
                case "fast": return 12;
                case "normal": return 20;
                case "slow": return 40;
                case "read": return 2;
                default: return 20;
            }
        }

        // 玩家动作（room_combat.go actionSpecs）。攻击 8/3/12 不可取消；翻滚 4/12/4，最后 4 帧有方向输入就提前结束；硬直 21。
        public const int AttackStartup = 8;
        public const int AttackActive = 3;
        public const float AttackRange = 2f;      // room_move.go:16
        public const float AttackHalfAngle = 60f; // room_move.go:17（π/3）
        // 翻滚 4/12/4：前摇 4 帧，第 5–16 帧无敌并位移（room_combat.go isInvincible）。
        public const int RollStartup = 4;
        public const int RollActive = 12;
        public const int RollCancelable = 4;
        public const float RollDistance = 3f;     // room_combat.go:14

        // 耐力（room_combat.go:11–13）。动作在第 total 帧结束，服务器在结束后第 13 个 tick 开始恢复（tick − 结束 tick > 12）。
        public const int StaminaMax = 100;
        public const int StaminaRegenDelay = 12;
        public const int PlayerMaxHp = 100;       // room_boss.go:28

        // 一个从 actionTick 开始的动作，耐力从哪个 tick 起开始恢复。
        // 翻滚在取消窗口里提前结束时服务器会早几 tick 开始恢复，客户端不知道，最多少算 4 点，下一条 action 覆盖。
        public static long StaminaRegenFrom(string action, long actionTick) =>
            actionTick + ActionTotal(action) + StaminaRegenDelay + 1;

        // 动作总帧数：第 1..total 帧服务器不让走（room_move.go:32 action != 0），第 total 帧结束。
        public static int ActionTotal(string action)
        {
            switch (action)
            {
                case "attack": return 8 + 3 + 12;
                case "roll": return 4 + 12 + 4;
                case "stagger": return 21;
                default: return 0;
            }
        }

        // frame = 现在的 tick − 动作开始的 tick（带小数）。还在动作里吗。
        // 翻滚最后 4 帧（取消窗口）里有方向输入，服务器当场结束动作（room_combat.go tickActions）；
        // 只有自己知道方向输入，队友传 moving=false。
        public static bool InAction(string action, float frame, bool moving)
        {
            if (action == null || frame > ActionTotal(action))
            {
                return false;
            }
            if (action == "roll" && moving && frame > ActionTotal(action) - RollCancelable)
            {
                return false;
            }
            return true;
        }

        public static bool Invincible(string action, float frame) =>
            action == "roll" && frame > RollStartup && frame <= RollStartup + RollActive;

        // 攻击判定的 3 帧。服务器只在第 startup+1 帧检查一次扇形（room_combat.go:193），画 3 帧是为了看得见。
        public static bool AttackHitting(string action, float frame) =>
            action == "attack" && frame > AttackStartup && frame <= AttackStartup + AttackActive;

        // 翻滚已完成的比例 0..1：服务器第 5–16 帧每帧推 1/12，这里在帧之间线性补齐。
        public static float RollProgress(float frame) => Mathf.Clamp01((frame - RollStartup) / RollActive);

        // 最晚在哪个 tick 之前把翻滚送到服务器，才能用无敌帧盖住这一刀的第一个判定帧。
        // 在 tick R 结算的翻滚，第 R+5 tick 开始无敌；这一刀第 S+startup+1 tick 开始判定。
        // R+5 ≤ S+startup+1 → R ≤ S+startup−4。读指令刀（前摇 2）算出来早于出招本身：必中，进度条一出现就是满的。
        public static long LatestRollTick(long strikeTick, string kind) => strikeTick + StrikeStartup(kind) - RollStartup;
    }
}
