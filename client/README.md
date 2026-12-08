# tcp-transfor client 使用文档

client 跑在「有你想要访问的服务」的那台机器上（内网机、家里的电脑、公司服务器都行）。
它主动连到公网的 server，并把 server 上的一组端口「映射」回自己本机能访问的地址：

```
用户 ── TCP ──▶ server:server-port ── 隧道 ──▶ client ── TCP ──▶ local-host:local-port
```

- 只有 client 需要能连 server（出站），server 不需要能连 client —— 所以内网机 / NAT 后面 / 没有公网 IP 的机器都能用。
- 只转发 TCP，不支持 UDP。
- **没有任何认证**：谁知道 server 的端口和客户端名就能接上来。不要把 server 端口裸奔在公网（见文末「安全」）。

---

## 1. 编译

```bash
# 本机（按当前系统）
go build -o client ./client

# Linux 服务器 / 内网机（静态、不依赖 libc）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o client ./client

# Windows
GOOS=windows GOARCH=amd64 go build -o client.exe ./client
```

产物是单文件，部署时只需要它 + 一份 `config.toml`。

---

## 2. 最快上手

1. 在 client 二进制**同目录**放 `config.toml`：

```toml
[server]
host = "1.2.3.4:38080"        # server 的地址和端口（server 端 config.toml 的 port）

[client]
name = "home-pc"              # 全局唯一的客户端名

[[map]]
local-port = 9090             # 本机要暴露的服务端口
server-port = 9091            # server 上对外监听的端口
```

2. 启动：

```bash
./client
```

3. 看到这三行就算连上了：

```
config loaded
Sent hello message to server
success establish connection with server
```

4. 从任何能访问 server 的机器访问 `server:9091`，流量就会到这台机器的 `127.0.0.1:9090`。

---

## 3. 配置说明

客户端**没有命令行参数**，所有配置都来自 `config.toml`。

### 配置文件的查找顺序

1. 启动目录下的 `./config.toml`（**优先**）
2. `../client/config.toml`（仓库布局下用）
3. 都没有 → 进程直接退出：`load client config failed: config.toml not found`

启动目录决定读哪份配置。用 systemd / 开机自启时要确认 `WorkingDirectory`，否则容易改了一份配置、跑的是另一份。

### 字段

| 字段 | 必填 | 含义 |
|---|---|---|
| `[server] host` | 是 | server 地址，`ip:port` 或 `域名:port`。必须是 `host:port` 两段，缺端口会报 `Failed to parse server port` |
| `[client] name` | 是 | 客户端名，**全局唯一**（server 用它做注册表键） |
| `[[map]] local-port` | 是 | 本机上要被转发的目标端口 |
| `[[map]] server-port` | 是 | server 上对外监听的端口，**在所有客户端之间唯一** |
| `[[map]] local-host` | 否 | 目标地址，留空 = `127.0.0.1`。填内网 IP / 另一台机器，就转发到那台机器（由 client 自己拨号，所以填 client 能访问到的地址） |

### 多条映射

`[[map]]` 可以写多个，一个 client 同时暴露多组端口：

```toml
[server]
host = "1.2.3.4:38080"

[client]
name = "home-pc"

# 本机 web 服务 -> server:9091
[[map]]
local-port = 9090
server-port = 9091

# 本机 SSH -> server:30022
[[map]]
local-port = 22
server-port = 30022

# 同一网段的另一台机器 -> server:15432
[[map]]
local-host = "192.168.1.50"
local-port = 5432
server-port = 15432
```

server 侧会在自己的 `0.0.0.0:server-port` 上监听；能不能从公网访问由 server 的防火墙 / 云安全组决定，与 client 无关。

---

## 4. 运行行为

- **断线自动重连**：主连接断开后等 2 秒重连，无限重试，进程不会因为连不上 server 而退出。server 没起时日志会持续刷 `Failed to create main connection to server`，属正常。
- **重连会重建所有映射端口**：断言一次「主连接是整条隧道的地基」——主连接断，所有 `server-port` 立刻消失，重连成功后重新监听。
- **心跳**：server 每 2 秒发一次 `ping`，client 在主循环回 `pong`；15 秒收不到就判定这条隧道死亡并释放它占用的 `name` 和 `server-port`。
- **日志**：同时写 stdout 和启动目录下的 `sys.log`（追加）。没有自动轮转，长期跑要配 logrotate 或定期清。
- **调试端口**：client 会额外监听 `localhost:6061`，可直接抓 goroutine / CPU：

```bash
go tool pprof http://localhost:6061/debug/pprof/goroutine
curl http://localhost:6061/debug/pprof/  # 看有哪些端点
```

### 一次端口转发的完整流程

排查时对着这几步看日志，能定位卡在哪一环：

1. 用户连上 `server:server-port` → server 日志 `New client conn ...`（子连接）/ `get sub conn`。
2. server 通过主连接发 `new-conn-request` → client 日志 `Received new connection request from server`。
3. client 拨 `local-host:local-port`（超时 4s）。失败就回 500，server 立刻关掉用户连接并打 `Failed to get new conn to client`。
4. client 回 `new-conn-request-ack`，再新建一条到 server 的子连接，握 `type=sub` 的 hello。
5. server 发 `sub-conn-ready` → client 日志 `ready to transfor data <id>`，开始双向转发。
6. 任一方向关闭，两条连接一起释放。

### 相关超时

| 位置 | 值 | 含义 |
|---|---|---|
| client → server 拨号 | 10s | 连 server 的上限 |
| client → 本地目标拨号 | 4s | 必须小于 server 等 ack 的 20s，失败要尽快报给 server |
| client 等 `sub-conn-ready` | 10s | server 放弃了这条连接就不再等 |
| client 等 hello 应答 | 15s | server 不回应就断开重连，不会卡在握手 |
| **client 主连接读空闲** | **30s** | server 每 2s 一个 ping；超过 30s 一个字节都没收到 = 链路被静默丢弃，主动断开重连 |
| client 主连接写 | 5s | 写不出去立即关连接触发重连，不堵在发送队列里 |
| server 发 ping 间隔 | 2s | |
| server 等 pong | 15s | 超时即判死整条隧道 |
| server 等 ack | 20s | 给 client 拨本地端口留的余量 |
| server 等子连接就绪 | 20s | |
| server 主连接写 | 3s | 客户端已不通时不会堵住 ckmu（否则心跳会停）；心跳按 lastPong 时间判活，各客户端并发发送 |

主连接读空闲这一条是「假死」的解药：如果链路在中间被静默丢弃（NAT/conntrack 过期、
路由黑洞），本地 socket 既不会 EOF 也不会报错，读会永远卡住。没有 deadline 时客户端
会一直挂着——不回应 ping、不重连、也不退出，服务端在 15 秒后把它清理掉，站点就一直
502 到人工重启。现在 30 秒无数据就自己断开重连。

---

## 5. 常驻运行

### Linux（systemd）

```ini
# /etc/systemd/system/tcp-transfor-client.service
[Unit]
Description=tcp-transfor client
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=/opt/tcp-transfor
ExecStart=/opt/tcp-transfor/client
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
```

```bash
systemctl daemon-reload && systemctl enable --now tcp-transfor-client
journalctl -u tcp-transfor-client -f
```

`WorkingDirectory` 必须指向放了 `config.toml` 的目录。

### Windows

任务计划程序「开机启动」跑 `client.exe`，「起始于」填二进制所在目录；或用 nssm 注册成服务。

### Docker

```bash
docker run -d --name tcp-client --restart=always \
  --network host \
  -v /opt/tcp-transfor/config.toml:/app/config.toml:ro \
  -w /app <image>
```

容器里转发「本机端口」时注意：容器内的 `127.0.0.1` 是容器自己，要转发宿主机服务得用 `--network host` 或把 `local-host` 写成 `host.docker.internal` / 宿主机内网 IP。

---

## 6. 查看在线状态

在 server 机器上（或 SSH 转发 server 的 `ui-port`）看当前有哪些客户端、映射了什么：

```bash
./server clients
./server clients -json
```

```
服务端口: 38080
在线客户端: 1

CLIENT     REMOTE           LISTEN  ->  LOCAL-TARGET
home-pc    1.2.3.4:51234    :9091   ->  127.0.0.1:9090
                            :30022  ->  127.0.0.1:22
```

只有握手成功、且没被心跳判死的客户端才会出现；客户端掉线后 15 秒量级内从这里消失。

server 侧还可以直接把人踢下线（`server kick <name>`，默认同时拉黑，`server unban <name>` 解除），
详见根目录 README 的「踢人下线（server kick）」。

---

## 7. 常见问题

**客户端只打 `Failed to say hello to server: Client name already exists`**

同名客户端已经在 server 上注册了。常见原因：另一个机器 / 另一个终端用了同一个 `name`，或上一份进程没退干净。等 15 秒心跳超时让它消失，或者给这台机器换个 `name`。

**`server port: 9091 already exists`**

这个 `server-port` 被**别的客户端**占了（跨客户端唯一）。换一个端口，或先把占用的那个客户端停掉。

**`listen on client map port failed: ... bind: address already in use`**

端口在 server 机器上被别的进程占了，也可能是 server 自己的监听端口（`port` / `ui-port`），或者同一份配置里两个 `[[map]]` 写了相同的 `server-port`。

**启动后一直重连，日志刷 `Failed to create main connection to server`**

client 连不到 server：`host` 写错、server 没起、云安全组没放行（表现为 dial timeout）、或本机出网被限。先在 client 机器上 `nc -vz <host> <port>` 确认。

**连上 `server-port` 立刻断/超时**

- 立刻断、server 日志有 `Failed to get new conn to client` → 本地目标没起或 `local-port`/`local-host` 写错；client 日志里会有 `failed to create local connection`。
- 从外部连超时、server 本地 curl 通 → 云安全组 / 防火墙没放行 `server-port`。server 是 `0.0.0.0` 监听，可达性只由网络策略决定。

**偶发整条隧道掉十几秒（所有端口一起断）**

旧版本会把 `new-conn-request` 的处理（拨本地 + 建子连接，最坏耗 10 几秒）放在主循环里同步做，期间心跳 ping 得不到应答，server 直接判死。当前版本已改成独立 goroutine 处理。如果还遇到，看 client 日志里 `Received new connection request from server` 之后是否有大段空档。

**日志出现 `client is banned by server admin`**

这台客户端被管理员用 `server kick` 踢下线并加入了黑名单：等封禁到期，或让管理员
`server unban <name>`。协议没有身份认证，所以换个 `name` 也能重新连上——黑名单只是
管理手段，不是安全边界。

**同一个 name 只能有一个客户端**

在两个对端看到 `Client name already exists` 时，常见原因是另一台机器用了同名 `name`，
或者上一份进程还没退干净（旧会话要等心跳超时 15 秒才释放）。

**跑着跑着就"假死"：不再响应、日志一行不写、也不重连**

典型现场：服务端日志 `client xxx disconnected: ping timeout` 并清理了所有映射端口，
客户端最后一条日志停在十几个小时前，之后既没有报错也没有重连尝试。

原因：链路被中间设备（NAT/conntrack 过期、云厂商侧会话回收、路由黑洞）静默丢弃，
本地 socket 收不到 FIN/RST，read 会一直阻塞。旧版本没有读超时，读循环就永远卡在那里。

现在客户端主连接有 30s 读空闲上限（服务端每 2s 一个 ping），超时会打一行
`主连接 30s 内没有收到 server 的任何数据（ping 全丢），判定链路已死，断开重连`，
然后 2 秒后自动重连。看到这行说明自愈生效；如果频繁出现，说明到 server 的网络确实在抖，
该查云安全组/运营商链路，或改用健康检查在外部兜底重启。

**一个端口只能给一个客户端**

`server-port` 是全局唯一的。要多个客户端都能被访问，就用不同端口。

---

## 8. 安全

- 协议**没有认证、没有加密**。任何能连到 server `port` 的人都可以：
  - 用一个 `name` 注册，占掉 `server-port`；
  - 抢在真客户端前面占用它的名字（表现为真客户端收到 `Client name already exists`）。
- 因此：server 端口不要直接暴露公网。用安全组限制来源 IP，或把 server 只监听内网 / SSH 端口转发，必要时在 server 前面加一层 TLS 隧道。
- 隧道内的流量对中间人可见，明文协议（HTTP、Redis、MySQL 非 SSL 等）建议在应用层自己加密。
