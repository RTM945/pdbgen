// Package pgproxy 是测试用的 TCP 代理，放在客户端和 PostgreSQL 之间：加网络延迟、数往返次数、让 COMMIT 的结果丢在路上。
package pgproxy

import (
	"bytes"
	"io"
	"net"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// Proxy 见包说明。字段是 atomic：每条连接的两个 goroutine 和测试都会访问。
type Proxy struct {
	// Addr 是客户端要连的地址。
	Addr string

	// Turns 是客户端收到过回应之后又发数据的次数，就是往返次数。边发边收的大 Batch 会多数几次。
	Turns atomic.Int64

	// LoseCommits 是接下来有几个 COMMIT 要丢掉结果：COMMIT 照常送到，等数据库回应了（已经提交），不把回应交给客户端，
	// 断开这条连接。
	LoseCommits atomic.Int64

	rtt time.Duration
}

// Start 开一个转发到 target 的代理，测试结束时关掉。延迟只加在回应这个方向，因为 time.Sleep 有最多 1ms 的误差，
// 两个方向各睡一次误差就翻倍。
func Start(tb testing.TB, target string, rtt time.Duration) *Proxy {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = ln.Close() })
	p := &Proxy{Addr: ln.Addr().String(), rtt: rtt}
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				_ = client.Close()
				continue
			}
			p.serve(client, server)
		}
	}()
	return p
}

func (p *Proxy) serve(client, server net.Conn) {
	var replied, losing atomic.Bool // 两个方向的 goroutine 都访问
	replied.Store(true)
	go pipe(server, client, 0, func(data []byte) bool {
		if replied.Swap(false) {
			p.Turns.Add(1)
		}
		if bytes.Contains(data, []byte("commit\x00")) { // 不带参数的语句在网络上是明文
			if p.LoseCommits.Add(-1) >= 0 {
				losing.Store(true)
			} else {
				p.LoseCommits.Add(1)
			}
		}
		return true
	})
	go pipe(client, server, p.rtt, func([]byte) bool {
		replied.Store(true)
		return !losing.Load()
	})
}

type chunk struct {
	at   time.Time
	data []byte
}

// pipe 把 src 读到的数据推迟 delay 再写给 dst。onRead 返回 false 时丢掉这段数据，断开两边。
func pipe(dst, src net.Conn, delay time.Duration, onRead func([]byte) bool) {
	queue := make(chan chunk, 1024)
	go func() {
		defer close(queue)
		for {
			buf := make([]byte, 32<<10)
			n, err := src.Read(buf)
			if n > 0 {
				if !onRead(buf[:n]) {
					return
				}
				queue <- chunk{time.Now().Add(delay), buf[:n]}
			}
			if err != nil {
				return
			}
		}
	}()
	for c := range queue {
		if delay >= time.Millisecond {
			time.Sleep(time.Until(c.at))
		}
		for time.Now().Before(c.at) { // 不到 1ms 的延迟 Sleep 睡不准，空转等
			runtime.Gosched()
		}
		if _, err := dst.Write(c.data); err != nil {
			break
		}
	}
	_ = dst.Close()
	_ = src.Close()
	_, _ = io.Copy(io.Discard, src)
	for range queue {
	}
}
