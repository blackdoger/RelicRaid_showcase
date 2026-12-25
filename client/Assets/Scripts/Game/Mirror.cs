using System.Collections.Generic;
using RelicRaid.Net;
using UnityEngine;

namespace RelicRaid.Game
{
    // 本地镜像：客户端已被服务器告知的事实。
    // 每个字段都要能指出由哪条下行消息更新；只由 Session 在主线程里写，View 只读。
    // 这一步只放"能看到自己和队友站在哪"需要的字段，其余按后续步骤加。
    public sealed class Mirror
    {
        public string RoomId;   // joined.room_id
        public int MyPlayerId;  // joined.player_id
        public string Phase;    // joined.state.phase、phase.phase
        public long LastTick;   // 所有带 tick 的消息里最大的那个

        // 本地时钟（Time.unscaledTime）上的时刻，只用于显示，到点与否由服务器判定。
        // PhaseSince：收到这条 phase 事件的时刻；joined 进来的是负无穷（不是刚切换的，不播 FAIL / BOSS DEFEATED）。
        // PhaseEndsAt：当前阶段的截止时刻，由 phase / joined 的 remaining_ms 换算，null = 不限时；
        //   wiped 全员同意那条 retry_vote 带 remaining_ms（3 秒后重开），也覆盖到这里（服务器同样改的是 room.deadline）。
        public float PhaseSince = float.NegativeInfinity;
        public float? PhaseEndsAt;

        // wiped 投票（retry_vote）：Votes / VoteTotal 是服务器发的绝对值，Voted = retry_vote.player_id 是自己。
        // 进入 wiped 时清零；重连时从快照恢复投票状态。
        public int Votes;
        public int VoteTotal;
        public bool Voted;

        // 领奖（rewarding）：claimed 带的 3 件圣遗物（只发给领奖者本人），null = 还没收到；
        // ClaimNote = 最近一条领奖相关的错误码（claim_pending / already_claimed / claim_unconfirmed）。换阶段时都清空。
        public List<RelicJson> Relics;
        public string ClaimNote;

        // 房内每个人，含自己。joined 快照整体重建，player_join 加人，player_leave 删人。
        public readonly Dictionary<int, PlayerMirror> Players = new Dictionary<int, PlayerMirror>();

        // 只在 fighting 阶段存在（phase=fighting 时新建，进入其他阶段时置 null）。
        public BossMirror Boss;
    }

    public sealed class BossMirror
    {
        public int Hp;      // attack_result.boss_hp、joined.state.boss_hp
        public int MaxHp;   // phase=fighting 的 boss_max_hp、joined.state.boss_max_hp
        public Vector2 Pos; // boss_pos；开战时在出生点 (20, 20)（服务器 room_move.go:13，协议不发）
        public readonly List<PosSample> History = new List<PosSample>(); // 插值用，同 PlayerMirror.History
        public bool Weak;   // boss_weak 设真，boss_recover 清
        // 当前这一刀（boss_strike）：刀名、出招的 tick、锁定的目标。null = 还没出过刀或被虚弱打断。
        // 这一刀什么时候结束不发，客户端按 FrameData 自己算。
        public string Strike;
        public long StrikeTick;
        public int Target;
    }

    public sealed class PlayerMirror
    {
        public int Id;
        // 服务器坐标：场地 40×40，x 向右、y 向前。View 画的时候换成 Unity 的 (x, 0, y)。
        public Vector2 Pos;
        public Vector2 Facing;
        public int Hp;      // 快照、player_join、player_hit（绝对值）、player_dead（0）、player_revive

        // 耐力：消耗只认服务器（action.stamina 是扣完之后的绝对值），恢复由客户端按服务器的规则自己算，服务器不每 tick 下发。
        // 本地先扣的问题：动作被拒绝或预输入被丢弃时服务器什么都不发，扣掉的就一直错下去。
        // Stamina = 服务器最近一次告诉我们的值（快照、player_join、action）；StaminaRegenFrom = 从哪个 tick 起每 tick +1。
        public int Stamina;
        public long StaminaRegenFrom;
        // 服务器规则（room_combat.go tickStamina）：没有动作、且距动作结束超过 12 tick，每 tick +1，上限 100。
        public int StaminaAt(float tick) =>
            Mathf.Min(FrameData.StaminaMax, Stamina + Mathf.Max(0, Mathf.FloorToInt(tick) - (int)StaminaRegenFrom + 1));
        // 从 wiped 回到 waiting、被放回出生点的次数。View 看到它变了，就按 Facing 重新摆朝向：
        // 瞬移不是走动，不能按"画出来的位移"推算朝向。
        public int Respawns;

        // 最近一次 action 事件：attack / roll / stagger 和开始的 tick。null = 进房以来没做过动作。
        // 服务器不发"动作结束"，结束时刻按 FrameData 自己算；新的 action（预输入、硬直打断）直接覆盖。
        // 快照不带动作：重连时进行中的动作看不到，最多 1 秒左右。
        public string Action;
        public long ActionTick;

        // 服务器告诉过我们的最近几个位置，按 tick 升序：快照 / player_join 一条，之后每条 pos 一条。
        // 给队友插值用：消息会扎堆到达，只留最新位置的话，同一帧里到的几条会丢掉中间的。
        public readonly List<PosSample> History = new List<PosSample>();
    }

    public struct PosSample
    {
        public long Tick;
        public Vector2 Pos;
    }
}
