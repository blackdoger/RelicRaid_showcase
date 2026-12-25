using RelicRaid.Net;
using UnityEngine;

namespace RelicRaid.Game
{
    // Hud：画在画面最上层的文字、血条和黑屏，和 View 一样只读 Session.Mirror。
    // 用 Unity 的 IMGUI（OnGUI）：不用在场景里搭 Canvas，代码就是全部。
    // 阶段提示：
    //   全员死亡（wiped）：先在画面上显示 1.5 秒 FAIL，然后黑屏，显示投票、Q 离开和剩余秒数；
    //   打赢（rewarding）：显示 2 秒 BOSS DEFEATED，不黑屏（领奖要走动、按 E）；
    //   连接结束：黑屏显示关闭码（wiped 里按 Q 离开后，自己收不到 finished，只有连接结束）。
    // 布局：左上显示自己和队友的状态，底部仅在战斗阶段显示 Boss 血条；
    //   顶部阶段和剩余时间；waiting / rewarding 的 E 键提示；领奖后中间列出 3 件圣遗物。
    [RequireComponent(typeof(Session))]
    public sealed class Hud : MonoBehaviour
    {
        const float failSeconds = 1.5f;
        const float defeatedSeconds = 2f;
        const string bossName = "赝月的异端者-多托雷";
        static readonly Color failColor = new Color(0.85f, 0.18f, 0.16f);
        static readonly Color defeatedColor = new Color(0.95f, 0.80f, 0.35f);
        static readonly Color textColor = new Color(0.92f, 0.92f, 0.92f);
        static readonly Color barBackColor = new Color(0f, 0f, 0f, 0.55f);
        static readonly Color hpColor = new Color(0.80f, 0.22f, 0.20f);
        static readonly Color staminaColor = new Color(0.33f, 0.70f, 0.36f);
        static readonly Color bossHpColor = new Color(0.62f, 0.12f, 0.10f);

        Session session;
        GUIStyle big;
        GUIStyle line;
        GUIStyle small;

        void Awake()
        {
            session = GetComponent<Session>();
        }

        string username = "";
        string password = "";

        void DrawLogin()
        {
            Black();
            float w = Mathf.Min(400, Screen.width - 20);
            float x = (Screen.width - w) / 2;
            float y = Mathf.Max(0, (Screen.height - 236) / 2);
            GUI.Label(new Rect(x, y, w, 26), "RelicRaid  /  Account");
            GUI.Label(new Rect(x, y + 30, w, 24), "Username (1-15 letters, digits or _)");
            GUI.Label(new Rect(x, y + 94, w, 24), "Password (8-15 ASCII characters, letter + digit)");
            GUI.enabled = !session.AuthBusy;
            username = GUI.TextField(new Rect(x, y + 54, w, 30), username);
            password = GUI.PasswordField(new Rect(x, y + 118, w, 30), password, '*');
            bool login = GUI.Button(new Rect(x, y + 160, w / 2 - 5, 36), "Sign in");
            bool register = GUI.Button(new Rect(x + w / 2 + 5, y + 160, w / 2 - 5, 36), "Register");
            GUI.enabled = true;
            if (login || register)
            {
                session.Authenticate(username, password, register);
                password = "";
                GUI.FocusControl(null);
            }
            GUI.Label(new Rect(x, y + 204, w, 32), session.AuthStatus);
        }

        void OnGUI()
        {
            if (session.NeedsLogin)
            {
                DrawLogin();
                return;
            }
            if (big == null)
            {
                // GUIStyle 只能在 OnGUI 里建（要用到 GUI.skin）。
                big = new GUIStyle(GUI.skin.label) { alignment = TextAnchor.MiddleCenter, fontStyle = FontStyle.Bold };
                line = new GUIStyle(GUI.skin.label) { alignment = TextAnchor.MiddleCenter };
                small = new GUIStyle(GUI.skin.label) { alignment = TextAnchor.MiddleLeft };
            }
            // 字号跟着窗口高度走，窗口大小不同时比例一致。
            big.fontSize = Mathf.RoundToInt(Screen.height * 0.12f);
            line.fontSize = Mathf.RoundToInt(Screen.height * 0.035f);
            small.fontSize = Mathf.RoundToInt(Screen.height * 0.022f);

            Mirror mirror = session.Mirror;
            float now = Time.unscaledTime;

            if (session.Ended != null)
            {
                Black();
                Line(0, session.Ended);
                return;
            }
            if (mirror.RoomId == null)
            {
                Line(0, "Connecting...");
                return;
            }
            if (session.Reconnecting)
            {
                // 画面停在掉线前的样子，盖一层半透明，看得出"现在不是实时的"。
                Fill(new Rect(0, 0, Screen.width, Screen.height), new Color(0f, 0f, 0f, 0.5f));
                Line(0, $"Reconnecting... ({session.ReconnectAttempt})");
                return;
            }

            DrawPlayerBars(mirror);
            if (mirror.Phase == "wiped")
            {
                DrawWiped(mirror, now);
                return;
            }
            DrawBossBar(mirror);
            DrawPhase(mirror, now);
            DrawHint(mirror);
            DrawRelics(mirror);
            if (mirror.Phase == "rewarding" && now - mirror.PhaseSince < defeatedSeconds)
            {
                Big("BOSS DEFEATED", defeatedColor);
            }
        }

        // 左上：自己的血条、耐力条；下面每个队友一条小一号的血条（按 player_id 排）。
        void DrawPlayerBars(Mirror mirror)
        {
            float x = Screen.width * 0.02f;
            float y = Screen.height * 0.03f;
            float w = Screen.width * 0.25f;
            float h = Screen.height * 0.03f;
            if (mirror.Players.TryGetValue(mirror.MyPlayerId, out PlayerMirror me))
            {
                Bar(new Rect(x, y, w, h), (float)me.Hp / FrameData.PlayerMaxHp, hpColor, $"HP {me.Hp}/{FrameData.PlayerMaxHp}");
                y += h + 4;
                // 自己的耐力按 TickClock 算：自己画在服务器的"现在"，和预测位置同一条时间轴。
                int stamina = me.StaminaAt(session.TickClock);
                Bar(new Rect(x, y, w * 0.8f, h * 0.6f), (float)stamina / FrameData.StaminaMax, staminaColor, null);
                y += h * 0.6f + 12;
            }
            foreach (PlayerMirror p in mirror.Players.Values)
            {
                if (p.Id == mirror.MyPlayerId)
                {
                    continue;
                }
                Bar(new Rect(x, y, w * 0.7f, h * 0.7f), (float)p.Hp / FrameData.PlayerMaxHp, hpColor, $"{p.Id}  {p.Hp}");
                y += h * 0.7f + 4;
            }
        }

        // 底部居中的长条，只在 fighting（镜像里有 boss）时画。
        void DrawBossBar(Mirror mirror)
        {
            BossMirror b = mirror.Boss;
            if (b == null || b.MaxHp <= 0)
            {
                return;
            }
            float w = Screen.width * 0.5f;
            float h = Screen.height * 0.02f;
            float x = (Screen.width - w) / 2;
            float y = Screen.height * 0.9f;
            small.normal.textColor = textColor;
            GUI.Label(new Rect(x, y - h * 1.6f, w, h * 1.5f), $"{bossName}  {b.Hp}/{b.MaxHp}", small);
            Bar(new Rect(x, y, w, h), (float)b.Hp / b.MaxHp, bossHpColor, null);
        }

        // 顶部居中：阶段名和剩余时间（没有限时的阶段只显示名字）。
        void DrawPhase(Mirror mirror, float now)
        {
            string text = mirror.Phase.ToUpperInvariant();
            if (mirror.PhaseEndsAt.HasValue)
            {
                int left = Mathf.CeilToInt(Mathf.Max(0, mirror.PhaseEndsAt.Value - now));
                text += $"  {left / 60}:{left % 60:00}";
            }
            line.normal.textColor = textColor;
            GUI.Label(new Rect(0, Screen.height * 0.02f, Screen.width, Screen.height * 0.05f), text, line);
        }

        // E 键提示和领奖状态，放在 boss 血条的位置上方（waiting / rewarding 没有 boss 血条）。
        void DrawHint(Mirror mirror)
        {
            string hint = null;
            if (mirror.Phase == "waiting")
            {
                hint = "Press E to enter the fog gate";
            }
            else if (mirror.Phase == "rewarding" && mirror.Relics == null)
            {
                switch (mirror.ClaimNote)
                {
                    case "claim_pending": hint = "Settling..."; break;
                    case "already_claimed": hint = "Already claimed"; break;
                    case "claim_unconfirmed": hint = "Claim not confirmed, press E to try again"; break;
                    default: hint = "Press E to claim"; break;
                }
            }
            if (hint == null)
            {
                return;
            }
            line.normal.textColor = textColor;
            GUI.Label(new Rect(0, Screen.height * 0.82f, Screen.width, Screen.height * 0.05f), hint, line);
        }

        // 领奖后画面中间列出 3 件，按品质上色。
        void DrawRelics(Mirror mirror)
        {
            if (mirror.Relics == null)
            {
                return;
            }
            Line(0, "Rewards");
            for (int i = 0; i < mirror.Relics.Count; i++)
            {
                RelicJson r = mirror.Relics[i];
                Line(i + 1, $"{r.Quality}  {r.Part}", QualityColor(r.Quality));
            }
        }

        void DrawWiped(Mirror mirror, float now)
        {
            if (now - mirror.PhaseSince < failSeconds)
            {
                Big("FAIL", failColor);
                return;
            }
            Black();
            bool allAgreed = mirror.VoteTotal > 0 && mirror.Votes >= mirror.VoteTotal;
            int secondsLeft = mirror.PhaseEndsAt.HasValue ? Mathf.CeilToInt(Mathf.Max(0, mirror.PhaseEndsAt.Value - now)) : 0;
            if (allAgreed)
            {
                Line(0, $"Restarting in {secondsLeft}");
                return;
            }
            string vote = mirror.Voted
                ? $"Agreed, waiting for teammate ({mirror.Votes}/{mirror.VoteTotal})"
                : $"Press R to retry ({mirror.Votes}/{mirror.VoteTotal})";
            Line(0, vote);
            Line(1, session.LeaveConfirming ? "Press Q again to leave" : "Press Q to leave");
            if (mirror.PhaseEndsAt.HasValue)
            {
                Line(2, $"{secondsLeft}s");
            }
        }

        static Color QualityColor(string quality)
        {
            switch (quality)
            {
                case "blue": return new Color(0.40f, 0.62f, 1f);
                case "purple": return new Color(0.72f, 0.48f, 0.98f);
                case "gold": return new Color(1f, 0.80f, 0.32f);
                default: return textColor; // white
            }
        }

        // 一条横条：底色 + 按比例填充 + 可选的文字（画在条里靠左）。
        void Bar(Rect r, float fraction, Color fill, string label)
        {
            Fill(r, barBackColor);
            Fill(new Rect(r.x, r.y, r.width * Mathf.Clamp01(fraction), r.height), fill);
            if (label != null)
            {
                small.normal.textColor = textColor;
                GUI.Label(new Rect(r.x + 6, r.y, r.width - 6, r.height), label, small);
            }
        }

        static void Fill(Rect r, Color color)
        {
            Color old = GUI.color;
            GUI.color = color;
            GUI.DrawTexture(r, Texture2D.whiteTexture);
            GUI.color = old;
        }

        static void Black() => Fill(new Rect(0, 0, Screen.width, Screen.height), Color.black);

        void Big(string text, Color color)
        {
            big.normal.textColor = color;
            GUI.Label(new Rect(0, Screen.height * 0.3f, Screen.width, Screen.height * 0.2f), text, big);
        }

        // 第 row 行文字，从画面中间往下排。
        void Line(int row, string text) => Line(row, text, textColor);

        void Line(int row, string text, Color color)
        {
            line.normal.textColor = color;
            float h = Screen.height * 0.06f;
            GUI.Label(new Rect(0, Screen.height * 0.45f + row * h, Screen.width, h), text, line);
        }
    }
}
