package core

import (
	"net"
	"testing"
	"time"

	"github.com/Brandon-lz/tcp-transfor/common"
)

// TestListenServerCmdExitsOnIdleTimeout 复现线上"假死"：链路被静默丢弃后，
// 主连接上再也收不到 server 的 ping，但本地 socket 既不 EOF 也不报错。
// 没有读 deadline 时 ListenServerCmd 会永远卡在 RecvLine 上：
// 不回应 ping、不重连、不退出（服务端 14:07 判死清理端口，客户端两天无日志）。
func TestListenServerCmdExitsOnIdleTimeout(t *testing.T) {
	orig := mainReadTimeout
	mainReadTimeout = 200 * time.Millisecond
	defer func() { mainReadTimeout = orig }()

	serverSide, clientSide := net.Pipe()
	defer serverSide.Close()

	done := make(chan struct{})
	go func() {
		ListenServerCmd(clientSide, common.NewLineReader(clientSide))
		close(done)
	}()

	select {
	case <-done:
		// 读超时后应主动退出，让上层 CommunicateToServer 返回并重连
	case <-time.After(3 * time.Second):
		t.Fatal("读循环没有在读超时后退出：客户端会一直假死，既不重连也不响应 ping")
	}
}

// TestSenderSendFailsOnWriteTimeout 验证写不出去时能立刻返回并关闭连接，
// 而不是无限堵在内核发送队列里（那样会把持有同一把锁的 ping 应答一起拖死）。
func TestSenderSendFailsOnWriteTimeout(t *testing.T) {
	orig := mainWriteTimeout
	mainWriteTimeout = 150 * time.Millisecond
	defer func() { mainWriteTimeout = orig }()

	// 对端不读：net.Pipe 的写会一直阻塞，直到写超时
	blocked, peer := net.Pipe()
	defer peer.Close()

	sender := &mainConnSender{conn: blocked}
	start := time.Now()
	err := sender.send([]byte("pong"))
	if err == nil {
		t.Fatal("对端不读时应返回写超时错误")
	}
	if !isTimeoutErr(err) {
		t.Fatalf("期望写超时错误，实际: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("写超时用了 %v，deadline 没生效", d)
	}
	if !sender.closed {
		t.Fatal("写失败后应把 sender 标记关闭")
	}
	if err := sender.send([]byte("again")); err == nil {
		t.Fatal("关闭后再次发送应立刻失败")
	}
}
