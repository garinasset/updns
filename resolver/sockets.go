package resolver

import (
	"net"
	"sync"
	"sync/atomic"
)

type ProtocolCounts struct {
	UDP int64 `json:"udp"`
	TCP int64 `json:"tcp"`
	DoT int64 `json:"dot"`
	DoH int64 `json:"doh"`
}

type UpstreamSockets = ProtocolCounts
type UpstreamQueries = ProtocolCounts

type protocolCounters struct {
	udp atomic.Int64
	tcp atomic.Int64
	dot atomic.Int64
	doh atomic.Int64
}

func (c *protocolCounters) snapshot() ProtocolCounts {
	return ProtocolCounts{
		UDP: c.udp.Load(),
		TCP: c.tcp.Load(),
		DoT: c.dot.Load(),
		DoH: c.doh.Load(),
	}
}

func (r *Resolver) UpstreamSockets() UpstreamSockets {
	return r.sockets.snapshot()
}

func (r *Resolver) UpstreamQueries() UpstreamQueries {
	return r.inFlight.snapshot()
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
	r.dnsPool.closeIdle()
}
