package resolver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/garinasset/updns/config"
	"github.com/miekg/dns"
)

func TestSocketCountsDNSCancellation(t *testing.T) {
	for _, protocol := range []string{"udp", "tcp"} {
		t.Run(protocol, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			address := startDNSUpstream(t, protocol, "127.0.0.1:0", func(dns.ResponseWriter, *dns.Msg) {
				close(started)
				<-release
			})
			r := NewResolver(0)
			if err := r.RegisterUpstream(&config.UpstreamDNS{Name: "test", Protocol: protocol, Address: address, Timeout: 5}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := r.Resolve(ctx, "www.example.", dns.TypeA, "test", nil)
				done <- err
			}()
			<-started
			want := UpstreamSockets{}
			if protocol == "udp" {
				want.UDP = 1
			} else {
				want.TCP = 1
			}
			if got := r.UpstreamSockets(); got != want {
				t.Fatalf("active sockets = %+v, want %+v", got, want)
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("resolve error = %v", err)
			}
			if got := r.UpstreamSockets(); got != (UpstreamSockets{}) {
				t.Fatalf("sockets after cancellation = %+v", got)
			}
		})
	}
}

func TestSocketCountsDoHReuse(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		name := "http1"
		if http2 {
			name = "http2"
		}
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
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
			if got := r.UpstreamSockets(); got.DoH != 1 {
				t.Fatalf("idle connection not counted: %+v", got)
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
			if got := r.UpstreamSockets(); got.DoH != 1 {
				t.Fatalf("connection not reused: %+v", got)
			}
			release <- struct{}{}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			r.CloseIdleConnections()
			deadline := time.Now().Add(time.Second)
			for r.UpstreamSockets().DoH != 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if got := r.UpstreamSockets(); got.DoH != 0 {
				t.Fatalf("idle connection not closed: %+v", got)
			}
		})
	}
}
