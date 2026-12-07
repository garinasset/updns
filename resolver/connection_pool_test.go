package resolver

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestDNSConnectionReuseAndUDPIDs(t *testing.T) {
	for _, network := range []string{"udp", "tcp"} {
		t.Run(network, func(t *testing.T) {
			address := startDNSUpstream(t, network, "127.0.0.1:0", func(w dns.ResponseWriter, m *dns.Msg) {
				if err := w.WriteMsg(testAnswer(m)); err != nil {
					t.Errorf("write response: %v", err)
				}
			})
			r := NewResolver(0)
			t.Cleanup(r.CloseIdleConnections)
			key := dnsPoolKey{network: network, address: address}
			query := new(dns.Msg)
			query.SetQuestion("example.test.", dns.TypeA)
			query.Id = 1
			if _, err := r.exchangeDNS(context.Background(), query, address, network, time.Second); err != nil {
				t.Fatal(err)
			}
			first := r.dnsPool.idle[key][0]
			query.Id = 2
			if _, err := r.exchangeDNS(context.Background(), query, address, network, time.Second); err != nil {
				t.Fatal(err)
			}
			if r.dnsPool.idle[key][0] != first {
				t.Fatal("connection not reused")
			}
			if network == "udp" {
				query.Id = 1
				if _, err := r.exchangeDNS(context.Background(), query, address, network, time.Second); err != nil {
					t.Fatal(err)
				}
				if r.dnsPool.idle[key][0] == first {
					t.Fatal("UDP connection reused a previous transaction ID")
				}
			}
			idle := r.dnsPool.idle[key][0].conn
			r.CloseIdleConnections()
			if _, err := idle.Read(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("idle connection not closed: %v", err)
			}
		})
	}
}

func TestReusedTCPReconnectsAfterServerClose(t *testing.T) {
	var mu sync.Mutex
	var clients []string
	address := startDNSUpstream(t, "tcp", "127.0.0.1:0", func(w dns.ResponseWriter, m *dns.Msg) {
		mu.Lock()
		clients = append(clients, w.RemoteAddr().String())
		mu.Unlock()
		if err := w.WriteMsg(testAnswer(m)); err != nil {
			t.Errorf("write response: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Errorf("close response: %v", err)
		}
	})
	r := NewResolver(0)
	defer r.CloseIdleConnections()
	for i := 0; i < 2; i++ {
		query := new(dns.Msg)
		query.SetQuestion("example.test.", dns.TypeA)
		if _, err := r.exchangeDNS(context.Background(), query, address, "tcp", time.Second); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(clients) != 2 || clients[0] == clients[1] {
		t.Fatalf("server connections = %v", clients)
	}
}

func TestUDPReuseIgnoresLateResponse(t *testing.T) {
	var previous *dns.Msg
	var mu sync.Mutex
	address := startDNSUpstream(t, "udp", "127.0.0.1:0", func(w dns.ResponseWriter, m *dns.Msg) {
		mu.Lock()
		defer mu.Unlock()
		if previous != nil {
			if err := w.WriteMsg(testAnswer(previous)); err != nil {
				t.Errorf("write late response: %v", err)
			}
		}
		previous = m.Copy()
		if err := w.WriteMsg(testAnswer(m)); err != nil {
			t.Errorf("write response: %v", err)
		}
	})
	r := NewResolver(0)
	defer r.CloseIdleConnections()
	for i := uint16(1); i <= 2; i++ {
		query := new(dns.Msg)
		query.SetQuestion("example.test.", dns.TypeA)
		query.Id = i
		reply, err := r.exchangeDNS(context.Background(), query, address, "udp", time.Second)
		if err != nil || reply.Id != i {
			t.Fatalf("reply = %v, error = %v", reply, err)
		}
	}
}

func TestConcurrentDNSConnectionsCancelIndependently(t *testing.T) {
	for _, network := range []string{"udp", "tcp"} {
		t.Run(network, func(t *testing.T) {
			started := make(chan string, 2)
			release := make(chan struct{})
			address := startDNSUpstream(t, network, "127.0.0.1:0", func(w dns.ResponseWriter, m *dns.Msg) {
				started <- m.Question[0].Name
				<-release
				_ = w.WriteMsg(testAnswer(m))
			})
			r := NewResolver(0)
			defer r.CloseIdleConnections()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 2)
			for i, name := range []string{"cancel.test.", "keep.test."} {
				query := new(dns.Msg)
				query.SetQuestion(name, dns.TypeA)
				queryCtx := context.Background()
				if i == 0 {
					queryCtx = ctx
				}
				go func() {
					_, err := r.exchangeDNS(queryCtx, query, address, network, 2*time.Second)
					done <- err
				}()
			}
			<-started
			<-started
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled query = %v", err)
			}
			close(release)
			if err := <-done; err != nil {
				t.Fatalf("other query = %v", err)
			}
		})
	}
}

func TestPoolInvalidationRejectsActiveConnections(t *testing.T) {
	var pool dnsConnectionPool
	key := dnsPoolKey{network: "udp", address: "example"}
	_, generation := pool.take(key, 1)
	left, right := net.Pipe()
	defer right.Close()
	closed := false
	pool.closeIdle()
	pool.put(&pooledDNSConn{key: key, created: time.Now(), close: func() {
		closed = true
		left.Close()
	}}, generation)
	if !closed || pool.count != 0 {
		t.Fatal("connection returned after pool invalidation")
	}
}

func BenchmarkDNSConnectionReuse(b *testing.B) {
	for _, network := range []string{"udp", "tcp"} {
		address := startDNSUpstream(b, network, "127.0.0.1:0", func(w dns.ResponseWriter, m *dns.Msg) {
			_ = w.WriteMsg(testAnswer(m))
		})
		for _, reuse := range []bool{false, true} {
			name := network + "/fresh"
			if reuse {
				name = network + "/pooled"
			}
			b.Run(name, func(b *testing.B) {
				client := &dns.Client{Net: network, Timeout: time.Second}
				r := NewResolver(0)
				defer r.CloseIdleConnections()
				query := new(dns.Msg)
				query.SetQuestion("example.test.", dns.TypeA)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					query.Id = uint16(i)
					var err error
					if reuse {
						_, err = r.exchangeDNS(context.Background(), query, address, network, time.Second)
					} else {
						_, _, err = client.ExchangeContext(context.Background(), query, address)
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
