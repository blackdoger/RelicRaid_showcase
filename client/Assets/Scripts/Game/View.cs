using System.Collections.Generic;
using UnityEngine;
using UnityEngine.InputSystem;

namespace RelicRaid.Game
{
    // View：把镜像画出来，只读 Session.Mirror，不改任何状态。坐标换算：服务器 (x, y) → Unity (x, 0, y)。
    // 自己的胶囊画在预测位置（Session.PredictedPos），队友和 boss 画在约 2 个 tick 之前的插值位置（Session.RenderTick）。
    // 使用基础几何体和颜色表现角色与动作：
    //   每个胶囊前面一个"鼻子"表示朝向；boss 按状态变色（空闲灰、前摇黄、判定红、虚弱蓝）；
    //   boss 出刀时地上画出这一刀的扇形：暗色是范围，亮色从中心往外扩，扩满 = 最晚必须按翻滚的时刻，判定的 5 帧整个变红；
    //   玩家攻击判定时地上画出攻击扇形（半径 2、左右各 60°），翻滚无敌帧胶囊变白。
    // 调试用"服务器影子"：自己在服务器上的位置画成地上的红色圆盘，F1 开关。
    [RequireComponent(typeof(Session))]
    public sealed class View : MonoBehaviour
    {
        const float arenaSize = 40f;      // 服务器 room_move.go:10
        const float bossScale = 1.5f;
        const float bossAttackRange = 3f;  // 服务器 room_boss.go:26
        const float bossAttackHalfAngle = 45f; // 服务器 room_boss.go:27（π/4）

        // 必须在 Inspector 里拖一个材质进来（Assets/Materials/Base.mat，URP Lit）。
        // 打包时 Unity 只带场景引用过的着色器：只用 CreatePrimitive 的默认材质，打包后 Lit 被裁掉，物体全变成报错的洋红色。
        [SerializeField] Material baseMaterial;
        static readonly Color groundColor = new Color(0.45f, 0.47f, 0.44f);   // 灰绿
        static readonly Color myColor = new Color(0.36f, 0.56f, 0.82f);       // 柔和的蓝
        static readonly Color teammateColor = new Color(0.86f, 0.64f, 0.42f); // 柔和的橙
        static readonly Color shadowColor = new Color(0.85f, 0.32f, 0.32f);
        static readonly Color noseColor = new Color(0.15f, 0.15f, 0.17f);
        static readonly Color bossIdleColor = new Color(0.55f, 0.55f, 0.58f);
        static readonly Color bossWindupColor = new Color(0.92f, 0.78f, 0.30f);
        static readonly Color bossActiveColor = new Color(0.88f, 0.25f, 0.22f);
        static readonly Color bossWeakColor = new Color(0.45f, 0.65f, 0.92f);
        static readonly Color fanRangeColor = new Color(0.32f, 0.16f, 0.14f);
        static readonly Color fanFillColor = new Color(0.95f, 0.62f, 0.22f);
        static readonly Color fanActiveColor = new Color(0.95f, 0.22f, 0.18f);
        static readonly Color invincibleColor = new Color(0.97f, 0.97f, 0.97f); // 翻滚无敌帧
        static readonly Color attackFanColor = new Color(0.98f, 0.92f, 0.55f);  // 玩家攻击判定
        static readonly Color deadColor = new Color(0.22f, 0.22f, 0.24f);       // 死亡状态
        Mesh attackFanMesh;

        Session session;
        readonly Dictionary<int, Body> bodies = new Dictionary<int, Body>();
        readonly List<int> gone = new List<int>();
        GameObject shadow;
        bool showShadow = true;

        Body boss;
        Renderer bossRenderer;
        GameObject fanRange;
        GameObject fanFill;
        Renderer fanFillRenderer;
        Color bossColorNow;

        // 一个画出来的胶囊：朝向按画出来的移动方向推算（服务器 room_move.go:40 移动时朝向 = 移动方向）。
        sealed class Body
        {
            public GameObject Go;
            public Vector2 Facing;
            public Vector2 LastDrawn;
            public bool Placed;
            // 只有玩家用：本来的颜色（无敌帧变白后要变回来）、现在的颜色、攻击判定时地上的扇形。
            public Renderer Renderer;
            public Color BaseColor;
            public Color ColorNow;
            public GameObject AttackFan;
            public int Respawns; // 上次看到的 PlayerMirror.Respawns
        }

        void Awake()
        {
            session = GetComponent<Session>();
        }

        void Start()
        {
            // Unity 的 Plane 边长 10，放大 4 倍是 40；中心放在场地中心。
            GameObject ground = GameObject.CreatePrimitive(PrimitiveType.Plane);
            ground.name = "Ground";
            ground.transform.position = new Vector3(arenaSize / 2, 0, arenaSize / 2);
            ground.transform.localScale = new Vector3(arenaSize / 10, 1, arenaSize / 10);
            Paint(ground, groundColor);

            // 圆柱压扁成圆盘，半径 0.7 比胶囊（0.5）大一圈：重合时也能从胶囊脚下露出来。
            shadow = GameObject.CreatePrimitive(PrimitiveType.Cylinder);
            shadow.name = "Server shadow (F1)";
            shadow.transform.localScale = new Vector3(1.4f, 0.02f, 1.4f);
            Paint(shadow, shadowColor);
            shadow.SetActive(false);

            Mesh fan = BuildFan(bossAttackHalfAngle, 24);
            fanRange = NewFlat("Boss strike range", fan, fanRangeColor, 0.01f);
            fanFill = NewFlat("Boss strike fill", fan, fanFillColor, 0.02f);
            fanFillRenderer = fanFill.GetComponent<Renderer>();
            attackFanMesh = BuildFan(FrameData.AttackHalfAngle, 24);
        }

        void Update()
        {
            Mirror mirror = session.Mirror;
            DrawPlayers(mirror);
            DrawShadow(mirror);
            DrawBoss(mirror);
        }

        void DrawPlayers(Mirror mirror)
        {
            foreach (PlayerMirror p in mirror.Players.Values)
            {
                bool isMe = p.Id == mirror.MyPlayerId;
                if (!bodies.TryGetValue(p.Id, out Body body))
                {
                    body = NewBody($"Player {p.Id}", isMe ? myColor : teammateColor, 1f);
                    body.Facing = p.Facing; // 快照 / player_join 带的朝向
                    body.Renderer = body.Go.GetComponent<Renderer>();
                    body.BaseColor = body.ColorNow = isMe ? myColor : teammateColor;
                    body.AttackFan = NewFlat($"Player {p.Id} attack", attackFanMesh, attackFanColor, 0.03f);
                    bodies.Add(p.Id, body);
                }
                if (body.Respawns != p.Respawns)
                {
                    // wiped 重开被放回了出生点：朝向用服务器规则算好的（面朝 boss），这一次的位移不算走动。
                    body.Respawns = p.Respawns;
                    body.Facing = p.Facing;
                    body.Placed = false;
                }
                // 动作画在哪条时间轴上，跟着这个人的位置走：自己画在"现在"（预测位置 + TickClock），
                // 队友画在约 2 tick 之前（插值位置 + RenderTick），否则会出现"人还没站到那里，刀已经砍出去了"。
                Vector2 drawn;
                float frame;
                if (isMe)
                {
                    drawn = session.HasPrediction ? session.PredictedPos : p.Pos;
                    frame = session.TickClock - p.ActionTick;
                    body.Facing = session.MyFacing;
                    Place(body, drawn, 1f);
                }
                else
                {
                    drawn = Interpolate(p.History, session.RenderTick);
                    frame = session.RenderTick - p.ActionTick;
                    Place(body, drawn, 1f);
                    // 队友翻滚时不跟着位移转身：后跳是往后退，服务器朝向不变；我们不知道他按着哪个方向，分不出后跳和带方向的翻滚。
                    // 代价：带方向的翻滚之后、再走动之前，队友的朝向是旧的。
                    if (FrameData.InAction(p.Action, frame, false) && p.Action == "roll")
                    {
                        body.LastDrawn = drawn;
                    }
                    else
                    {
                        FaceMovement(body, drawn);
                    }
                }

                Color c = p.Hp <= 0 ? deadColor : FrameData.Invincible(p.Action, frame) ? invincibleColor : body.BaseColor;
                if (c != body.ColorNow)
                {
                    body.Renderer.material.color = c;
                    body.ColorNow = c;
                }
                bool hitting = FrameData.AttackHitting(p.Action, frame);
                body.AttackFan.SetActive(hitting);
                if (hitting)
                {
                    body.AttackFan.transform.SetPositionAndRotation(new Vector3(drawn.x, 0.03f, drawn.y), Quaternion.Euler(0, Yaw(body.Facing), 0));
                    body.AttackFan.transform.localScale = new Vector3(FrameData.AttackRange, 1, FrameData.AttackRange);
                }
            }

            // 镜像里没有了的人（player_leave、重连后重建），胶囊也删掉。
            gone.Clear();
            foreach (int id in bodies.Keys)
            {
                if (!mirror.Players.ContainsKey(id))
                {
                    gone.Add(id);
                }
            }
            foreach (int id in gone)
            {
                Destroy(bodies[id].Go);
                Destroy(bodies[id].AttackFan);
                bodies.Remove(id);
            }
        }

        void DrawShadow(Mirror mirror)
        {
            Keyboard kb = Keyboard.current;
            if (kb != null && kb.f1Key.wasPressedThisFrame)
            {
                showShadow = !showShadow;
            }
            bool hasMe = mirror.Players.TryGetValue(mirror.MyPlayerId, out PlayerMirror me);
            shadow.SetActive(showShadow && hasMe);
            if (hasMe)
            {
                shadow.transform.position = new Vector3(me.Pos.x, 0.02f, me.Pos.y);
            }
        }

        void DrawBoss(Mirror mirror)
        {
            BossMirror b = mirror.Boss;
            if (b == null)
            {
                if (boss != null)
                {
                    Destroy(boss.Go);
                    boss = null;
                }
                fanRange.SetActive(false);
                fanFill.SetActive(false);
                return;
            }
            if (boss == null)
            {
                boss = NewBody("Boss", bossIdleColor, bossScale);
                boss.Facing = new Vector2(0, -1);
                bossRenderer = boss.Go.GetComponent<Renderer>();
                bossColorNow = bossIdleColor;
            }
            Vector2 drawn = Interpolate(b.History, session.RenderTick);
            Place(boss, drawn, bossScale);

            // 这一刀进行到哪了：按服务器"现在"（TickClock）算，不按画位置用的 RenderTick。
            float now = session.TickClock;
            bool windup = false, active = false;
            int startup = 0;
            if (b.Strike != null && !b.Weak)
            {
                startup = FrameData.StrikeStartup(b.Strike);
                float frame = now - b.StrikeTick;
                windup = frame <= startup;
                active = !windup && frame <= startup + FrameData.StrikeActive;
            }

            // 朝向：前摇里每帧转向目标（服务器 room_boss.go faceTo），判定开始就锁定不再转，其余时候朝移动方向。
            if (windup && mirror.Players.TryGetValue(b.Target, out PlayerMirror target))
            {
                Vector2 to = target.Pos - drawn;
                if (to.sqrMagnitude > 1e-6f)
                {
                    boss.Facing = to.normalized;
                }
                boss.LastDrawn = drawn;
            }
            else if (!active)
            {
                FaceMovement(boss, drawn);
            }
            SetYaw(boss.Go.transform, boss.Facing);

            Color c = b.Weak ? bossWeakColor : active ? bossActiveColor : windup ? bossWindupColor : bossIdleColor;
            if (c != bossColorNow)
            {
                bossRenderer.material.color = c;
                bossColorNow = c;
            }

            bool show = windup || active;
            fanRange.SetActive(show);
            fanFill.SetActive(show);
            if (!show)
            {
                return;
            }
            float fill = 1f;
            if (windup)
            {
                // 从出招那一刻扩到"最晚必须按翻滚的 tick"。读指令刀最晚时刻早于出招：一出现就是满的（必中）。
                long full = FrameData.LatestRollTick(b.StrikeTick, b.Strike);
                fill = full <= b.StrikeTick ? 1f : Mathf.Clamp01((now - b.StrikeTick) / (full - b.StrikeTick));
            }
            fanFillRenderer.material.color = active ? fanActiveColor : fanFillColor;
            Quaternion yaw = Quaternion.Euler(0, Yaw(boss.Facing), 0);
            fanRange.transform.SetPositionAndRotation(new Vector3(drawn.x, 0.01f, drawn.y), yaw);
            fanRange.transform.localScale = new Vector3(bossAttackRange, 1, bossAttackRange);
            fanFill.transform.SetPositionAndRotation(new Vector3(drawn.x, 0.02f, drawn.y), yaw);
            fanFill.transform.localScale = new Vector3(bossAttackRange * fill, 1, bossAttackRange * fill);
        }

        // 队友 / boss 在 tick t（带小数）时的位置：找到 t 前后两个已知位置，在它们之间插值。
        // 按 pos 的 tick 号排时间轴，不按到达时刻：扎堆到达的几条照样均匀地播出来。
        static Vector2 Interpolate(List<PosSample> history, float t)
        {
            if (history.Count == 0)
            {
                return Vector2.zero;
            }
            for (int i = history.Count - 1; i >= 0; i--)
            {
                PosSample a = history[i];
                if (a.Tick > t)
                {
                    continue;
                }
                if (i == history.Count - 1)
                {
                    // t 之后还没有新位置：服务器只推位置有变化的，没有新位置就是停着没动，不当成网卡往前猜。
                    return a.Pos;
                }
                PosSample b = history[i + 1];
                // a、b 之间隔了好几个 tick，说明这段时间站着没动（没有变化就不推），只在 b 之前最后 1 个 tick 里移动。
                float start = Mathf.Max(a.Tick, b.Tick - 1);
                if (t <= start)
                {
                    return a.Pos;
                }
                return Vector2.Lerp(a.Pos, b.Pos, (t - start) / (b.Tick - start));
            }
            return history[0].Pos; // t 比最早的位置还早
        }

        Body NewBody(string name, Color color, float scale)
        {
            GameObject go = GameObject.CreatePrimitive(PrimitiveType.Capsule);
            go.name = name;
            go.transform.localScale = Vector3.one * scale;
            Paint(go, color);
            // 鼻子：胶囊前方（本地 +z）一个小方块，跟着胶囊一起转。
            GameObject nose = GameObject.CreatePrimitive(PrimitiveType.Cube);
            nose.name = "Nose";
            nose.transform.SetParent(go.transform, false);
            nose.transform.localPosition = new Vector3(0, 0.45f, 0.5f);
            nose.transform.localScale = new Vector3(0.3f, 0.2f, 0.4f);
            Paint(nose, noseColor);
            return new Body { Go = go };
        }

        static void Place(Body body, Vector2 pos, float scale)
        {
            body.Go.transform.position = new Vector3(pos.x, scale, pos.y); // 胶囊高 2，放大 scale 倍后半高 = scale
            SetYaw(body.Go.transform, body.Facing);
        }

        // 画出来的位置变了，就朝变化的方向；没动就保持原来的朝向（站着攻击不转身）。
        static void FaceMovement(Body body, Vector2 drawn)
        {
            if (body.Placed)
            {
                Vector2 d = drawn - body.LastDrawn;
                if (d.sqrMagnitude > 1e-8f)
                {
                    body.Facing = d.normalized;
                }
            }
            body.LastDrawn = drawn;
            body.Placed = true;
            SetYaw(body.Go.transform, body.Facing);
        }

        // 服务器朝向 (x, y) 对应 Unity 地面 (x, z)；yaw 是绕 Y 轴的角度，0 度朝 +z。
        static float Yaw(Vector2 facing) => Mathf.Atan2(facing.x, facing.y) * Mathf.Rad2Deg;

        static void SetYaw(Transform t, Vector2 facing)
        {
            if (facing.sqrMagnitude > 1e-8f)
            {
                t.rotation = Quaternion.Euler(0, Yaw(facing), 0);
            }
        }

        // 半径 1、顶点在原点、朝 +z 的扇形，左右各 halfAngle 度。缩放 x、z 就是改半径。
        static Mesh BuildFan(float halfAngleDeg, int segments)
        {
            Vector3[] vertices = new Vector3[segments + 2];
            int[] triangles = new int[segments * 3];
            float half = halfAngleDeg * Mathf.Deg2Rad;
            for (int i = 0; i <= segments; i++)
            {
                float a = -half + 2 * half * i / segments;
                vertices[i + 1] = new Vector3(Mathf.Sin(a), 0, Mathf.Cos(a));
            }
            for (int i = 0; i < segments; i++)
            {
                // 从上往下看是顺时针，Unity 把顺时针当正面，所以从镜头那边看得见。
                triangles[i * 3] = 0;
                triangles[i * 3 + 1] = i + 1;
                triangles[i * 3 + 2] = i + 2;
            }
            Mesh mesh = new Mesh { name = "Fan", vertices = vertices, triangles = triangles };
            mesh.RecalculateNormals();
            mesh.RecalculateBounds();
            return mesh;
        }

        GameObject NewFlat(string name, Mesh mesh, Color color, float height)
        {
            GameObject go = new GameObject(name);
            go.AddComponent<MeshFilter>().sharedMesh = mesh;
            go.AddComponent<MeshRenderer>();
            go.transform.position = new Vector3(0, height, 0);
            Paint(go, color);
            go.SetActive(false);
            return go;
        }

        void Paint(GameObject go, Color color)
        {
            Renderer r = go.GetComponent<Renderer>();
            if (baseMaterial == null)
            {
                Debug.LogWarning("View 没有设置 Base Material：编辑器里能显示，打包后会变成洋红色");
                if (r.sharedMaterial != null) // 自己 new 出来的 MeshRenderer（扇形）没有默认材质
                {
                    r.material.color = color;
                }
                return;
            }
            r.material = new Material(baseMaterial) { color = color };
        }

        // 给镜头（CameraRig）用：跟着画出来的胶囊走，而不是镜像里的服务器位置。
        // 自己的胶囊画在预测位置上，和镜像里的服务器位置不同。
        public bool TryGetCapsule(int playerId, out Transform capsule)
        {
            if (bodies.TryGetValue(playerId, out Body body))
            {
                capsule = body.Go.transform;
                return true;
            }
            capsule = null;
            return false;
        }
    }
}
