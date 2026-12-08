package toclient

import (
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Brandon-lz/tcp-transfor/common"
	"github.com/Brandon-lz/tcp-transfor/server/config"
	"github.com/Brandon-lz/tcp-transfor/utils"

	gopubsub "github.com/Brandon-lz/go-pubsub"
)

var (
	ccmMu          sync.RWMutex
	CCMList        = make(map[string]*clientConnManager) // map[clientName]
	quitAgent      = gopubsub.NewAgent()
	serverListener *net.TCPListener
	connIdCounter  atomic.Uint32
	ccmSeqCounter  atomic.Uint64
)

var (
	// pingInterval 心跳间隔：客户端主连接的 30s 读空闲超时依赖它持续有数据
	pingInterval = 2 * time.Second
	// pongTimeout 多久没收到 pong 判死（放宽：客户端偶发卡顿不应直接判死整条隧道）
	pongTimeout = 15 * time.Second

	// mainWriteTimeout 主连接的写上限。客户端已被静默丢弃时（NAT 过期、黑洞），
	// 裸写会一直堵在内核发送队列；而 ckmu 是心跳、子连接就绪、踢人共用的锁，
	// 卡住一次写就会让心跳停在那一步。ping 只有十几字节，3s 足够宽松。
	// 做成变量是为了测试能改小。
	mainWriteTimeout = 3 * time.Second
)

const (
	ackTimeout     = 20 * time.Second // 等 new-conn-request 应答超时（客户端可能要先拨本地端口）
	subConnTimeout = 20 * time.Second // 等客户端子连接就绪超时
)

func getCCMByName(name string) (*clientConnManager, bool) {
	ccmMu.RLock()
	defer ccmMu.RUnlock()
	ccm, ok := CCMList[name]
	return ccm, ok
}

// removeCCMByName 只在 CCMList[name] 仍是 cm 自己时删除，
// 避免老会话的清理把同名新会话的 ccm 摘掉。
func removeCCMByName(name string, cm *clientConnManager) {
	ccmMu.Lock()
	defer ccmMu.Unlock()
	if cur, ok := CCMList[name]; ok && cm != nil && cur != cm {
		return
	}
	delete(CCMList, name)
}

// clientConnManager 管理一个客户端的主连接和它的子连接
type clientConnManager struct {
	ClientName string
	ClientConn net.Conn
	LR         *common.LineReader // 主连接复用的行读取器，只由 readLoop 读取

	ckmu   *sync.Mutex // 只用于串行化主连接上的写入，并保护 closed（不在持锁期间做网络等待）
	closed bool
	done   chan struct{} // 首次关闭时关闭，唤醒所有等待者

	lastPong atomic.Int64                       // 最后一次收到 pong 的 unix 纳秒时间戳（心跳据此判活）
	ackMu    sync.Mutex                         // 保护 acks
	acks     map[int]chan common.ResponseToServer // connId -> new-conn-request 应答等待者

	subMu               sync.Mutex            // 保护子连接表和就绪等待者
	ClientSubConnWithId map[int]net.Conn      // connId -> 客户端子连接
	subWaiters          map[int]chan net.Conn // connId -> 子连接就绪通知

	// quitTopic 是本实例独占的退出广播主题（名字#序号）。
	// 按 ClientName 广播时，同名新会话的 listener 会被老会话迟到的 quit 关掉。
	quitTopic string
}

func NewclientConnManager(clientConn net.Conn, clientName string, lr *common.LineReader) *clientConnManager {
	ccm := &clientConnManager{
		ClientName:          clientName,
		ClientConn:          clientConn,
		LR:                  lr,
		ClientSubConnWithId: make(map[int]net.Conn),
		subWaiters:          make(map[int]chan net.Conn),
		acks:                make(map[int]chan common.ResponseToServer),
		done:                make(chan struct{}),
	}
	ccm.ckmu = &sync.Mutex{}
	ccm.lastPong.Store(time.Now().UnixNano()) // 握手成功时刻算作第一次"活着"
	ccm.quitTopic = fmt.Sprintf("%s#%d", clientName, ccmSeqCounter.Add(1))
	return ccm
}

// isClosed 会话是否已关闭
func (cm *clientConnManager) isClosed() bool {
	cm.ckmu.Lock()
	defer cm.ckmu.Unlock()
	return cm.closed
}

// lastPongTime 最后一次收到 pong 的时间
func (cm *clientConnManager) lastPongTime() time.Time {
	return time.Unix(0, cm.lastPong.Load())
}

// markClosed 标记关闭并唤醒所有等待者（幂等，返回是否首次关闭）
func (cm *clientConnManager) markClosed() bool {
	cm.ckmu.Lock()
	first := !cm.closed
	cm.closed = true
	cm.ckmu.Unlock()

	if !first {
		return false
	}
	close(cm.done) // 唤醒等子连接就绪、等 pong 的 goroutine
	cm.ClientConn.Close()

	// 一并关掉这条会话名下的所有子连接：主连接已经没了，这些子连接不可能再
	// 被任何人驱动（转发配对的那一半也一起消失），留着只占 FD 和内核缓冲区。
	// 踢人下线也必须走这里，否则用户已建立的转发会话会继续活着。
	cm.subMu.Lock()
	subs := make([]net.Conn, 0, len(cm.ClientSubConnWithId))
	for id, sub := range cm.ClientSubConnWithId {
		subs = append(subs, sub)
		delete(cm.ClientSubConnWithId, id)
	}
	cm.subMu.Unlock()
	for _, sub := range subs {
		sub.Close()
	}

	// 唤醒正在等 new-conn-request 应答的请求者，避免它们空等一整个超时
	cm.ackMu.Lock()
	for id, ch := range cm.acks {
		select {
		case ch <- common.ResponseToServer{Id: id, Code: 500, Msg: "client connection closed"}:
		default:
		}
	}
	cm.ackMu.Unlock()
	return true
}

// sendOnMainConn 在主连接上写一条命令，带写超时。调用方需持有 ckmu。
func (cm *clientConnManager) sendOnMainConn(b []byte) error {
	if err := cm.ClientConn.SetWriteDeadline(time.Now().Add(mainWriteTimeout)); err != nil {
		return err
	}
	err := common.SendCmd(cm.ClientConn, b)
	_ = cm.ClientConn.SetWriteDeadline(time.Time{})
	return err
}

// cleanup 客户端确认失联后的统一清理：通知 listener 退出、摘掉 client 与 ccm（只执行一次）
func (cm *clientConnManager) cleanup(reason string) {
	if !cm.markClosed() {
		return
	}
	log.Printf("client %s disconnected: %s", cm.ClientName, reason)
	quitAgent.Publish(cm.quitTopic, "quit")
	RemoveClient(cm.ClientName, cm.ClientConn)
	removeCCMByName(cm.ClientName, cm)
}

// ---- 主连接读取分派 ----

// readLoop 是主连接唯一的读取者：把 pong 和 new-conn-request 应答分派给各自的等待者。
// 读取过程不持有 ckmu，所以心跳等待、新建连接的等待、子连接注册互不阻塞。
// 也不使用 SetReadDeadline：读取超时全部由等待者自己的 select 超时表达，避免残留的
// 读截止时间影响这条连接上后续的读取。
func (cm *clientConnManager) readLoop() {
	defer utils.RecoverAndLog()
	for {
		line, err := cm.LR.ReadOne()
		if err != nil {
			cm.cleanup(fmt.Sprintf("main conn read error: %v", err))
			return
		}
		if string(line) == "pong" {
			cm.notifyPong()
			continue
		}
		resp, derr := utils.DeSerializeData(line, &common.ResponseToServer{})
		if derr != nil {
			utils.PrintDataAsJson(fmt.Sprintf("client %s: unexpected main conn message: %s", cm.ClientName, line))
			continue
		}
		cm.dispatchAck(resp)
	}
}

// notifyPong 记录一次 pong 的时间，心跳据此判活（不需要唤醒任何等待者）
func (cm *clientConnManager) notifyPong() {
	cm.lastPong.Store(time.Now().UnixNano())
}

// addAck 注册应答等待者（必须在发送请求之前调用，避免应答先于注册到达）
func (cm *clientConnManager) addAck(connId int) chan common.ResponseToServer {
	ch := make(chan common.ResponseToServer, 1)
	cm.ackMu.Lock()
	cm.acks[connId] = ch
	cm.ackMu.Unlock()
	return ch
}

func (cm *clientConnManager) removeAck(connId int) {
	cm.ackMu.Lock()
	delete(cm.acks, connId)
	cm.ackMu.Unlock()
}

func (cm *clientConnManager) dispatchAck(resp common.ResponseToServer) {
	cm.ackMu.Lock()
	ch, ok := cm.acks[resp.Id]
	cm.ackMu.Unlock()
	if !ok {
		utils.PrintDataAsJson(fmt.Sprintf("client %s: unexpected ack id:%d", cm.ClientName, resp.Id))
		return
	}
	select {
	case ch <- resp:
	default:
	}
}

// ---- 子连接注册与等待 ----

// waitSubConnReady 阻塞等待指定 id 的子连接注册，等待期间不持有任何互斥锁
func (cm *clientConnManager) waitSubConnReady(connId int, timeout time.Duration) (net.Conn, bool) {
	cm.subMu.Lock()
	if sub, ok := cm.ClientSubConnWithId[connId]; ok { // 等待前就已经注册好了
		cm.subMu.Unlock()
		return sub, true
	}
	ch := make(chan net.Conn, 1)
	cm.subWaiters[connId] = ch
	cm.subMu.Unlock()
	defer func() {
		cm.subMu.Lock()
		delete(cm.subWaiters, connId)
		cm.subMu.Unlock()
	}()

	select {
	case sub := <-ch:
		return sub, true
	case <-cm.done: // 客户端已断开
		return nil, false
	case <-time.After(timeout):
		return nil, false
	}
}

// registerSub 注册子连接并唤醒等待者
func (cm *clientConnManager) registerSub(connId int, sub net.Conn) bool {
	cm.subMu.Lock()
	defer cm.subMu.Unlock()
	if _, dup := cm.ClientSubConnWithId[connId]; dup {
		return false
	}
	cm.ClientSubConnWithId[connId] = sub
	if ch, waiting := cm.subWaiters[connId]; waiting {
		select {
		case ch <- sub:
		default:
		}
	}
	return true
}

// delSubConn 转发结束后释放子连接
func (cm *clientConnManager) delSubConn(id int) {
	cm.subMu.Lock()
	sub, ok := cm.ClientSubConnWithId[id]
	if ok {
		delete(cm.ClientSubConnWithId, id)
	}
	cm.subMu.Unlock()
	if ok {
		sub.Close()
	}
}

func getNewConnId() int {
	return int(connIdCounter.Add(1) % 1000000)
}

// portMapping 对应 client hello 消息里 map 条目（字段与 common.HelloMessage.Map 对齐）
type portMapping struct {
	LocalHost string `json:"local-host"`
	LocalPort  int    `json:"local-port"`
	ServerPort int    `json:"server-port"`
}

func CreateListener(host string, port int) (*net.TCPListener, error) {
	addr, err := net.ResolveTCPAddr("tcp", fmt.Sprintf("%s:%d", host, port))
	if err != nil {
		return nil, err
	}
	return net.ListenTCP("tcp", addr)
}

// ListenClientConn 监听客户端的主连接和子连接
func ListenClientConn() {
	var err error
	serverListener, err = CreateListener("0.0.0.0", config.Config.Port)
	if err != nil {
		log.Printf("Failed to listen on port %d: %v", config.Config.Port, err)
		return
	}
	defer serverListener.Close()
	log.Println("Server is listening on port: ", config.Config.Port)

	var backoff time.Duration
	for {
		conn, err := serverListener.AcceptTCP() // 新的客户端主连接或子连接
		if err != nil {
			if isClosedErr(err) {
				log.Printf("main listener closed: %v", err)
				return
			}
			// 非关闭错误（如 FD 耗尽 EMFILE）不能裸 continue：Accept 会立刻再次失败，
			// 空转会把核跑满。指数退避重试（5ms 起，封顶 1s）。
			backoff = nextAcceptBackoff(backoff)
			log.Printf("main listener accept error: %v, retry in %s", err, backoff)
			time.Sleep(backoff)
			continue
		}
		backoff = 0
		go dealCmdFromClient(conn)
	}
}

// CheckClientAlive 每 pingInterval 给所有客户端发一次 ping，并按"最后一次 pong 的时间"判活。
//
// 这里刻意不做阻塞等待：每个客户端一个 goroutine 发 ping（写操作本身有 mainWriteTimeout），
// 判死只看 lastPong 的时间戳。旧实现是"发 ping + 逐个等 pong，每个最多 15s"，
// 一旦有 N 个卡死的客户端，后面健康客户端的心跳间隔就会被拖成 N×15s——
// 客户端侧的 30s 读空闲超时就会把健康隧道也误判掉（假死修复的副作用）。
func CheckClientAlive() {
	defer utils.RecoverAndLog()
	ping := utils.SerilizeData(common.ServerCmd{Type: "ping"})
	for {
		time.Sleep(pingInterval)
		heartbeatOnce(ping)
	}
}

// heartbeatOnce 跑一轮心跳：先按 lastPong 判死，再给活着的客户端并发发 ping。
func heartbeatOnce(ping []byte) {
	ccmMu.RLock()
	ccms := make([]*clientConnManager, 0, len(CCMList))
	for _, ccm := range CCMList {
		ccms = append(ccms, ccm)
	}
	ccmMu.RUnlock()

	for _, ccm := range ccms {
		if ccm.isClosed() {
			continue
		}
		// 超过 pongTimeout 没收到过 pong：链路已经不响应了
		if time.Since(ccm.lastPongTime()) > pongTimeout {
			ccm.cleanup("ping timeout")
			continue
		}
		go func(ccm *clientConnManager) {
			defer utils.RecoverAndLog()
			ccm.ckmu.Lock()
			if ccm.closed {
				ccm.ckmu.Unlock()
				return
			}
			err := ccm.sendOnMainConn(ping)
			ccm.ckmu.Unlock()
			if err != nil {
				ccm.cleanup("ping send failed: " + err.Error())
			}
		}(ccm)
	}
}

// isClosedErr 判断是否是 listener 已关闭。
// 不能用 err.Error() == "use of closed network connection" 比较：AcceptTCP 返回的是
// *net.OpError，其 Error() 带上了操作和地址前缀，形如
// "accept tcp 0.0.0.0:8080: use of closed network connection"，
// 字符串永远不相等，导致 listener 关闭后 accept 循环继续空转（每次失败还会
// 分配一个 OpError），每条断开的隧道漏一个吃满一个核的死循环。
func isClosedErr(err error) bool {
	return errors.Is(err, net.ErrClosed)
}

// nextAcceptBackoff 指数退避 5ms→10ms→…→1s，避免持续 accept 失败时空转烧 CPU
func nextAcceptBackoff(cur time.Duration) time.Duration {
	if cur <= 0 {
		return 5 * time.Millisecond
	}
	cur *= 2
	if cur > time.Second {
		return time.Second
	}
	return cur
}

func dealCmdFromClient(clientConn net.Conn) {
	defer utils.RecoverAndLog()

	// 这条连接默认由本函数负责关：任何提前 return 的路径（hello 非法、被黑名单
	// 拒绝、握手失败）都必须把 fd 关掉。被拒绝的客户端每 2 秒重连一次，
	// 漏关就是稳定泄漏 FD。交接成功的路径（主连接交给 readLoop、子连接交给 ccm）
	// 才把 handedOff 置为 true。
	handedOff := false
	defer func() {
		if !handedOff {
			_ = clientConn.Close()
		}
	}()

	lr := common.NewLineReader(clientConn)

	hellodata, err := lr.ReadOne()
	if err != nil {
		log.Printf("Failed to read hello message from %s: %v", clientConn.RemoteAddr(), err)
		return
	}

	hello := common.HelloMessage{}
	_, err = utils.DeSerializeData(hellodata, &hello)
	if err != nil {
		log.Printf("Failed to deserialize hello message from %s: %v", clientConn.RemoteAddr(), err)
		return
	}
	// 被踢下线的客户端在 unban 之前一律拒绝。放在打日志和注册之前：被拒的客户端
	// 每 2 秒重连一次，常规日志一律不打（只留节流后的 [ban] 一行），否则日志被刷爆。
	if banned, until := IsBanned(hello.Client.Name); banned {
		msg := "client is banned by server admin"
		if until.IsZero() {
			msg += " (permanent ban)"
		} else {
			msg += fmt.Sprintf(" until %s", until.Format(time.RFC3339))
		}
		_ = common.SendCmd(clientConn, utils.SerilizeData(common.HelloRecv{Code: 403, Msg: msg}))
		logBanReject(hello.Client.Name, clientConn.RemoteAddr().String(), until)
		return
	}
	log.Println("receive hello message from client", string(hellodata))
	log.Printf("New client conn from %s (type=%s name=%s)", clientConn.RemoteAddr(), hello.Type, hello.Client.Name)
	switch hello.Type {
	case "main":
		if err := AddNewClient(&Client{Name: hello.Client.Name, Conn: clientConn, Map: hello.Map}); err != nil {
			hrc := utils.SerilizeData(&common.HelloRecv{Code: 500, Msg: fmt.Sprintf("client hello failed:%v", err)})
			_ = common.SendCmd(clientConn, hrc)
			return
		}

		ccm := NewclientConnManager(clientConn, hello.Client.Name, lr)

		// 为 client map 的每个 server-port 建监听。
		// 注意：此时 ccm 尚未加入 CCMList，心跳不会触碰这条主连接，
		// 因此 hello 握手期间 ping 不会插队（修复客户端收到 ping 而非 hello-success 的竞态）。
		log.Println("listen on client map port")
		failSign := make(chan error, len(hello.Map))
		var wg sync.WaitGroup
		for i := range hello.Map {
			m := &hello.Map[i]
			wg.Add(1)
			go func(lh string, lp, sp int) {
				defer wg.Done()
				newListenerOnClientMapPort(ccm, sp, lh, lp, failSign)
			}(m.LocalHost, m.LocalPort, m.ServerPort)
		}
		wg.Wait()

		select {
		case lerr := <-failSign:
			log.Printf("listen on client map port failed: %v", lerr)
			// 必须先把 500 发出去：RemoveClient 会关闭这条连接，
			// 先关再写的话 500 会被吞掉，客户端只能看到 EOF。
			_ = common.SendCmd(clientConn, utils.SerilizeData(common.HelloRecv{Code: 500, Msg: fmt.Sprintf("listen on client map port failed: %v", lerr)}))
			RemoveClient(hello.Client.Name, clientConn) // 清理，保证同名客户端可以重试
			ccm.markClosed()
			return
		default:
			// 全部监听成功：先回 200，再把 ccm 暴露给心跳
			log.Printf("success listen on client %s map port %v", hello.Client.Name, hello.Map)
			_ = common.SendCmd(clientConn, utils.SerilizeData(common.HelloRecv{Code: 200, Msg: "hello success"}))
		}
		close(failSign)

		ccmMu.Lock()
		CCMList[hello.Client.Name] = ccm
		ccmMu.Unlock()

		// 封禁检查与注册之间有窗口：hello 通过检查之后才被 kick 的客户端
		// 不会被 KickClient 找到（那时还不在 CCMList 里），这里补一刀。
		if banned, _ := IsBanned(hello.Client.Name); banned {
			log.Printf("[ban] client %s was banned during handshake, drop it", hello.Client.Name)
			ccm.cleanup("banned during handshake")
			handedOff = true
			return
		}

		handedOff = true
		// 主连接的读取统一交给 readLoop：pong 与 new-conn-request 应答都由它分派
		ccm.lastPong.Store(time.Now().UnixNano()) // 注册时刻重新起算，避免握手慢的客户端被立刻判死
		go ccm.readLoop()
	case "sub":
		_ = common.SendCmd(clientConn, []byte("ok")) // sub 连接是新连接，无并发竞争
		d, err := lr.ReadOne()
		if err != nil {
			log.Printf("Failed to read ready from client sub conn: %v", err)
			return
		}
		if string(d) != "ready" {
			utils.PrintDataAsJson(fmt.Sprintf("client %s sub conn not ready: %s", hello.Client.Name, d))
			return
		}

		if ccm, ok := getCCMByName(hello.Client.Name); ok {
			if ccm.registerSub(hello.ConnId, clientConn) {
				handedOff = true // 子连接交给 ccm，由 delSubConn/cleanup 负责关
				utils.PrintDataAsJson(fmt.Sprintf("client %s sub conn ready id:%d", hello.Client.Name, hello.ConnId))
				// 通过主连接通知客户端：子连接已就绪，可以开始转发
				// （主连接与心跳共享 ckmu 锁，保证命令收发互斥）
				ccm.ckmu.Lock()
				serr := ccm.sendOnMainConn(utils.SerilizeData(common.ServerCmd{Type: "sub-conn-ready", Data: hello.ConnId}))
				ccm.ckmu.Unlock()
				if serr != nil {
					// 写不出去说明主连接已经不通，直接清理触发重连（ckmu 已释放，cleanup 里还会再拿）
					ccm.cleanup("send sub-conn-ready failed: " + serr.Error())
				}
			} else {
				utils.PrintDataAsJson(fmt.Sprintf("client %s sub conn id:%d duplicate", hello.Client.Name, hello.ConnId))
			}
		} else {
			utils.PrintDataAsJson(fmt.Sprintf("client %s sub conn: ccm not found", hello.Client.Name))
		}
		// sub 连接保持打开，转发由 whenNewUserConnComeIn 启动，结束后 delSubConn 关闭
		return
	default:
		log.Println("unknown hello type", string(hellodata))
	}
}

// 在 server-port 上监听用户连接。函数返回时 listener 已建立（accept 循环在独立 goroutine）。
func newListenerOnClientMapPort(ccm *clientConnManager, listenPort int, clientLocalHost string, clientLocalPort int, failSign chan error) {
	defer utils.RecoverAndLog()

	listener, err := CreateListener("0.0.0.0", listenPort)
	if err != nil {
		log.Printf("[listener] Failed to listen on %s: %d: %v", ccm.ClientName, listenPort, err)
		failSign <- err
		return
	}

	log.Printf("New listener on %s:%d", ccm.ClientName, listenPort)

	// 订阅客户端退出信号，退出时取消订阅并关闭 listener
	suber, cancel := quitAgent.Subscribe(ccm.quitTopic)
	go func() {
		select {
		case <-suber.Msg:
		case <-ccm.done: // 兜底：主连接已判死，即使广播没到也要释放 listener
		}
		cancel(quitAgent, suber)
		log.Printf("listener on %s:%d quit", ccm.ClientName, listenPort)
		listener.Close()
	}()

	// accept 循环放独立 goroutine：本函数要立刻返回，让调用方的 wg.Wait 得以完成
	go func() {
		defer utils.RecoverAndLog()
		defer listener.Close()

		var backoff time.Duration
		for {
			userConn, err := listener.AcceptTCP() // 新的用户连接
			if err != nil {
				if isClosedErr(err) { // listener 已关闭，退出
					log.Printf("[listener] %s:%d accept loop exit: %v", ccm.ClientName, listenPort, err)
					return
				}
				select {
				case <-ccm.done: // 客户端已断开，listener 正在关闭，直接退出
					return
				default:
				}
				// 其他错误（FD 耗尽、瞬时错误）必须退避，否则 close 之后/资源不足时
				// 这里会变成每轮分配一个 OpError 的死循环
				backoff = nextAcceptBackoff(backoff)
				log.Printf("[listener] %s:%d accept error: %v, retry in %s", ccm.ClientName, listenPort, err, backoff)
				time.Sleep(backoff)
				continue
			}
			backoff = 0

			// 直接用 *net.TCPConn：转发路径上每条连接只有一个读 goroutine 和一个写 goroutine，
			// 主连接上的命令读写由 ccm.ckmu 串行化，包装加锁只会平白多两次 mutex 开销
			go whenNewUserConnComeIn(ccm, userConn, clientLocalHost, clientLocalPort, listenPort)
		}
	}()
}

// whenNewUserConnComeIn 用户连接进来：通知客户端新建本地连接 -> 等待子连接 ready -> 双向转发
func whenNewUserConnComeIn(ccm *clientConnManager, userConn net.Conn, clientLocalHost string, clientLocalPort, listenPort int) {
	defer utils.RecoverAndLog()

	connId := getNewConnId()
	if err := cmdToClientGetNewConn(ccm, connId, clientLocalHost, clientLocalPort, listenPort); err != nil {
		log.Printf("Failed to get new conn to client: %v", utils.WrapErrorLocation(err, "cmdToClientGetNewConn"))
		userConn.Close()
		return
	}

	// 等待子连接 ready（超时由 subConnTimeout 控制），等待期间不持任何锁
	subConn, ok := ccm.waitSubConnReady(connId, subConnTimeout)
	if !ok {
		log.Printf("ERROR: Timeout to get new conn from client id:%d", connId)
		userConn.Close()
		return
	}

	utils.PrintDataAsJson(fmt.Sprintf("get sub conn success:%d", connId))
	go func() {
		defer utils.RecoverAndLog()
		common.TransForConnDataServer(userConn, subConn)
		ccm.delSubConn(connId) // 转发结束后释放子连接
	}()
}
