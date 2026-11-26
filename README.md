# tcp-transfor
tcp transfor by golang
transfor local port to remote 

## warning
Just an open-source software, please use it legally.

## 文档

- client 使用文档：[client/README.md](client/README.md) —— 编译、config.toml 全字段、运行行为与超时、常驻部署、故障排查、安全提醒。
- server 踢人下线：见下面「踢人下线（server kick）」。

## 查看在线客户端（server clients）

server 启动时会额外监听一个只读状态接口 `127.0.0.1:38081`，用 `clients` 子命令可以查看当前在线的客户端和端口映射情况。

```bash
./server clients          # 表格输出
./server clients -json    # 原始 JSON，方便 jq 处理
./server clients -addr 127.0.0.1:38081   # 指定状态接口地址
```

输出示例：

```
服务端口: 38080
在线客户端: 1

CLIENT     REMOTE           LISTEN  ->  LOCAL-TARGET
ubuntu223  1.2.3.4:51234    :9091   ->  127.0.0.1:9090
                            :30022  ->  10.0.0.5:22
```

- `CLIENT` / `REMOTE`：客户端名称（config.toml 里的 `name`，全局唯一）和它的主连接来源地址
- `LISTEN`：服务端为该客户端监听的端口（hello 消息里的 `server-port`）
- `LOCAL-TARGET`：客户端本地目标地址（`local-host:local-port`，`local-host` 留空即 127.0.0.1）
- 一个客户端有多条 `[[map]]` 时，第一个映射行显示名称，其余行缩进对齐

只显示已经完成 hello 握手、且还没被心跳判死的客户端；客户端掉线后会在心跳超时（`pongTimeout`，15s 量级）内从这里消失。

状态接口只绑定回环地址，不需要在云安全组放通。想在本地机器上看远程 server 的情况，用 SSH 转发即可：

```bash
ssh -L 38081:127.0.0.1:38081 user@server
# 另开一个终端，-addr 指定本地转发端口（给了 -addr 就不读 config.toml）
./server clients -addr 127.0.0.1:38081
```

接口端口可以在 `server/config.toml` 里改：

```toml
ui-port = 38081
```

## 踢人下线（server kick）

把一个客户端立刻踢下线。命令走的是同一个只读接口所在的回环端口（`ui-port`），
所以远程操作同样用 SSH 转发即可。

```bash
./server kick <name>              # 踢下线 + 加入黑名单（永久），重连会被拒绝
./server kick -for 30m <name>     # 踢下线 + 封禁 30 分钟，到期自动解封
./server kick -soft <name>        # 只断开当前会话，不封禁（客户端约 2 秒后自动重连）
./server unban <name>             # 解除封禁，客户端约 2 秒后自动恢复

./server kick -addr 127.0.0.1:38081 <name>   # 指定接口地址（SSH 转发场景）
```

为什么默认要封禁：client 断开后会**每 2 秒无限重连**，只断连接的话 2 秒后它自己
就回来了。`-soft` 适合清掉卡死的会话（例如端口/名字被僵尸会话占着），
想真正让人下线就必须用默认的封禁。

行为说明：

- 踢的时候会先给客户端发一条 `{"type":"kick"}` 命令（客户端目前只会记一行日志），
  再关闭主连接和该客户端名下**所有已建立的子连接**，同时释放它占用的所有
  `server-port`。
- 被封禁的客户端重连时收到 `{"code":403,"msg":"client is banned by server admin ..."}`，
  客户端日志里会看到具体原因（永久封禁还是到某个时间）。
- 封禁期间它的每次重连只在 server 日志里留一行（每客户端每分钟最多一条），不会刷爆
  `sys.log`。
- 客户端不在线也可以直接 `kick`，等于提前拉黑（等它下次上线就被拒）。
- 黑名单**只存在内存里**，重启 server 后失效（此时客户端本来也会重连回来）。
- `server clients` 会把黑名单一起列出来：

```text
服务端口: 38080
在线客户端: 1

CLIENT    REMOTE           LISTEN  ->  LOCAL-TARGET
ubuntu223 1.2.3.4:51234    :9091   ->  127.0.0.1:9090

黑名单（server unban <name> 解除）: 1
NAME      UNTIL                      REMAINING
old-box   2026-11-26T14:10:00+08:00  28m13s
```

接口本身（`POST /api/kick`、`POST /api/unban`）要求 `Content-Type: application/json`，
只监听 `127.0.0.1`，不接受跨域：本机浏览器里的网页无法借 CSRF 踢你的客户端。

