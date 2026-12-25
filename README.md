# RelicRaid

RelicRaid 是一个支持单人挑战和双人匹配的实时 PvE 副本游戏。Unity 客户端上报操作，Go 服务端以 **24 tick/s** 推进战斗，判定命中、伤害与掉落。玩家可以翻滚躲避 Boss 攻击，团灭后投票重试，通关后各自领取三件遗物。

[快速启动](#快速启动) · [同机压测](#同机压测) · [架构与设计取舍](ARCHITECTURE.md)

## 核心设计

- **战斗与同步**：每个房间由一个 goroutine 串行更新状态。客户端预测本地移动并按服务端结果校正，对队友位置做插值；攻击和翻滚以服务端事件为准。
- **匹配与重连**：建房和匹配共用玩家占用记录，避免玩家在保留原席位的同时进入另一间房。重连使用原房间 ID，新连接接管旧席位。
- **慢连接隔离**：房间向每条连接的有界队列非阻塞广播。队列满时通过独立通道通知连接退出，房间不等待网络写入。
- **异步发奖**：数据库事务在房间循环外执行。MySQL 行锁保护玩家保底值，`(run_id, player_id)` 联合主键防止同一场战斗重复发奖。

## 快速启动

以下命令在仓库根目录开始执行，使用 Bash。需要 Go 1.27.1、MySQL、Redis 和 Unity Editor 6000.3.23f1。先启动本机 MySQL 和 Redis；普通模式连接 `localhost:6379` 的 Redis DB 0，不配置 Redis 密码。

### 1. 准备数据库

使用有建库、建表权限的本地账号执行一次。示例使用 MySQL 命令行客户端，按提示输入密码。

```bash
cd server
mysql -u root -p -e 'CREATE DATABASE IF NOT EXISTS relicraid CHARACTER SET utf8mb4;'
mysql -u root -p relicraid < db/schema.sql
```

为服务端准备一个可读写 `relicraid` 库的应用账号。连接串格式为 `用户名:密码@tcp(127.0.0.1:3306)/relicraid?parseTime=true`。使用普通库名，后缀 `_loadtest` 会切换到独立的本机压测端口。

### 2. 启动 Go 服务端

在同一终端执行，按提示输入完整连接串，输入内容不回显：

```bash
read -rs -p 'MySQL DSN: ' RELICRAID_DSN; printf '\n'
export RELICRAID_DSN
go run ./cmd/server
```

服务端启动时会检查 MySQL 和 Redis 是否可用。游戏接口监听 `:9000`，调试接口仅监听 `127.0.0.1:6060`。默认使用明文 HTTP/WS，仅适合隔离的本地开发环境，请勿直接暴露到公网。

### 3. 进入副本

1. 在 Unity Hub 中打开仓库的 `client/` 目录，加载 `Assets/Scenes/Main.unity`，点击 Play。默认连接 `ws://127.0.0.1:9000/ws`。
2. 点击 **Register** 注册，再点击 **Sign in** 登录。用户名为 1–15 位英文字母、数字或下划线；密码为 8–15 位可打印 ASCII 字符，至少含一个字母和一个数字。请使用专用测试密码。
3. 单人体验使用 `Session` 组件的 `Create` 模式。双人体验将编辑器中的 `Mode` 设为 `Match`，另启动一个带 `-mode match` 参数的客户端构建，分别登录两个账号。
4. 名单到齐后按 **E** 开战。**WASD** 移动，**鼠标左键** 攻击，**空格** 翻滚。团灭后按 **R** 投票重试，击败 Boss 后按 **E** 领奖。

要快速验证通关和领奖，可用 `RELICRAID_BOSS_HP=100 go run ./cmd/server` 代替默认启动命令。

## 同机压测

在 WSL 中同机运行服务端和 Go 机器人，使用预置账号、真实 HTTP 登录和 WebSocket 鉴权。登录并发 20，双人匹配，Boss HP 为 100。下表列出玩家占用机制调整后的五轮完整测试；第二轮 500 人复用第一轮的账号和服务端进程。

| 机器人数量 | 完成领奖 | 同时战斗峰值 | 攻击样本 | 攻击 P99（ms） | 领奖 P99（ms） |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 500 A | 500/500 | 500 | 4,553 | 42.42 | 56.38 |
| 500 B | 500/500 | 500 | 4,558 | 42.45 | 57.87 |
| 1,000 | 1,000/1,000 | 1,000 | 9,223 | 42.54 | 60.24 |
| 2,000 | 2,000/2,000 | 1,760 | 18,433 | 42.69 | 81.35 |
| 3,500 | 3,500/3,500 | 1,958 | 31,815 | 42.98 | 89.33 |

- 机器人收到属于自己的 `claimed` 且含三件遗物才计为完成。攻击延迟从发出 `attack` 到收到自身 `action`，不含渲染，也不是命中耗时。
- 机器人分批登录，未同步开战。**3,500 是该轮参与总数，1,958 是客户端观测到的同时战斗峰值**，不能据此推断持续并发容量或公网延迟。

## 代码导航

| 目录 | 内容 |
| --- | --- |
| [server/cmd/server](server/cmd/server) | HTTP 入口、WebSocket 连接、房间管理 |
| [server/internal](server/internal) | 认证、匹配、占用、战斗、掉落与结算 |
| [server/db](server/db) | MySQL 建表脚本 |
| [server/cmd/seed](server/cmd/seed) · [server/cmd/loadgen](server/cmd/loadgen) | 本地压测账号准备与机器人客户端 |
| [client/Assets/Scripts](client/Assets/Scripts) | Unity 网络会话、状态同步、输入与表现 |

在 `server/` 下执行 `go test ./...`。未设置 `RELICRAID_TEST_DSN` 时依赖 MySQL 测试库的用例会跳过。**集成测试会清表**，仅可使用库名以 `_test` 结尾的独立临时库，不要复用开发库或压测库。
