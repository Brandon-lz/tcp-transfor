package toclient

import (
	"net"
	"testing"
	"time"

	"github.com/Brandon-lz/tcp-transfor/common"
	"github.com/Brandon-lz/tcp-transfor/utils"
)

// localTCPPair 建一对已连通的本机 TCP 连接（server 端, 客户端端）。
// 用真实 TCP 而不是 net.Pipe：net.Pipe 是无缓冲同步管道，服务端写一条命令
// 就会阻塞到对端读取，和线上行为不符（KickClient 会先写 kick 命令）。
func localTCPPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	accepted := make(chan net.Conn, 1)
	go func() {
		c, aerr := ln.AcceptTCP()
		if aerr == nil {
			accepted <- c
		}
		ln.Close()
	}()
	a, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	b := <-accepted
	if b == nil {
		t.Fatal("accept 失败")
	}
	return a, b
}

func TestBanLifecycle(t *testing.T) {
	name := "ban-test-client"
	UnbanClient(name)
	defer UnbanClient(name)

	if banned, _ := IsBanned(name); banned {
		t.Fatal("没封禁却被判定为封禁")
	}

	// 永久封禁
	until := BanClient(name, 0)
	if !until.IsZero() {
		t.Fatalf("永久封禁的解封时间应为零值，实际: %v", until)
	}
	if banned, _ := IsBanned(name); !banned {
		t.Fatal("永久封禁后应判定为封禁")
	}
	if len(SnapshotBans()) == 0 {
		t.Fatal("封禁名单里应该有这条")
	}

	// 解除
	if !UnbanClient(name) {
		t.Fatal("解除一个已封禁的名字应返回 true")
	}
	if UnbanClient(name) {
		t.Fatal("重复解除应返回 false")
	}
	if banned, _ := IsBanned(name); banned {
		t.Fatal("解除后不应再被判为封禁")
	}

	// 限时封禁到期后自动失效
	BanClient(name, 30*time.Millisecond)
	if banned, _ := IsBanned(name); !banned {
		t.Fatal("限时封禁未生效")
	}
	time.Sleep(60 * time.Millisecond)
	if banned, _ := IsBanned(name); banned {
		t.Fatal("限时封禁到期后应自动失效")
	}
}

func TestKickClientOnline(t *testing.T) {
	name := "kick-online-client"
	UnbanClient(name)

	clientConn, peer := localTCPPair(t)
	defer peer.Close()
	ccm := NewclientConnManager(clientConn, name, nil)

	ccmMu.Lock()
	CCMList[name] = ccm
	ccmMu.Unlock()
	clientMu.Lock()
	ClientSet[name] = &Client{Name: name, Conn: clientConn}
	clientMu.Unlock()
	defer func() {
		ccmMu.Lock()
		delete(CCMList, name)
		ccmMu.Unlock()
		clientMu.Lock()
		delete(ClientSet, name)
		clientMu.Unlock()
		UnbanClient(name)
	}()

	// 注册一条子连接，验证踢人时它也被关掉
	subA, subB := localTCPPair(t)
	defer subB.Close()
	if !ccm.registerSub(1001, subA) {
		t.Fatal("注册子连接失败")
	}

	res := KickClient(name, false, 0)
	if !res.WasOnline {
		t.Fatal("在线客户端应被判定为在线")
	}
	if !res.Banned || res.UntilStr != "permanent" {
		t.Fatalf("默认踢人应永久封禁，实际: %+v", res)
	}
	if _, ok := getCCMByName(name); ok {
		t.Fatal("踢完后不应还在 CCMList 里")
	}
	if _, ok := GetClientByName(name); ok {
		t.Fatal("踢完后不应还在 ClientSet 里")
	}
	if banned, _ := IsBanned(name); !banned {
		t.Fatal("踢完后应在黑名单里")
	}

	// 主连接与子连接都要被关闭：对端读应立刻出错
	assertClosed(t, "主连接", peer)
	assertClosed(t, "子连接", subB)
}

func TestKickClientOfflineOnlyBans(t *testing.T) {
	name := "kick-offline-client"
	UnbanClient(name)
	defer UnbanClient(name)

	res := KickClient(name, false, 2*time.Minute)
	if res.WasOnline {
		t.Fatal("不在线的客户端不应报告在线")
	}
	if !res.Banned || res.UntilStr == "permanent" {
		t.Fatalf("应加入限时黑名单，实际: %+v", res)
	}
	if banned, _ := IsBanned(name); !banned {
		t.Fatal("离线客户端也应被封禁")
	}
}

func TestKickSoftDoesNotBan(t *testing.T) {
	name := "kick-soft-client"
	UnbanClient(name)
	defer UnbanClient(name)

	res := KickClient(name, true, 0)
	if res.Banned {
		t.Fatalf("soft 踢人不应封禁: %+v", res)
	}
	if banned, _ := IsBanned(name); banned {
		t.Fatal("soft 踢人后不应在黑名单里")
	}
}

// TestBannedHelloRejected 验证被封禁的客户端重连时收到 403 而不是被握手放进来
func TestBannedHelloRejected(t *testing.T) {
	name := "banned-hello-client"
	BanClient(name, 0)
	defer UnbanClient(name)

	serverConn, clientConn := localTCPPair(t)
	defer clientConn.Close()

	go dealCmdFromClient(serverConn)

	hello := common.HelloMessage{Type: "main"}
	hello.Client.Name = name
	hello.Map = append(hello.Map, struct {
		LocalHost  string `json:"local-host"`
		LocalPort  int    `json:"local-port"`
		ServerPort int    `json:"server-port"`
	}{LocalPort: 9090, ServerPort: 19091})

	_ = common.SendCmd(clientConn, utils.SerilizeData(hello))

	_ = clientConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	lr := common.NewLineReader(clientConn)
	line, err := lr.ReadOne()
	if err != nil {
		t.Fatalf("读拒绝应答失败: %v", err)
	}
	var recv common.HelloRecv
	if _, err := utils.DeSerializeData(line, &recv); err != nil {
		t.Fatalf("拒绝应答不是 HelloRecv: %v (%s)", err, line)
	}
	if recv.Code != 403 {
		t.Fatalf("封禁客户端应收到 403，实际: %d %s", recv.Code, recv.Msg)
	}
	if _, ok := GetClientByName(name); ok {
		t.Fatal("被封禁的客户端不应注册进 ClientSet")
	}
}

// assertClosed 断言连接已被关闭：把残留数据读完，最终应拿到 EOF/reset 而不是读超时
func assertClosed(t *testing.T, what string, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 512)
	for {
		_, err := conn.Read(buf)
		if err == nil {
			continue // 关连接前可能还有已缓冲的数据（比如 kick 命令），读完再看
		}
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			t.Fatalf("%s 没有被关闭（读超时）", what)
		}
		return
	}
}
