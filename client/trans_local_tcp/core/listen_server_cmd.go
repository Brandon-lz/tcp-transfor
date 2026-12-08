package core

import (
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"time"

	"github.com/Brandon-lz/tcp-transfor/client/config"
	"github.com/Brandon-lz/tcp-transfor/common"
	"github.com/Brandon-lz/tcp-transfor/utils"
)

const (
	// localDialTimeout 拨本地端口的上限。它要明显小于 server 侧等 ack 的超时（20s），
	// 这样本地连不上时 server 能立刻收到 500 而不是干等。
	localDialTimeout = 4 * time.Second

	// subConnReadyTimeout 等 server 回 sub-conn-ready 的上限。server 若已放弃这条用户
	// 连接（比如它那边的等待超时了），本地连接和子连接不能一直挂着。
	subConnReadyTimeout = 10 * time.Second
)

// 主连接的空闲/写入超时。做成变量是为了测试里能改小。
var (
	// mainReadTimeout：server 每 2s 发一个 ping。主连接上超过这个时间一个字节都没收到，
	// 说明链路已被中间设备静默丢弃（NAT/conntrack 过期、黑洞路由）：本地 socket 既不会
	// EOF 也不会报错，读会永远卡住。这种情况下客户端既不回 ping 也不重连，整条隧道
	// 就"假死"到人工重启（线上出现过：服务端 14:07 判 ping timeout 清理端口，
	// 客户端日志从 14:06 起再无一行，两天没人发现站点 502）。
	// 30s ≈ 连续丢 15 个 ping，足以区分"链路死了"和"偶尔卡一下"。
	mainReadTimeout = 30 * time.Second

	// mainWriteTimeout：主连接的写上限。往已经不通的 socket 写会一直堵在内核发送队列，
	// 而这条连接的写锁被 ping 应答共用——一次卡住的写就能让整个读命令循环停在 send 上，
	// 表现同样是"不响应 ping 也不重连"。
	mainWriteTimeout = 5 * time.Second
)


// dialLocalPort 拨通"映射到本机"的目标端口。抽成变量是为了测试里能替换成慢拨号，
// 用来验证读命令循环不会被新建连接的处理过程堵住。
var dialLocalPort = CreateNewConnToRemotePortTimeout

type readyEntry struct {
	ch chan struct{} // 收到 server 的 sub-conn-ready 信号后关闭
}

// serverCmdHandler 管理"已发出 new-conn-request、等待 server 确认 ready"的连接
// entries 由自身的 mu 保护，主循环与转发 goroutine 并发安全
type serverCmdHandler struct {
	mu      sync.Mutex
	entries map[int]*readyEntry
}

func newServerCmdHandler() *serverCmdHandler {
	return &serverCmdHandler{entries: make(map[int]*readyEntry)}
}

func (h *serverCmdHandler) add(connId int) *readyEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := &readyEntry{ch: make(chan struct{})}
	h.entries[connId] = e
	return e
}

// markReady 关闭 ch（重复通知安全）
func (h *serverCmdHandler) markReady(connId int) {
	e := h.get(connId)
	if e == nil {
		return // 已清理，忽略
	}
	select {
	case <-e.ch:
		// 已关闭
	default:
		close(e.ch)
	}
}

func (h *serverCmdHandler) get(connId int) *readyEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.entries[connId]
}

func (h *serverCmdHandler) remove(connId int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.entries, connId)
}

// mainConnSender 串行化主连接上的写入。
// 读命令循环（回 pong）和新建连接的处理（回 ack）现在来自不同 goroutine，
// 共用同一条连接写就必须互斥，否则两条命令的字节会在连接上交错、互相污染。
// 每次写都带写超时：链路被静默丢弃时裸写会一直堵在内核发送队列里，
// 把持有这把锁的 ping 应答一起拖死。
type mainConnSender struct {
	mu     sync.Mutex
	conn   net.Conn
	closed bool
}

func (s *mainConnSender) send(b []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fmt.Errorf("main conn already closed")
	}
	if err := s.conn.SetWriteDeadline(time.Now().Add(mainWriteTimeout)); err != nil {
		return err
	}
	err := common.SendCmd(s.conn, b)
	_ = s.conn.SetWriteDeadline(time.Time{})
	if err != nil {
		// 写不出去说明链路已经不通：直接关连接，让读循环立刻退出、触发重连，
		// 而不是在这里无限等一个永远不会成功的写
		s.closed = true
		_ = s.conn.Close()
	}
	return err
}

// isTimeoutErr 判断错误是不是本地 deadline 触发的超时
func isTimeoutErr(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) {
		return ne.Timeout()
	}
	return false
}

// ListenServerCmd 主循环：读取 server 下发的命令并处理（阻塞直到断开）
// lr 与 hello 握手复用同一个 LineReader，避免预读字节丢失
func ListenServerCmd(conn net.Conn, lr *common.LineReader) {
	defer utils.RecoverAndLog(func(err error) {
		log.Printf("Error occurred in ListenServerCmd: %v\n", utils.WrapErrorLocation(err))
	})

	serverConn := common.NewConnSocketWithReader(conn, lr)
	sender := &mainConnSender{conn: conn}
	h := newServerCmdHandler()

	for {
		// 每次读之前都设一个 deadline：server 每 2s 会发 ping，超过 mainReadTimeout
		// 一个字节都没收到就说明链路已经死了（黑洞/NAT 过期），本地 socket 不会报错，
		// 只能靠这个 deadline 把读摘出来，再关连接触发重连。
		if err := conn.SetReadDeadline(time.Now().Add(mainReadTimeout)); err != nil {
			log.Printf("Failed to set read deadline: %v\n", err)
			return
		}
		msgdata, err := serverConn.RecvLine()
		if err != nil {
			if isTimeoutErr(err) {
				log.Printf("主连接 %s 内没有收到 server 的任何数据（ping 全丢），判定链路已死，断开重连\n", mainReadTimeout)
			} else {
				log.Printf("Failed to communicate with server: %v\n", utils.WrapErrorLocation(err))
			}
			// 关闭连接：可能还有 goroutine 卡在这条连接的写上，一起唤醒
			_ = conn.Close()
			return
		}

		cmd, err := utils.DeSerializeData(msgdata, &common.ServerCmd{})
		if err != nil {
			log.Println("Failed to deserialize server command: ", err)
			continue
		}
		fmt.Println("new command received from server: ", utils.PrintDataAsJson(cmd))
		switch cmd.Type {
		case "ping":
			err = sender.send([]byte("pong"))
			if err != nil {
				log.Println("Failed to send pong to server: ", err)
				return
			}
		case "new-conn-request":
			log.Println("Received new connection request from server")
			newcmd, err := utils.DeSerializeData(cmd.Data, &common.NewConnCreateRequestMessage{})
			if err != nil {
				log.Println("failed to deserialize new connection request message: ", err)
				continue
			}
			// 关键：新建连接的处理必须丢到独立 goroutine。
			// 它内部要拨本地目标端口、还要再拨一次 server 建子连接，两者都可能耗到
			// 各自超时上限（本机不可达时净耗几秒到十几秒）。如果在这里同步处理，
			// 这段时间的 ping 全部得不到应答，server 的心跳超时就会把整条主连接判死，
			// 所有映射端口跟着一起消失（线上表现为整条隧道掉线十几秒）。
			go handleNewConnRequest(sender, h, cmd.Id, newcmd)
		case "sub-conn-ready":
			id, isId := cmd.Data.(float64)
			if !isId {
				log.Println("invalid sub-conn-ready data:", cmd.Data)
				continue
			}
			h.markReady(int(id))
		default:
			log.Println("Unknown command received from server", cmd.Type)
		}
	}
}

// handleNewConnRequest 处理一条 new-conn-request：拨本地目标 -> 回 ack -> 建子连接
// -> 等 server 的 sub-conn-ready -> 开始双向转发。全程在独立 goroutine 里跑。
func handleNewConnRequest(sender *mainConnSender, h *serverCmdHandler, cmdId int, newcmd common.NewConnCreateRequestMessage) {
	defer utils.RecoverAndLog()

	ip := "127.0.0.1"
	if newcmd.LocalHost != "" {
		ip = newcmd.LocalHost
	}
	// 先拨本地端口，再把结果回给 server：本地连不上时 server 立刻收到 500，
	// 不用像旧实现那样把失败推给子连接、靠 server 侧超时兜底
	localConn, err := dialLocalPort(ip, newcmd.LocalPort, localDialTimeout)
	if err != nil {
		log.Println("failed to create local connection: ", utils.WrapErrorLocation(err))
		if serr := sender.send(utils.SerilizeData(common.ResponseToServer{
			Id:   cmdId,
			Code: 500,
			Msg:  fmt.Sprintf("Failed to create local connection:%d", newcmd.LocalPort),
		})); serr != nil {
			log.Println("failed to send ack to server", utils.WrapErrorLocation(serr))
		}
		return
	}

	// ack to server（带上 conn-id：server 侧读取已异步化，靠 id 把并发请求的应答匹配回去）
	if err := sender.send(utils.SerilizeData(common.ResponseToServer{
		Id:   cmdId,
		Code: 200,
		Msg:  "new-conn-request-ack",
	})); err != nil {
		log.Println("failed to send new-conn-request-ack to server", utils.WrapErrorLocation(err))
		localConn.Close()
		return
	}

	newServerSubConn, err := CreateNewConnToServer()
	if err != nil {
		log.Println("failed to create new connection to server: ", err)
		localConn.Close()
		return
	}

	hello := common.HelloMessage{Type: "sub", ConnId: newcmd.ConnId}
	hello.Client.Name = config.Config.Client.Name
	if err := common.SendCmd(newServerSubConn, utils.SerilizeData(hello)); err != nil { // hello to server
		log.Println("fail to hello to server")
		newServerSubConn.Close()
		localConn.Close()
		return
	}
	ok, err := common.ReadCmd(newServerSubConn) // receive "ok"
	if err != nil {
		log.Println("fail to ack new conn from server")
		newServerSubConn.Close()
		localConn.Close()
		return
	}
	if string(ok) != "ok" {
		utils.PrintDataAsJson("fail to ack new conn from server:" + string(ok))
		newServerSubConn.Close()
		localConn.Close()
		return
	}
	utils.PrintDataAsJson(fmt.Sprintf("success new sub connection to server: %d", hello.ConnId))

	entry := h.add(newcmd.ConnId)
	if err := common.SendCmd(newServerSubConn, []byte("ready")); err != nil {
		log.Println("fail to send ready to server")
		newServerSubConn.Close()
		localConn.Close()
		h.remove(newcmd.ConnId)
		return
	}
	// 等 server 确认双向 ready 后开始转发（替代原来并发不安全的 map 信号）。
	// 带超时：server 若已放弃这条用户连接就不会再发 sub-conn-ready，
	// 无限等待的话本地连接和子连接会一直挂着。
	go func(connId int, lc net.Conn, sc net.Conn, e *readyEntry) {
		defer utils.RecoverAndLog()
		select {
		case <-e.ch:
		case <-time.After(subConnReadyTimeout):
			utils.PrintDataAsJson(fmt.Sprintf("timeout waiting sub-conn-ready from server, close sub conn %d", connId))
			h.remove(connId)
			lc.Close()
			sc.Close()
			return
		}
		utils.PrintDataAsJson(fmt.Sprintf("ready to transfor data %d", connId))
		go common.TransForConnDataClient(lc, sc)
		h.remove(connId)
		log.Println("sub connection established", connId)
	}(newcmd.ConnId, localConn, newServerSubConn, entry)
}
