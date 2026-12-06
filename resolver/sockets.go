package resolver

import (
	"net"
	"sync"
	"sync/atomic"
)

type UpstreamSockets struct {
	UDP int64 `json:"udp"`
	TCP int64 `json:"tcp"`
	DoT int64 `json:"dot"`
	DoH int64 `json:"doh"`
}

type socketCounters struct {
	udp atomic.Int64
	tcp atomic.Int64
	dot atomic.Int64
	doh atomic.Int64
}

func (r *Resolver) UpstreamSockets() UpstreamSockets {
	return UpstreamSockets{
		UDP: r.sockets.udp.Load(),
		TCP: r.sockets.tcp.Load(),
		DoT: r.sockets.dot.Load(),
		DoH: r.sockets.doh.Load(),
	}
}

type trackedSocket struct {
	net.Conn
	counter *atomic.Int64
	once    sync.Once
	err     error
}

func trackSocket(conn net.Conn, counter *atomic.Int64) net.Conn {
	counter.Add(1)
	return &trackedSocket{Conn: conn, counter: counter}
}

func (c *trackedSocket) Close() error {
	c.once.Do(func() {
		c.err = c.Conn.Close()
		c.counter.Add(-1)
	})
	return c.err
}

func (r *Resolver) CloseIdleConnections() {
	r.httpClient.CloseIdleConnections()
}
