package common

import (
	"net"
	"sync"
)

// Performance configuration constants
const (
	// Buffer sizes
	ReadBufferSize     = 32 * 1024  // 32KB for read operations
	BufioReaderSize    = 64 * 1024  // 64KB for bufio.Reader
	TCPReadBufferSize  = 256 * 1024 // 256KB for TCP socket read buffer
	TCPWriteBufferSize = 256 * 1024 // 256KB for TCP socket write buffer
)

// Debug logging switch - can be set at runtime from config
var EnableDebugLogging = false // Set to false in production for better performance

// SetDebugLogging sets the debug logging flag
func SetDebugLogging(enabled bool) {
	EnableDebugLogging = enabled
}

// Buffer pools to reduce GC pressure
var (
	// Pool for 32KB read buffers
	readBufferPool = sync.Pool{
		New: func() interface{} {
			buf := make([]byte, ReadBufferSize)
			return &buf
		},
	}

	// Pool for smaller buffers (for protocol overhead)
	smallBufferPool = sync.Pool{
		New: func() interface{} {
			buf := make([]byte, 4096)
			return &buf
		},
	}
)

// GetReadBuffer gets a buffer from the pool
func GetReadBuffer() *[]byte {
	return readBufferPool.Get().(*[]byte)
}

// PutReadBuffer returns a buffer to the pool
func PutReadBuffer(buf *[]byte) {
	if buf != nil {
		readBufferPool.Put(buf)
	}
}

// GetSmallBuffer gets a small buffer from the pool
func GetSmallBuffer() *[]byte {
	return smallBufferPool.Get().(*[]byte)
}

// PutSmallBuffer returns a small buffer to the pool
func PutSmallBuffer(buf *[]byte) {
	if buf != nil {
		smallBufferPool.Put(buf)
	}
}

// OptimizeTCPConn applies performance optimizations to TCP connections
func OptimizeTCPConn(conn net.Conn) error {
	tcpConn, ok := conn.(*net.TCPConn)
	if !ok {
		return nil // Not a TCP connection, skip optimization
	}

	// Disable Nagle's algorithm for lower latency
	if err := tcpConn.SetNoDelay(true); err != nil {
		return err
	}

	// Enable TCP keepalive
	if err := tcpConn.SetKeepAlive(true); err != nil {
		return err
	}

	// Set larger socket buffers for better throughput
	if err := tcpConn.SetReadBuffer(TCPReadBufferSize); err != nil {
		return err
	}

	if err := tcpConn.SetWriteBuffer(TCPWriteBufferSize); err != nil {
		return err
	}

	return nil
}
