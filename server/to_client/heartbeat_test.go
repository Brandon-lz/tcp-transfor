package toclient

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Brandon-lz/tcp-transfor/common"
	"github.com/Brandon-lz/tcp-transfor/utils"
)

// TestHeartbeatCleansUnresponsiveClient 验证长时间没有 pong 的客户端会被判死清理。
func TestHeartbeatCleansUnresponsiveClient(t *testing.T) {
	origPong := pongTimeout
	pongTimeout = 200 * time.Millisecond
	defer func() { pongTimeout = origPong }()

	name := "heartbeat-dead-client"
	serverConn, peer := localTCPPair(t)
	defer peer.Close()
	ccm := NewclientConnManager(serverConn, name, nil)

	ccmMu.Lock()
	CCMList[name] = ccm
	ccmMu.Unlock()
	clientMu.Lock()
	ClientSet[name] = &Client{Name: name, Conn: serverConn}
	clientMu.Unlock()
	defer func() {
		ccmMu.Lock()
		delete(CCMList, name)
		ccmMu.Unlock()
		clientMu.Lock()
		delete(ClientSet, name)
		clientMu.Unlock()
	}()

	// 模拟"最后一次 pong 很久以前"
	ccm.lastPong.Store(time.Now().Add(-time.Second).UnixNano())
	heartbeatOnce(utils.SerilizeData(common.ServerCmd{Type: "ping"}))

	if _, ok := getCCMByName(name); ok {
		t.Fatal("超时未收到 pong 的客户端应被清理")
	}
	if _, ok := GetClientByName(name); ok {
		t.Fatal("超时未收到 pong 的客户端应被移出 ClientSet")
	}
}

// TestHeartbeatDoesNotBlockOnStuckClient 验证一个写不出去的客户端不会拖慢其它客户端的心跳：
// 旧实现是"发 ping + 逐个等 pong（每个最多 15s）"，N 个卡死的客户端会把健康客户端的心跳
// 间隔拖成 N×15s，客户端侧 30s 读空闲超时就会把健康隧道也误判掉。
func TestHeartbeatDoesNotBlockOnStuckClient(t *testing.T) {
	origPong, origWrite := pongTimeout, mainWriteTimeout
	pongTimeout = 5 * time.Second
	mainWriteTimeout = 300 * time.Millisecond
	defer func() {
		pongTimeout = origPong
		mainWriteTimeout = origWrite
	}()

	// 卡死的客户端：net.Pipe 对端不读，写会一直阻塞到写超时
	stuckServer, stuckPeer := net.Pipe()
	defer stuckPeer.Close()
	stuck := NewclientConnManager(stuckServer, "heartbeat-stuck-client", nil)

	// 健康的客户端：真实 TCP，对端会读
	okServer, okPeer := localTCPPair(t)
	defer okPeer.Close()
	healthy := NewclientConnManager(okServer, "heartbeat-healthy-client", nil)

	ccmMu.Lock()
	CCMList["heartbeat-stuck-client"] = stuck
	CCMList["heartbeat-healthy-client"] = healthy
	ccmMu.Unlock()
	defer func() {
		ccmMu.Lock()
		delete(CCMList, "heartbeat-stuck-client")
		delete(CCMList, "heartbeat-healthy-client")
		ccmMu.Unlock()
	}()

	start := time.Now()
	heartbeatOnce(utils.SerilizeData(common.ServerCmd{Type: "ping"}))
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("heartbeatOnce 自己阻塞了 %v，说明发 ping 没有并发", d)
	}

	// 健康客户端必须马上收到 ping，不能被卡死的那条拖住
	_ = okPeer.SetReadDeadline(time.Now().Add(time.Second))
	line, err := common.NewLineReader(okPeer).ReadOne()
	if err != nil {
		t.Fatalf("健康客户端没收到 ping: %v", err)
	}
	if !strings.Contains(string(line), `"type":"ping"`) {
		t.Fatalf("收到的不是 ping: %s", line)
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("健康客户端 %v 后才收到 ping，被卡死客户端拖慢了", d)
	}

	// 卡死的那条写超时后应被清理
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := getCCMByName("heartbeat-stuck-client"); !ok {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("写超时的客户端没有被清理")
}
