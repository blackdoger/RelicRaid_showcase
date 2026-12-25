using System;
using System.Collections.Concurrent;
using System.IO;
using System.Net.WebSockets;
using System.Text;
using System.Threading;
using System.Threading.Tasks;
using Newtonsoft.Json;

namespace RelicRaid.Net
{
    // NetClient 收到的一件事：要么是一条服务器消息，要么是"连接结束了"。
    // 两种放在同一个队列里，所以"结束"一定排在这条连接的所有消息之后（和服务器把断开当成一条 inbox 消息同理）。
    public sealed class NetEvent
    {
        // 非 null：一条服务器消息。null：连接已结束，这是这个 NetClient 的最后一个事件，下面几个字段才有意义。
        public readonly ServerMsg Msg;
        // 服务端 Close 帧的关闭码；未收到 Close 帧时记为 1006。
        public readonly int CloseCode;
        public readonly string CloseReason;
        // false = 从没连上（服务器没开、地址写错）。
        public readonly bool Connected;
        // true = 本地调用了 Close 或 Abort。
        public readonly bool ByClient;

        NetEvent(ServerMsg msg, int closeCode, string closeReason, bool connected, bool byClient)
        {
            Msg = msg;
            CloseCode = closeCode;
            CloseReason = closeReason;
            Connected = connected;
            ByClient = byClient;
        }

        internal static NetEvent Message(ServerMsg msg) => new NetEvent(msg, 0, null, true, false);
        internal static NetEvent Closed(int code, string reason, bool connected, bool byClient) =>
            new NetEvent(null, code, reason, connected, byClient);
    }

    // 一个 NetClient 对应一条 WebSocket 连接，只负责收发，不懂游戏规则。
    //
    // 线程：两个后台循环，和 Unity 主线程只通过两个队列打交道（与服务器的读 G / 连接 G 同一思路）：
    //   - 接收循环：拼完整条消息、解析 JSON、放进 inbox；应用 ping 在这里直接回 pong，不经过主线程，
    //     所以主线程卡顿或切出窗口都不影响心跳。
    //   - 发送循环：outbox 的唯一读者，也是这条连接唯一调用 SendAsync / CloseOutputAsync 的地方
    //     （ClientWebSocket 同一时刻只允许一个发送操作，关闭帧也算发送）。
    // 主线程只调用 Send / TryReceive / Close / Abort，这四个都不阻塞。
    //
    // 用法（Session 在主线程里）：
    //   net = NetClient.Connect(url, playerId, token, ClientMsg.Create());
    //   每帧 while (net.TryReceive(out var ev)) { ev.Msg != null 就处理消息，否则按 ev.CloseCode 决定要不要重连 }
    //   重连 = 丢掉旧的 NetClient，新建一个：NetClient.Connect(url, playerId, token, ClientMsg.Join(roomId))。
    //   ClientWebSocket 关掉后不能再连，所以一个 NetClient 只用一次。
    public sealed class NetClient
    {
        // 服务器回 Close 帧的最长等待。服务器自己踢人时等 Close 帧写出也是 1 秒。
        const int closeTimeoutMs = 1000;
        const string pongJson = "{\"type\":\"pong\"}";
        // RFC 6455 保留的两个码，不会出现在线上，只用来报告：1005 = Close 帧里没带码，1006 = 没收到 Close 帧就断了。
        public const int CloseNoStatus = 1005;
        public const int CloseAbnormal = 1006;

        static readonly JsonSerializerSettings jsonSettings = new JsonSerializerSettings
        {
            NullValueHandling = NullValueHandling.Ignore,
        };

        // 后台线程上的警告从这里输出。NetClient 不引用 UnityEngine（可以在控制台程序里单独测试），
        // 由 Unity 那边设成 Debug.LogWarning（Unity 的 Debug.Log 系列可以在任何线程调用）。
        public static Action<string> Log = _ => { };

        readonly ClientWebSocket ws = new ClientWebSocket();
        // 取消它就叫停两个循环并断开连接：Abort 立刻取消，Close 在等待超时后取消。
        readonly CancellationTokenSource cts = new CancellationTokenSource();

        // 最近一次收到任何帧（含应用 ping）的时刻，UTC ticks；还没收到过就是开始连接的时刻。接收循环写、主线程读。
        // Session 用它判断连接是不是已经死了：网断了、TCP 没收到 FIN / RST 时，接收循环会一直等下去，不会自己结束。
        long lastReceivedTicks = DateTime.UtcNow.Ticks;
        public DateTime LastReceived => new DateTime(Interlocked.Read(ref lastReceivedTicks), DateTimeKind.Utc);

        readonly ConcurrentQueue<NetEvent> inbox = new ConcurrentQueue<NetEvent>();
        // 元素是要发的 JSON；null 表示"发关闭帧"，发送循环发完它就退出。
        readonly ConcurrentQueue<string> outbox = new ConcurrentQueue<string>();
        // 放一条就 Release 一次，发送循环每 WaitAsync 成功一次就取一条（Unity 里没有 System.Threading.Channels）。
        readonly SemaphoreSlim outSignal = new SemaphoreSlim(0);

        // 0 → 1 之后 Send 不再入队。用 Interlocked 读写：主线程写，后台线程读。
        int closing;
        // 发送失败的原因，留给"连接结束"事件；只由发送循环写，接收循环结束后才读。
        string sendError;

        NetClient() { }

        // first 是首条消息（create / join / match）。
        // 它在连接建立之前就进 outbox：连接的这段时间里 Update 照样在跑，如果这时就按了 WASD，
        // move 不能排到它前面。
        public static NetClient Connect(string url, long playerId, string token, ClientMsg first)
        {
            var c = new NetClient();
            c.ws.Options.SetRequestHeader("X-Player-ID", playerId.ToString(System.Globalization.CultureInfo.InvariantCulture));
            c.ws.Options.SetRequestHeader("Authorization", "Bearer " + token);
            c.Send(first);
            // Task.Run：Run 及其所有 await 之后的代码都在线程池上跑，不会回到 Unity 主线程。
            _ = Task.Run(() => c.Run(new Uri(url)));
            return c;
        }

        // 任何线程都能调用。Close / Abort 之后调用直接丢弃。
        public void Send(ClientMsg msg)
        {
            if (Volatile.Read(ref closing) != 0)
            {
                return;
            }
            Enqueue(JsonConvert.SerializeObject(msg, jsonSettings));
        }

        // 主线程每帧调用，取到 false 为止。
        public bool TryReceive(out NetEvent ev) => inbox.TryDequeue(out ev);

        // 正常关闭：排在已入队的消息后面发 Close 帧（1000），等服务器回 Close 帧，最多等 1 秒，到点强行断开。
        // 服务器把它和掉线同样处理（保留席位 3 分钟）；回大厅、退出游戏时用。
        public void Close()
        {
            if (Interlocked.Exchange(ref closing, 1) != 0)
            {
                return;
            }
            outbox.Enqueue(null);
            outSignal.Release();
            cts.CancelAfter(closeTimeoutMs);
        }

        // 立刻断开，不发 Close 帧，服务器看到的是 1006 掉线。退出 Play Mode（OnDestroy）时用：
        // 后台任务不会因为退出 Play Mode 自动停，不叫停它们就会一直连着。
        public void Abort()
        {
            Interlocked.Exchange(ref closing, 1);
            cts.Cancel();
        }

#if UNITY_EDITOR || DEVELOPMENT_BUILD
        // 只断传输层，不设置 closing，让接收循环按真实掉线报告异常关闭。
        public void SimulateNetworkLoss()
        {
            if (Volatile.Read(ref closing) == 0)
                ws.Abort();
        }
#endif

        void Enqueue(string json)
        {
            outbox.Enqueue(json);
            outSignal.Release();
        }

        // 一条连接的完整生命周期。不管怎么结束，最后都恰好放一个"连接结束"事件。
        async Task Run(Uri uri)
        {
            bool connected = false;
            int code = CloseAbnormal;
            string reason = null;
            try
            {
                await ws.ConnectAsync(uri, cts.Token);
                connected = true;
                _ = SendLoop();
                (code, reason) = await ReceiveLoop();
            }
            catch (OperationCanceledException)
            {
                reason = "本地断开";
            }
            catch (Exception e)
            {
                // 连不上、对端没发 Close 帧就断了（网络中断、心跳超时、停服）、发送失败后被 Abort，都走到这里。
                reason = sendError ?? e.Message;
            }
            finally
            {
                cts.Cancel(); // 叫停发送循环
                ws.Abort();
                ws.Dispose();
                inbox.Enqueue(NetEvent.Closed(code, reason, connected, Volatile.Read(ref closing) != 0));
            }
        }

        async Task SendLoop()
        {
            try
            {
                while (true)
                {
                    await outSignal.WaitAsync(cts.Token);
                    outbox.TryDequeue(out string json);
                    if (json == null)
                    {
                        await ws.CloseOutputAsync(WebSocketCloseStatus.NormalClosure, "", cts.Token);
                        return; // 关闭帧之后不能再发任何东西
                    }
                    byte[] bytes = Encoding.UTF8.GetBytes(json);
                    await ws.SendAsync(new ArraySegment<byte>(bytes), WebSocketMessageType.Text, true, cts.Token);
                }
            }
            catch (OperationCanceledException) { }
            catch (Exception e)
            {
                // 发不出去说明连接已经坏了：断开，让接收循环结束并报告。
                sendError = $"发送失败：{e.Message}";
                ws.Abort();
            }
        }

        // 正常结束返回服务器 Close 帧里的关闭码和原因；连接出错时抛异常，由 Run 处理。
        async Task<(int, string)> ReceiveLoop()
        {
            var buf = new byte[4096];
            var ms = new MemoryStream();
            while (true)
            {
                WebSocketReceiveResult r = await ws.ReceiveAsync(new ArraySegment<byte>(buf), cts.Token);
                Interlocked.Exchange(ref lastReceivedTicks, DateTime.UtcNow.Ticks);
                if (r.MessageType == WebSocketMessageType.Close)
                {
                    // 两种情况：①服务器先发（踢人，4001–4005 等）②我们先发（Close），这是服务器的回应。
                    // ①按规范应回一个 Close 帧，这里不回：服务器发完 Close 帧不等回应就关 TCP，
                    // 而且回 Close 帧要走发送循环（同一时刻只能有一个发送操作），等它反而拖慢报告。
                    return ((int?)r.CloseStatus ?? CloseNoStatus, r.CloseStatusDescription);
                }
                // 先按字节拼完整条消息再解码，避免一个汉字的 UTF-8 字节被切在两段中间。
                ms.Write(buf, 0, r.Count);
                if (!r.EndOfMessage)
                {
                    continue;
                }
                string json = Encoding.UTF8.GetString(ms.GetBuffer(), 0, (int)ms.Length);
                ms.SetLength(0);

                ServerMsg m;
                try
                {
                    m = JsonConvert.DeserializeObject<ServerMsg>(json);
                }
                catch (JsonException e)
                {
                    Log($"解析失败，丢弃：{json}（{e.Message}）");
                    continue;
                }
                if (m == null || m.Type == null)
                {
                    Log($"没有 type，丢弃：{json}");
                    continue;
                }
                if (m.Type == "ping")
                {
                    Enqueue(pongJson);
                    continue;
                }
                inbox.Enqueue(NetEvent.Message(m));
            }
        }
    }
}
