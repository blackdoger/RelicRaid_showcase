using System.Collections;
using System.Collections.Generic;
using Newtonsoft.Json;
using UnityEngine.Networking;
using RelicRaid.Net;
using UnityEngine;
using UnityEngine.InputSystem;

namespace RelicRaid.Game
{
    // Session：一局游戏在客户端的"房间 G"。只在主线程里跑：每帧从 NetClient 取出所有消息，
    // 按 type 更新镜像（Mirror）。镜像只有它写，View 只读，和服务器房间 G 独占 room.players 同一思路。
    public sealed class Session : MonoBehaviour
    {
        public enum StartMode { Create, Match }

        // 使用 IPv4 回环地址，避免 localhost 优先解析为未监听的 IPv6 地址。
        [SerializeField] string url = "ws://127.0.0.1:9000/ws";
        long playerId;
        string token;
        public bool NeedsLogin => token == null;
        public bool AuthBusy { get; private set; }
        public string AuthStatus { get; private set; } = "";
        // create：自己一个人的房间。match：和另一个也在匹配的人凑成两人房。
        [SerializeField] StartMode mode = StartMode.Create;
        // 打包出来的程序用启动参数选择匹配模式（第二个客户端）：RelicRaid.exe -mode match

        public Mirror Mirror { get; } = new Mirror();

        NetClient net;

        // move 节流：方向变了、且距上次发送满一个 tick 才发，服务器每 tick 只读一次 moveDir。
        const float sendInterval = 1f / 24;
        InputAction move;
        // 最后发出去的方向 = 服务器手里的 moveDir（move 没有确认，靠 TCP 有序送达）。
        // 服务器在客户端不知情时清零 moveDir 的地方（断线重连、死亡、wiped 重置），这里也要清零，否则按住不放就再也发不出去。
        Vector2 lastSent;
        float lastSendTime = float.NegativeInfinity;

        // 本地移动预测。预测位置只在客户端，不进镜像：
        // 镜像里存的是服务器告诉我们的位置（事实），View 把自己的胶囊画在预测位置上。
        const float moveSpeed = 2f;      // 服务器 room_move.go:11，格/秒
        const float arenaSize = 40f;     // 服务器 room_move.go:10
        const float moveTolerance = 0.5f; // 走动中差距不超过它就不校正：正常差距 = 往返 × 2 格/秒，支持到约 250ms
        const float pullRate = 10f;       // 校正时每秒按 1 - e^(-10t) 的比例缩小差距：0.1 秒缩小约 63%，0.3 秒基本对齐
        const float snapDistance = 0.001f;
        public bool HasPrediction { get; private set; }
        public Vector2 PredictedPos { get; private set; }
        // 自己的朝向，按服务器的规则在本地跟踪（服务器的 facing 不随 pos 下发）：
        // 走动时 = 移动方向（room_move.go:40），带方向的翻滚 = 翻滚方向（room_combat.go:61），后跳不变。
        // 攻击扇形朝这个方向，后跳时胶囊也不会因为往后退而转身。
        public Vector2 MyFacing { get; private set; }

        // 翻滚收到服务端 action 事件才开始，随后按相同帧规则计算位移。
        Vector2 rollDir;
        float rollDone; // 已经加到 PredictedPos 上的翻滚比例 0..1，每帧只加新增的那一段

        // 上一帧结束时鼠标是否已锁定。没锁定时左键是"锁定鼠标"（CameraRig），不能同时当成攻击发出去。
        bool cursorWasLocked;

        // wiped 里按 Q 离开要按两次：离开会让这一局立刻结束、队友一起出局，误按代价大。
        // 第一次按只记下时刻，3 秒内再按一次才发 leave。
        const float leaveConfirmWindow = 3f;
        float leaveConfirmUntil = float.NegativeInfinity;
        public bool LeaveConfirming => Time.unscaledTime < leaveConfirmUntil;

        // 连接结束且不再重连的原因，给 Hud 显示；null = 连接还在或正在重连。
        public string Ended { get; private set; }

        // 自动重连：
        //   只在 4002（发得太慢被踢，席位还在）和没有 Close 帧（1006：网断了、服务器崩了）时重连，用 join + 原来的 room_id；
        //   1000 / 4001 / 4004 / 4005 不重连（自己走了、被新连接接替、这一局结束、被顶号；后两个重连只会互踢）。
        //   第 k 次重连前等 [0, min(0.5·2^k, 8)] 秒里的随机一段（指数退避 + full jitter：服务器重启时所有人同一时刻掉线，
        //   不随机就会同一时刻一起涌回来）；从掉线起 3 分钟（fighting 的保留期，各阶段里最长）还没连上就放弃；
        //   join 被拒绝（seat_expired / run_finished / room_not_found……）说明回不去了，立刻停。
        const float reconnectGiveUp = 180f;
        const float reconnectMaxWait = 8f;
        // 判断连接已死：网断了而 TCP 没收到 FIN / RST 时，接收循环不会自己结束，要靠"多久没收到任何帧"。
        // 进房后服务器至少每 10 秒发一次应用 ping，20 秒没有任何帧就当已断。
        // 重连中的连接 5 秒还没收到 joined 就放弃这一次（服务器进程被挂起时 TCP 握手照样成功，WebSocket 握手却永远不回）。
        const float silenceLimit = 20f;
        const float rejoinTimeout = 5f;
        readonly System.Random jitter = new System.Random();
        bool inRoom;           // 这条连接已收到 joined；之前不发 move / 动作（服务器只认首条 join）
        bool timedOut;         // 这条连接是我们按上面的超时判定死亡、自己 Abort 的
        string joinRefused;    // 重连的 join 被服务器拒绝时的错误码
        public bool Reconnecting { get; private set; }
        public int ReconnectAttempt { get; private set; }
        float nextAttemptAt;
        float giveUpAt;

        // 队友插值：画的是约 2 个 tick 之前的队友。
        // 至少晚 1 个 tick（要等下一个位置到了才能在两个已知位置之间插值），再多 1 个吸收到达抖动。
        const float ticksPerSecond = 24f;
        const float interpDelayTicks = 2f;
        const int historyLimit = 32;
        static readonly Vector2 bossSpawnPos = new Vector2(20, 20); // 服务器 room_move.go:13，协议不发
        // 估计的服务器当前 tick（带小数）：每帧按真实时间往前走，收到更新的 tick 就跳到它。
        // 平时不往回调：消息只会晚到不会早到，收到的 tick 一般不会超过服务器真实的 tick，往回调只会让画面跟着网络抖动来回跳。
        // 房里没人动时服务器不发带 tick 的消息，这个时钟照样往前走，这正是需要的。
        // 服务器长时间停顿时单次最多补 12 帧，客户端的估计时钟可能明显超前。
        // 如果时钟只进不退，恢复后偏差会保留，
        // 所有按帧算的东西（动作、boss 进度条、耐力恢复）都以为早就结束了。
        // 所以另算一个估计值 = 最近一次收到的更大 tick + 收到以来的时间 × 24；时钟比它超前超过 resyncTicks 就拉回去。
        // 0.5 秒以内的超前当成网络抖动不管（代价：服务器卡顿不到 0.5 秒时，最多超前 12 tick 不纠正）。
        const float resyncTicks = 12f;
        float tickClock;
        float lastTickArrival; // Mirror.LastTick 变大的那一刻（本地时钟）
        public float RenderTick => tickClock - interpDelayTicks;
        // boss 出刀的进度条按这条时间轴算，不按 RenderTick：躲刀看的是服务器现在到了哪一帧，
        // 晚 2 tick 画会让"扩满"比真正的最晚时机晚 83ms，照着按就已经被打中了。
        public float TickClock => tickClock;

        void Awake()
        {
            // 切出窗口时 Update 照跑，否则画面停住、消息在队列里越积越多。
            Application.runInBackground = true;
            // 限制在 60 帧：不限的话编辑器会每秒渲染几百上千帧占满 CPU/显卡，
            // 又因为 runInBackground 在后台也照跑，整台电脑（包括别的窗口打字）都会卡。
            QualitySettings.vSyncCount = 0;
            Application.targetFrameRate = 60;
            NetClient.Log = Debug.LogWarning;
            ReadCommandLine();
        }

        void ReadCommandLine()
        {
            string[] args = System.Environment.GetCommandLineArgs();
            for (int i = 0; i + 1 < args.Length; i++)
            {
                if (args[i] == "-mode")
                {
                    mode = args[i + 1] == "match" ? StartMode.Match : StartMode.Create;
                }
            }
        }

        void Start()
        {
            move = InputSystem.actions.FindAction("Move");
        }

        sealed class LoginReply
        {
            [JsonProperty("player_id")] public long PlayerId;
            [JsonProperty("token")] public string Token;
        }

        public void Authenticate(string username, string password, bool register)
        {
            if (!NeedsLogin || AuthBusy) return;
            StartCoroutine(RequestAccount(username, password, register));
        }

        IEnumerator RequestAccount(string username, string password, bool register)
        {
            var endpoint = new System.UriBuilder(url);
            endpoint.Scheme = endpoint.Scheme == "wss" ? "https" : "http";
            endpoint.Path = register ? "/register" : "/login";
            string body = JsonConvert.SerializeObject(new { username, password });
            using var request = UnityWebRequest.Post(endpoint.Uri.AbsoluteUri, body, "application/json");
            request.timeout = 8;
            request.redirectLimit = 0;
            AuthBusy = true;
            AuthStatus = "Please wait...";
            yield return request.SendWebRequest();
            AuthBusy = false;
            if (request.result != UnityWebRequest.Result.Success)
            {
                AuthStatus = request.responseCode switch
                {
                    400 => "Check username and password format.",
                    401 => "Incorrect username or password.",
                    409 => "Username already taken.",
                    _ => "Server unavailable. Please try again."
                };
                yield break;
            }
            if (register)
            {
                AuthStatus = "Account created. Sign in to play.";
                yield break;
            }
            LoginReply reply;
            try { reply = JsonConvert.DeserializeObject<LoginReply>(request.downloadHandler.text); }
            catch (JsonException) { reply = null; }
            if (reply == null || reply.PlayerId <= 0 || string.IsNullOrWhiteSpace(reply.Token))
            {
                AuthStatus = "Invalid login response.";
                yield break;
            }
            playerId = reply.PlayerId;
            token = reply.Token;
            net = NetClient.Connect(url, playerId, token, mode == StartMode.Create ? ClientMsg.Create() : ClientMsg.Match());
        }

        void Update()
        {
            if (net == null)
            {
                // 重连等待中：画面停在掉线前的样子（预测、时钟都不走），到点发起下一次。
                if (Reconnecting && Time.unscaledTime >= nextAttemptAt)
                {
                    Debug.Log($"第 {ReconnectAttempt} 次重连 {Mirror.RoomId}");
                    joinRefused = null;
                    net = NetClient.Connect(url, playerId, token, ClientMsg.Join(Mirror.RoomId));
                }
                return;
            }
#if UNITY_EDITOR || DEVELOPMENT_BUILD
            if (inRoom && !timedOut && Keyboard.current?.kKey.wasPressedThisFrame == true)
            {
                Debug.Log($"[K] 模拟断线：房间 {Mirror.RoomId}，玩家 {Mirror.MyPlayerId}");
                net.SimulateNetworkLoss();
                return;
            }
#endif
            CheckAlive();
            // 同一帧里发出去的方向和预测用的方向是同一个向量（镜头换算只在 InputDir 一处做）。
            Vector2 dir = InputDir();
            if (inRoom)
            {
                SendMoveIfChanged(dir);
                SendKeys();
            }
            while (net.TryReceive(out NetEvent ev))
            {
                if (ev.Msg == null)
                {
                    // 连接结束，这是这个 NetClient 的最后一个事件。
                    OnConnectionEnded(ev);
                    return;
                }
                Handle(ev.Msg);
            }
            // 放在处理完这一帧的消息之后：校正用的是最新的服务器位置。
            Predict(dir, Time.deltaTime);
            tickClock = Mathf.Max(tickClock + Time.deltaTime * ticksPerSecond, Mirror.LastTick);
            float estimate = Mirror.LastTick + (Time.unscaledTime - lastTickArrival) * ticksPerSecond;
            if (tickClock > estimate + resyncTicks)
            {
                Debug.LogWarning($"时钟超前服务器 {tickClock - estimate:0} tick（服务器停过），拉回");
                tickClock = estimate;
            }
        }

        // 太久没收到任何帧：自己断开，当成掉线处理（OnConnectionEnded 里看 timedOut）。
        void CheckAlive()
        {
            if (timedOut)
            {
                return; // 已经 Abort 了，等"连接结束"事件
            }
            float silent = (float)(System.DateTime.UtcNow - net.LastReceived).TotalSeconds;
            // 第一次连接（create / match）不用 5 秒：match 排队最长 60 秒，期间只有 ping。
            float limit = !inRoom && Reconnecting ? rejoinTimeout : silenceLimit;
            if (silent > limit)
            {
                Debug.LogWarning($"{silent:0.0} 秒没收到任何消息，断开");
                timedOut = true;
                net.Abort();
            }
        }

        void OnConnectionEnded(NetEvent ev)
        {
            Debug.Log($"连接结束：code={ev.CloseCode} reason={ev.CloseReason} connected={ev.Connected} byClient={ev.ByClient} timedOut={timedOut}");
            net = null;
            inRoom = false;
            bool lost = timedOut || (!ev.ByClient && (ev.CloseCode == NetClient.CloseAbnormal || ev.CloseCode == 4002));
            timedOut = false;
            float now = Time.unscaledTime;

            if (!ev.Connected && Mirror.RoomId == null)
            {
                token = null;
                AuthStatus = "Could not connect. Sign in again.";
                return;
            }
            if (joinRefused != null)
            {
                Reconnecting = false;
                Ended = $"Cannot rejoin: {joinRefused}";
                return;
            }
            // 还没进过房间（create / match 阶段就断了）没有 room_id 可回，不重连。
            if (!lost || Mirror.RoomId == null)
            {
                Reconnecting = false;
                Ended = CloseText(ev);
                return;
            }
            if (!Reconnecting)
            {
                Reconnecting = true;
                ReconnectAttempt = 0;
                giveUpAt = now + reconnectGiveUp;
            }
            if (now >= giveUpAt)
            {
                Reconnecting = false;
                Ended = "Connection lost";
                return;
            }
            float cap = Mathf.Min(reconnectMaxWait, 0.5f * (1 << Mathf.Min(ReconnectAttempt, 5)));
            nextAttemptAt = now + (float)jitter.NextDouble() * cap;
            ReconnectAttempt++;
        }

        static string CloseText(NetEvent ev)
        {
            if (!ev.Connected)
            {
                return "Cannot connect to server";
            }
            switch (ev.CloseCode)
            {
                case 1000: return "Left the room";
                case 4001: return "Replaced by a new connection";
                case 4004: return "Run finished";
                case 4005: return "Logged in on another device";
                default: return $"Disconnected ({ev.CloseCode}) {ev.CloseReason}";
            }
        }

        void LateUpdate()
        {
            // CameraRig 在本帧 Update 里锁定鼠标，Session.Update 可能在它之后跑；记在帧末，下一帧再用。
            cursorWasLocked = Cursor.lockState == CursorLockMode.Locked;
        }

        void OnDestroy()
        {
            // 退出 Play Mode 时后台任务不会自己停，必须叫停（NetClient.Abort 的注释）。
            net?.Abort();
        }

        // 这一帧 WASD 对应的世界方向（服务器坐标），长度不超过 1。
        Vector2 InputDir()
        {
            Camera cam = Camera.main;
            if (cam == null)
            {
                return Vector2.zero;
            }
            // WASD 是相对镜头的方向：W = 镜头前方投影到地面。服务器坐标 (x, y) = Unity 地面 (x, z)。
            Vector2 input = move.ReadValue<Vector2>();
            Vector3 forward = cam.transform.forward;
            Vector3 right = cam.transform.right;
            forward.y = 0;
            right.y = 0;
            Vector3 world = forward.normalized * input.y + right.normalized * input.x;
            Vector2 dir = new Vector2(world.x, world.z);
            if (dir.sqrMagnitude > 1)
            {
                dir.Normalize(); // 服务器也会归一化；预测要用和发出去完全相同的向量
            }
            return dir;
        }

        void SendMoveIfChanged(Vector2 dir)
        {
            // 这一局已结束、自己已死亡：不发（还没进房时 Update 根本不调这里，见 inRoom）。
            // 死人的 move 服务器静默丢弃，发了也没用；lastSent 在 OnDead 里已清零，复活后按着的方向会重新发出去。
            if (Mirror.Phase == "finished" || !IAmAlive())
            {
                return;
            }

            // 和 lastSent 比，不和上一帧比：节流期间变了的方向会一直"≠ lastSent"，间隔一到下一帧自然补发，
            // 不需要单独的待发标志；松开按键的 (0,0) 也就不会被吞掉。
            if (dir == lastSent || Time.unscaledTime - lastSendTime < sendInterval)
            {
                return;
            }
            net.Send(ClientMsg.Move(dir.x, dir.y));
            lastSent = dir;
            lastSendTime = Time.unscaledTime;
        }

        // 单次按键：左键攻击、空格翻滚、E 开战或领奖。
        // wiped 里 R 同意重开、Q 离开。
        // 攻击和翻滚由服务端 action 事件确认后再播放。
        // 动作期间 move 照常发：服务器动作期间不走，但翻滚方向和动作结束后往哪走都读 moveDir。
        void SendKeys()
        {
            Keyboard kb = Keyboard.current;
            if (kb == null)
            {
                return;
            }
            // 死人的 attack / roll 服务器静默丢弃，不回错误，这里干脆不发。
            bool alive = IAmAlive();
            Mouse mouse = Mouse.current;
            if (mouse != null && cursorWasLocked && mouse.leftButton.wasPressedThisFrame && Mirror.Phase == "fighting" && alive)
            {
                net.Send(ClientMsg.Of("attack"));
            }
            bool canRoll = Mirror.Phase == "waiting" || Mirror.Phase == "fighting" || Mirror.Phase == "rewarding";
            if (kb.spaceKey.wasPressedThisFrame && canRoll && alive)
            {
                net.Send(ClientMsg.Of("roll"));
            }
            if (Mirror.Phase == "wiped")
            {
                // 投过了就不再发：服务器也会忽略重复的 retry，这里只是不发没用的消息。
                // Voted 等服务器的 retry_vote 回来才变真，回来之前连按两次会发两条，无害。
                if (kb.rKey.wasPressedThisFrame && !Mirror.Voted)
                {
                    net.Send(ClientMsg.Of("retry"));
                }
                if (kb.qKey.wasPressedThisFrame)
                {
                    if (LeaveConfirming)
                    {
                        net.Send(ClientMsg.Of("leave"));
                        leaveConfirmUntil = float.NegativeInfinity;
                    }
                    else
                    {
                        leaveConfirmUntil = Time.unscaledTime + leaveConfirmWindow;
                    }
                }
            }
            if (kb.eKey.wasPressedThisFrame)
            {
                if (Mirror.Phase == "waiting")
                {
                    net.Send(ClientMsg.Of("enter_boss"));
                }
                else if (Mirror.Phase == "rewarding")
                {
                    net.Send(ClientMsg.Of("claim"));
                }
            }
        }

        // 每帧：照服务器的规则在本地先走（预测），再看和服务器位置差多少（校正）。
        void Predict(Vector2 dir, float dt)
        {
            if (!HasPrediction || !Mirror.Players.TryGetValue(Mirror.MyPlayerId, out PlayerMirror me))
            {
                return;
            }
            Vector2 pos = PredictedPos;

            // 服务器什么时候不让走：finished、死亡（room.go 的 move 分支）、动作期间（room_move.go:32 action != 0）。
            // 动作进行到哪一帧按 TickClock 算：自己画在"现在"，和 boss 进度条同一条时间轴。
            float frame = tickClock - me.ActionTick;
            bool inAction = FrameData.InAction(me.Action, frame, dir != Vector2.zero);
            bool canMove = Mirror.Phase != "finished" && me.Hp > 0 && !inAction;
            bool moving = canMove && dir != Vector2.zero;
            if (moving)
            {
                // 分轴夹紧，贴墙时另一个轴照样走（和服务器 room_move.go:38–39 相同）。
                pos.x = Mathf.Clamp(pos.x + dir.x * moveSpeed * dt, 0, arenaSize);
                pos.y = Mathf.Clamp(pos.y + dir.y * moveSpeed * dt, 0, arenaSize);
                MyFacing = dir.normalized;
            }
            bool rolling = inAction && me.Action == "roll" && rollDone < 1;
            if (rolling)
            {
                // 只加这一帧新增的那段：服务器第 5–16 帧每帧推 3/12 格，同样分轴夹紧。
                float p = FrameData.RollProgress(frame);
                Vector2 step = rollDir * (FrameData.RollDistance * (p - rollDone));
                pos.x = Mathf.Clamp(pos.x + step.x, 0, arenaSize);
                pos.y = Mathf.Clamp(pos.y + step.y, 0, arenaSize);
                rollDone = p;
                moving = true; // 翻滚中服务器位置也在变，按走动的容差算
            }

            // 走动中：差距不超过容差就不管（服务器位置总是旧一个往返，本来就落后一点）。
            // 停下后容差为 0：服务器只推位置有变化的玩家，站着不动就没人再纠正，低于容差的误差会一直留着、越积越多。
            Vector2 diff = me.Pos - pos;
            float tolerance = moving ? moveTolerance : 0;
            if (diff.magnitude > tolerance)
            {
                pos += diff * (1 - Mathf.Exp(-pullRate * dt)); // 按时间算比例，和帧率无关
                if ((me.Pos - pos).magnitude < snapDistance)
                {
                    pos = me.Pos;
                }
            }
            PredictedPos = pos;
        }

        void Handle(ServerMsg msg)
        {
            if (msg.Tick.HasValue && msg.Tick.Value > Mirror.LastTick)
            {
                Mirror.LastTick = msg.Tick.Value;
                lastTickArrival = Time.unscaledTime;
            }
            switch (msg.Type)
            {
                case "joined":
                    OnJoined(msg);
                    break;
                case "phase":
                    OnPhase(msg);
                    break;
                case "boss_pos":
                    if (Mirror.Boss != null)
                    {
                        Mirror.Boss.Pos = new Vector2(msg.Pos.X, msg.Pos.Y);
                        AddSample(Mirror.Boss.History, msg.Tick ?? 0, Mirror.Boss.Pos);
                    }
                    break;
                case "boss_strike":
                    if (Mirror.Boss != null)
                    {
                        Mirror.Boss.Strike = msg.Action;
                        Mirror.Boss.StrikeTick = msg.Tick ?? 0;
                        Mirror.Boss.Target = msg.PlayerId ?? 0;
                    }
                    break;
                case "attack_result":
                    if (Mirror.Boss != null && msg.BossHp.HasValue)
                    {
                        Mirror.Boss.Hp = msg.BossHp.Value; // 绝对值，直接覆盖
                        Debug.Log($"tick {msg.Tick}：玩家 {msg.PlayerId} 打中 boss，-{msg.Damage}，剩 {Mirror.Boss.Hp}/{Mirror.Boss.MaxHp}");
                    }
                    break;
                case "player_hit":
                    if (Mirror.Players.TryGetValue(msg.PlayerId.Value, out PlayerMirror hit))
                    {
                        hit.Hp = msg.Hp.Value; // 绝对值，0 也发
                    }
                    Debug.Log($"tick {msg.Tick}：玩家 {msg.PlayerId} 被 boss 打中，-{msg.Damage}，剩 {msg.Hp}");
                    break;
                case "player_dead":
                    OnDead(msg);
                    break;
                case "player_revive":
                    OnRevive(msg);
                    break;
                case "retry_vote":
                    Mirror.Votes = msg.Votes.Value;
                    Mirror.VoteTotal = msg.Total.Value;
                    if (msg.PlayerId == Mirror.MyPlayerId)
                    {
                        Mirror.Voted = true;
                    }
                    if (msg.RemainingMs.HasValue)
                    {
                        Mirror.PhaseEndsAt = EndsAt(msg.RemainingMs); // 全员同意：3 秒后回到 waiting
                    }
                    break;
                case "boss_weak":
                    if (Mirror.Boss != null)
                    {
                        Mirror.Boss.Weak = true;
                        Mirror.Boss.Strike = null; // 正在出的招被打断
                    }
                    break;
                case "boss_recover":
                    if (Mirror.Boss != null)
                    {
                        Mirror.Boss.Weak = false;
                    }
                    break;
                case "player_join":
                    // 发给所有人，包括进房者自己：自己的信息以 joined 快照为准，丢弃。
                    if (msg.Player.PlayerId != Mirror.MyPlayerId)
                    {
                        // tick 为 0 时服务器不发这个字段（omitempty）：match 建房后两人立刻进房，房间还没走过第一个 tick。
                        ApplyPlayer(msg.Player, msg.Tick ?? 0);
                    }
                    break;
                case "player_leave":
                    Mirror.Players.Remove(msg.PlayerId.Value);
                    break;
                case "pos":
                    OnPos(msg);
                    break;
                case "action":
                    OnAction(msg);
                    break;
                case "claimed":
                    Mirror.Relics = msg.Relics;
                    Mirror.ClaimNote = null;
                    break;
                case "error":
                    Debug.LogWarning($"服务器错误：{msg.Code}");
                    if (!inRoom && Reconnecting)
                    {
                        joinRefused = msg.Code; // 重连的 join 被拒绝：回不去了，连接随后被服务器关闭
                    }
                    if (msg.Code == "claim_pending" || msg.Code == "already_claimed" || msg.Code == "claim_unconfirmed")
                    {
                        Mirror.ClaimNote = msg.Code;
                    }
                    break;
                // 其余消息（text……）现在直接忽略。
            }
        }

        void OnPhase(ServerMsg msg)
        {
            Mirror.Phase = msg.Phase;
            Mirror.PhaseSince = Time.unscaledTime;
            Mirror.PhaseEndsAt = EndsAt(msg.RemainingMs);
            Mirror.Boss = msg.Phase == "fighting" ? NewBoss(msg.BossMaxHp ?? 0, msg.BossMaxHp ?? 0, msg.Tick ?? 0) : null;
            if (msg.Phase == "wiped")
            {
                Mirror.Votes = 0;
                Mirror.VoteTotal = Mirror.Players.Count; // 第一条 retry_vote 来之前先这样显示；之后以服务器的 total 为准
                Mirror.Voted = false;
            }
            leaveConfirmUntil = float.NegativeInfinity; // 按过一次 Q 的确认不带到下一个阶段
            Mirror.Relics = null;
            Mirror.ClaimNote = null;
        }

        // player_dead：服务器同时清掉了这个人的动作、预输入和 moveDir（room_boss.go:173–176）。
        void OnDead(ServerMsg msg)
        {
            if (!Mirror.Players.TryGetValue(msg.PlayerId.Value, out PlayerMirror m))
            {
                Debug.LogWarning($"player_dead 来自镜像里没有的玩家 {msg.PlayerId.Value}");
                return;
            }
            m.Hp = 0; // 前面那条 player_hit 已经是 0；这里再写一次，死活只认这条消息也成立
            long t = msg.Tick ?? Mirror.LastTick;
            if (FrameData.InAction(m.Action, t - m.ActionTick, false))
            {
                // 死亡打断了动作：服务器清掉动作，但不记结束 tick，lastActionEndTick 还是上一个动作的，
                // 一般早就过了 12 tick，所以下一个 tick 就开始恢复（rewarding 原地复活后耐力条要对得上）。
                m.Stamina = m.StaminaAt(t);
                m.StaminaRegenFrom = t + 1;
            }
            m.Action = null;
            if (m.Id == Mirror.MyPlayerId)
            {
                lastSent = Vector2.zero; // 服务器的 moveDir 已清零，客户端跟着清
                rollDone = 1;
            }
        }

        // player_revive 有两种，紧跟在 phase 事件之后，所以这时 Mirror.Phase 已是新阶段：
        //   rewarding：原地回满血，活着的也会收到。服务器不动位置、不清 moveDir，所以这里只改 hp、不清 lastSent：
        //     清了的话，打赢那一刻按着 W、随后松手，(0,0) 等于清零后的 lastSent 发不出去，服务器会一直往 W 走。
        //   waiting（wiped 重开）：服务器给每人换了新的 playerState（room_phase.go:121）：出生点、满血满耐力、没有动作、moveDir 为 0。
        //     这时黑屏还盖着画面（Hud），直接瞬移，清空插值历史，不让队友从死亡的地方滑回来。
        void OnRevive(ServerMsg msg)
        {
            if (!Mirror.Players.TryGetValue(msg.PlayerId.Value, out PlayerMirror m))
            {
                Debug.LogWarning($"player_revive 来自镜像里没有的玩家 {msg.PlayerId.Value}");
                return;
            }
            m.Hp = msg.Hp.Value;
            if (Mirror.Phase != "waiting")
            {
                return;
            }
            m.Pos = new Vector2(msg.Pos.X, msg.Pos.Y);
            // 协议不发朝向：服务器出生时面朝 boss 出生点（room.go spawnForPlayer），这里按同一规则算。
            Vector2 toBoss = bossSpawnPos - m.Pos;
            m.Facing = toBoss.sqrMagnitude > 1e-8f ? toBoss.normalized : m.Facing;
            m.Action = null;
            m.Stamina = FrameData.StaminaMax;
            m.StaminaRegenFrom = (msg.Tick ?? 0) + 1;
            m.History.Clear();
            AddSample(m.History, msg.Tick ?? 0, m.Pos);
            m.Respawns++;
            if (m.Id == Mirror.MyPlayerId)
            {
                lastSent = Vector2.zero;
                PredictedPos = m.Pos;
                MyFacing = m.Facing;
                rollDone = 1;
            }
        }

        bool IAmAlive() => Mirror.Players.TryGetValue(Mirror.MyPlayerId, out PlayerMirror me) && me.Hp > 0;

        static float? EndsAt(long? remainingMs) =>
            remainingMs.HasValue ? Time.unscaledTime + remainingMs.Value / 1000f : (float?)null;

        // joined：整个镜像清空，再按快照重建。
        void OnJoined(ServerMsg msg)
        {
            Snapshot s = msg.State;
            if (Reconnecting)
            {
                Debug.Log($"重连成功（第 {ReconnectAttempt} 次）");
            }
            inRoom = true;
            Reconnecting = false;
            Mirror.RoomId = msg.RoomId;
            Mirror.MyPlayerId = msg.PlayerId.Value;
            Mirror.Phase = s.Phase;
            Mirror.PhaseSince = float.NegativeInfinity;
            Mirror.PhaseEndsAt = EndsAt(s.RemainingMs);
            Mirror.Votes = s.Votes;
            Mirror.VoteTotal = s.Total;
            Mirror.Voted = s.Voted;
            // 领奖状态借用 Hud 已有的提示：结算中显示 Settling...，领过显示 Already claimed（快照不带圣遗物）。
            Mirror.Relics = null;
            Mirror.ClaimNote = s.Claim == "pending" ? "claim_pending" : s.Claim == "done" ? "already_claimed" : null;
            Mirror.LastTick = s.Tick;
            lastTickArrival = Time.unscaledTime;
            tickClock = s.Tick;
            Mirror.Players.Clear();
            foreach (PlayerJson p in s.Players)
            {
                ApplyPlayer(p, s.Tick);
            }
            Mirror.Boss = s.Boss == null ? null : BossFromSnapshot(s.Boss, s.Tick);
            Debug.Log($"进房 {Mirror.RoomId}：我是 {Mirror.MyPlayerId}，阶段 {Mirror.Phase}，房内 {Mirror.Players.Count} 人");
            // 重连时服务端已清空旧连接的 moveDir。
            lastSent = Vector2.zero;
            // 预测从快照里自己的位置重新开始（重连也一样）。
            if (Mirror.Players.TryGetValue(Mirror.MyPlayerId, out PlayerMirror me))
            {
                PredictedPos = me.Pos;
                MyFacing = me.Facing;
                HasPrediction = true;
            }
            rollDone = 1; // 快照不带动作：重连后不接着滚
        }

        // action：某位玩家开始一个动作。硬直也走这里（紧跟在 player_hit 之后）。
        void OnAction(ServerMsg msg)
        {
            if (!Mirror.Players.TryGetValue(msg.PlayerId.Value, out PlayerMirror m))
            {
                Debug.LogWarning($"action 来自镜像里没有的玩家 {msg.PlayerId.Value}");
                return;
            }
            m.Action = msg.Action;
            m.ActionTick = msg.Tick.Value;
            if (msg.Stamina.HasValue)
            {
                m.Stamina = msg.Stamina.Value; // 扣完之后的绝对值，覆盖本地算出来的恢复
                m.StaminaRegenFrom = FrameData.StaminaRegenFrom(m.Action, m.ActionTick);
            }
            if (m.Id != Mirror.MyPlayerId || msg.Action != "roll")
            {
                return;
            }
            // 翻滚方向，照服务器 startAction（room_combat.go:53–62）：有移动输入就朝它滚并转向，没有就朝面向的反方向后跳。
            // 服务器读的是它开始翻滚那个 tick 手里的 moveDir。move 按顺序送达，事件到达时的 lastSent 就是它，
            // 只有事件在路上的这段时间里又改了方向才会不同，差出来的由校正拉回。
            if (lastSent != Vector2.zero)
            {
                rollDir = lastSent.normalized;
                MyFacing = rollDir;
            }
            else
            {
                rollDir = -MyFacing;
            }
            rollDone = 0;
        }

        // 快照 players 的一项、player_join 的 player 格式相同，都走这里。
        void ApplyPlayer(PlayerJson p, long tick)
        {
            if (!Mirror.Players.TryGetValue(p.PlayerId, out PlayerMirror m))
            {
                m = new PlayerMirror { Id = p.PlayerId };
                Mirror.Players.Add(p.PlayerId, m);
            }
            m.Pos = new Vector2(p.Pos.X, p.Pos.Y);
            m.Facing = new Vector2(p.Facing.X, p.Facing.Y);
            m.Hp = p.Hp;
            m.Stamina = p.Stamina;
            // 快照不带动作，当作正在恢复：如果其实还在动作里或恢复延迟里，会多算几点，下一条 action 覆盖。
            m.StaminaRegenFrom = tick + 1;
            AddSample(m.History, tick, m.Pos);
        }

        // 快照里的 boss：位置、目标、虚弱，以及正在出的这一刀。
        // 这一刀开始的 tick = 快照 tick − strike_frame，和收到那条 boss_strike 时记下的一样，进度条接着画，不从第 0 帧重播。
        static BossMirror BossFromSnapshot(BossJson j, long tick)
        {
            BossMirror b = new BossMirror { Hp = j.Hp, MaxHp = j.MaxHp, Pos = new Vector2(j.Pos.X, j.Pos.Y), Target = j.Target, Weak = j.Weak };
            if (j.Strike != null)
            {
                b.Strike = j.Strike;
                b.StrikeTick = tick - j.StrikeFrame;
            }
            AddSample(b.History, tick, b.Pos);
            return b;
        }

        static BossMirror NewBoss(int hp, int maxHp, long tick)
        {
            BossMirror b = new BossMirror { Hp = hp, MaxHp = maxHp, Pos = bossSpawnPos };
            AddSample(b.History, tick, b.Pos);
            return b;
        }

        static void AddSample(List<PosSample> history, long tick, Vector2 pos)
        {
            history.Add(new PosSample { Tick = tick, Pos = pos });
            if (history.Count > historyLimit)
            {
                history.RemoveAt(0);
            }
        }

        // pos：某位玩家这个 tick 移动后的位置。
        void OnPos(ServerMsg msg)
        {
            // 正常不会找不到：player_join 与 pos 走同一条有序的 send 通道，send 满了服务器踢人而不是丢消息。
            // 找不到说明哪里有 bug：报出来，不新建一个只有位置、hp 为 0 的假人把它藏起来。
            if (!Mirror.Players.TryGetValue(msg.PlayerId.Value, out PlayerMirror m))
            {
                Debug.LogWarning($"pos 来自镜像里没有的玩家 {msg.PlayerId.Value}");
                return;
            }
            m.Pos = new Vector2(msg.Pos.X, msg.Pos.Y);
            AddSample(m.History, msg.Tick.Value, m.Pos);
        }
    }
}
