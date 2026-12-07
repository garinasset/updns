package resolver

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/garinasset/updns/config"
	"github.com/miekg/dns"
)

func TestUDPTruncationSwitchesToTCP(t *testing.T) {
	udpStarted, tcpStarted := make(chan struct{}), make(chan struct{})
	udpRelease, tcpRelease := make(chan struct{}), make(chan struct{})
	defer close(udpRelease)
	defer close(tcpRelease)
	address := startDNSUpstream(t, "tcp", "127.0.0.1:0", func(w dns.ResponseWriter, m *dns.Msg) {
		close(tcpStarted)
		<-tcpRelease
		_ = w.WriteMsg(testAnswer(m))
	})
	startDNSUpstream(t, "udp", address, func(w dns.ResponseWriter, m *dns.Msg) {
		close(udpStarted)
		<-udpRelease
		response := new(dns.Msg)
		response.SetReply(m)
		response.Truncated = true
		_ = w.WriteMsg(response)
	})
	r := NewResolver(0)
	defer r.CloseIdleConnections()
	if err := r.RegisterUpstream(&config.UpstreamDNS{Name: "test", Protocol: "udp", Address: address, Timeout: 5}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := r.Resolve(context.Background(), "example.test.", dns.TypeA, "test", nil)
		done <- err
	}()
	<-udpStarted
	udpRelease <- struct{}{}
	<-tcpStarted
	tcpRelease <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestDoHHTTP2ConcurrentReuse(t *testing.T) {
	var calls atomic.Int32
	var connections atomic.Int32
	started := make(chan int, 2)
	release := make(chan struct{})
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		query := new(dns.Msg)
		if err := query.Unpack(readRequestBody(t, req)); err != nil {
			t.Errorf("unpack query: %v", err)
			return
		}
		if calls.Add(1) > 1 {
			started <- req.ProtoMajor
			<-release
		}
		wire, err := testAnswer(query).Pack()
		if err != nil {
			t.Errorf("pack response: %v", err)
			return
		}
		_, _ = w.Write(wire)
	}))
	s.EnableHTTP2 = true
	s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	s.StartTLS()
	defer s.Close()
	defer close(release)
	r := NewResolver(0)
	defer r.CloseIdleConnections()
	transport := r.httpClient.Transport.(*http.Transport)
	transport.TLSClientConfig = s.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	if err := r.RegisterUpstream(&config.UpstreamDNS{Name: "test", Protocol: "doh", Address: s.URL, Timeout: 5}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Resolve(context.Background(), "warm.test.", dns.TypeA, "test", nil); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	for _, name := range []string{"one.test.", "two.test."} {
		go func() {
			_, err := r.Resolve(context.Background(), name, dns.TypeA, "test", nil)
			done <- err
		}()
	}
	if first, second := <-started, <-started; first != 2 || second != 2 {
		t.Fatalf("HTTP versions = %d, %d", first, second)
	}
	if got := connections.Load(); got != 1 {
		t.Fatalf("DoH connections = %d, want 1", got)
	}
	release <- struct{}{}
	release <- struct{}{}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
func TestDoHFailureAndCancellation(t *testing.T) {
	for _, cancelRequest := range []bool{false, true} {
		t.Run(map[bool]string{false: "http-429", true: "cancel"}[cancelRequest], func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				close(started)
				select {
				case <-release:
					w.WriteHeader(http.StatusTooManyRequests)
				case <-req.Context().Done():
				}
			}))
			defer s.Close()
			defer close(release)
			r := NewResolver(0)
			defer r.CloseIdleConnections()
			transport := r.httpClient.Transport.(*http.Transport)
			transport.TLSClientConfig = s.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			if err := r.RegisterUpstream(&config.UpstreamDNS{Name: "test", Protocol: "doh", Address: s.URL, Timeout: 5}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := r.Resolve(ctx, "failure.test.", dns.TypeA, "test", nil)
				done <- err
			}()
			<-started
			if cancelRequest {
				cancel()
			} else {
				release <- struct{}{}
			}
			if err := <-done; err == nil || cancelRequest && !errors.Is(err, context.Canceled) {
				t.Fatalf("query error = %v", err)
			}
		})
	}
}

func TestDoHConnectionReuse(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		name := "http1"
		if http2 {
			name = "http2"
		}
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			var connections, closed atomic.Int32
			started := make(chan int, 1)
			release := make(chan struct{})
			s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if calls.Add(1) == 2 {
					started <- req.ProtoMajor
					<-release
				}
				query := new(dns.Msg)
				if err := query.Unpack(readRequestBody(t, req)); err != nil {
					t.Errorf("unpack query: %v", err)
					return
				}
				wire, err := testAnswer(query).Pack()
				if err != nil {
					t.Errorf("pack response: %v", err)
					return
				}
				_, _ = w.Write(wire)
			}))
			s.EnableHTTP2 = http2
			s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				switch state {
				case http.StateNew:
					connections.Add(1)
				case http.StateClosed:
					closed.Add(1)
				}
			}
			s.StartTLS()
			defer s.Close()
			defer close(release)
			r := NewResolver(0)
			transport := r.httpClient.Transport.(*http.Transport)
			transport.TLSClientConfig = s.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			if err := r.RegisterUpstream(&config.UpstreamDNS{Name: "doh", Protocol: "doh", Address: s.URL, Timeout: 5}); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Resolve(context.Background(), "one.example.", dns.TypeA, "doh", nil); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := r.Resolve(context.Background(), "two.example.", dns.TypeA, "doh", nil)
				done <- err
			}()
			major := <-started
			if http2 && major != 2 || !http2 && major != 1 {
				t.Fatalf("unexpected HTTP version: %d", major)
			}
			if got := connections.Load(); got != 1 {
				t.Fatalf("DoH connections = %d, want 1", got)
			}
			release <- struct{}{}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			r.CloseIdleConnections()
			deadline := time.Now().Add(time.Second)
			for closed.Load() != 1 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if got := closed.Load(); got != 1 {
				t.Fatalf("idle connections closed = %d, want 1", got)
			}
		})
	}
}
