package toclient

import (
	"net"
	"runtime"
	"strings"
	"testing"
	"time"
)

// 回归测试：listener 关闭后 accept 循环必须退出。
// 旧实现用 err.Error() == "use of closed network connection" 判断关闭，
// 而 AcceptTCP 返回的 *net.OpError 的 Error() 带 "accept tcp <addr>: " 前缀，
// 判断永远为 false，每轮还分配一个对象 —— 每条断开的隧道都会漏一个吃满 CPU 的 goroutine。
func TestAcceptLoopExitsWhenListenerClosed(t *testing.T) {
	// 先占一个端口再释放，拿到一个空闲端口号
	probe, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(0, 0, 0, 0), Port: 0})
	if err != nil {
		t.Fatalf("probe listen: %v", err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	probe.Close()

	clientConn, peer := net.Pipe()
	defer peer.Close()
	ccm := NewclientConnManager(clientConn, "test-client", nil)

	if got := acceptLoopGoroutines(); got != 0 {
		t.Fatalf("基线异常：已有 %d 个 accept goroutine", got)
	}

	failSign := make(chan error, 1)
	newListenerOnClientMapPort(ccm, port, "127.0.0.1", 1234, failSign)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && acceptLoopGoroutines() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if acceptLoopGoroutines() == 0 {
		t.Fatal("accept 循环没启动")
	}

	// 模拟客户端断线：cleanup -> markClosed -> 广播 quit -> listener.Close
	ccm.markClosed()
	quitAgent.Publish(ccm.quitTopic, "quit")

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if acceptLoopGoroutines() == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("listener 已关闭，仍有 %d 个 accept goroutine 在跑（会空转烧 CPU）", acceptLoopGoroutines())
}

func TestIsClosedErr(t *testing.T) {
	if isClosedErr(nil) {
		t.Fatal("nil 不应判定为已关闭")
	}

	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ln.Close()

	_, aerr := ln.AcceptTCP()
	if aerr == nil {
		t.Fatal("关闭后 AcceptTCP 应返回错误")
	}
	if !isClosedErr(aerr) {
		t.Fatalf("关闭后 AcceptTCP 的错误应判定为已关闭，实际: %v", aerr)
	}
}

// acceptLoopGoroutines 统计当前存活的单端口 accept 循环 goroutine 数量
func acceptLoopGoroutines() int {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	return strings.Count(string(buf[:n]), "newListenerOnClientMapPort.func")
}
