package toclient

import (
	"net"
	"testing"
	"time"
)

// TestSendOnMainConnWriteTimeout 验证 server 往一个已不通的客户端写命令时会超时返回，
// 而不是无限堵住 ckmu —— 那把锁同时被 CheckClientAlive 用着，卡住等于所有客户端
// 都收不到 ping（线上出现过同一时刻多条隧道一起被判死）。
func TestSendOnMainConnWriteTimeout(t *testing.T) {
	orig := mainWriteTimeout
	mainWriteTimeout = 150 * time.Millisecond
	defer func() { mainWriteTimeout = orig }()

	// 对端不读：net.Pipe 的写会一直阻塞，直到写超时
	blocked, peer := net.Pipe()
	defer peer.Close()

	ccm := NewclientConnManager(blocked, "write-timeout-client", nil)
	start := time.Now()
	err := ccm.sendOnMainConn([]byte(`{"type":"ping"}`))
	if err == nil {
		t.Fatal("对端不读时应返回写超时错误")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("写超时用了 %v，deadline 没生效", d)
	}
}
