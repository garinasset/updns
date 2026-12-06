package resolver

import (
	"context"
	"fmt"
	"net"
	"testing"

	"github.com/garinasset/updns/config"
	"github.com/miekg/dns"
)

func BenchmarkConcurrentHealth(b *testing.B) {
	r := NewResolver(0)
	ctx := context.Background()
	names := []string{"one", "two", "three", "four"}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			name := names[i%len(names)]
			if !r.allow(name) {
				b.Error("healthy upstream was paused")
			}
			r.record(ctx, name, nil)
			i++
		}
	})
}

func BenchmarkConcurrentSelectionKey(b *testing.B) {
	names := []string{"local-resolv-1", "Tencent-UDP", "Tencent-DoH", "Cloudflare-DoH"}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = UpstreamGroupKey(names)
		}
	})
}

func BenchmarkConcurrentUDPQueries(b *testing.B) {
	for _, count := range []int{1, 4} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			conn, err := net.ListenPacket("udp", "127.0.0.1:0")
			if err != nil {
				b.Fatal(err)
			}
			ready := make(chan struct{})
			upstream := &dns.Server{
				PacketConn:        conn,
				NotifyStartedFunc: func() { close(ready) },
				Handler: dns.HandlerFunc(func(w dns.ResponseWriter, query *dns.Msg) {
					if err := w.WriteMsg(testAnswer(query)); err != nil {
						b.Errorf("write upstream response: %v", err)
					}
				}),
			}
			go func() {
				if err := upstream.ActivateAndServe(); err != nil {
					b.Errorf("serve upstream: %v", err)
				}
			}()
			<-ready
			defer upstream.Shutdown()
			r := NewResolver(0)
			names := make([]string, count)
			for i := range names {
				names[i] = fmt.Sprintf("upstream-%d", i)
				if err := r.RegisterUpstream(&config.UpstreamDNS{
					Name: names[i], Protocol: "udp", Address: conn.LocalAddr().String(), Timeout: 2,
				}); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if _, _, err := r.ResolveConcurrent(context.Background(), "www.example.", dns.TypeA, names, nil); err != nil {
						b.Error(err)
					}
				}
			})
		})
	}
}
