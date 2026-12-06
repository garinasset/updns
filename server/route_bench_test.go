package server

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/garinasset/updns/cache"
	"github.com/garinasset/updns/config"
	"github.com/garinasset/updns/rules"
	"github.com/miekg/dns"
)

func BenchmarkQueryRouting(b *testing.B) {
	for _, ruleCount := range []int{1, 32} {
		for _, path := range []string{"cache", "nxdomain", "zeroip", "local", "upstream", "bound-cache", "bound-upstream"} {
			b.Run(fmt.Sprintf("%d-rules/%s", ruleCount, path), func(b *testing.B) {
				cfg := config.DefaultConfig()
				cfg.UseLocalResolv = false
				for i := 1; i < ruleCount; i++ {
					cfg.Rules = append(cfg.Rules, config.Rule{ID: fmt.Sprint(i), DomainLists: []string{"miss"}})
				}

				action := "ipv4+ipv6"
				if path == "nxdomain" || path == "zeroip" {
					action = path
				}
				cfg.Rules = append(cfg.Rules, config.Rule{ID: "match", DomainLists: []string{"match"}, Action: action, Upstreams: []string{"test"}})
				srv, err := NewServer(cfg)
				if err != nil {
					b.Fatal(err)
				}
				defer srv.Stop()
				dir := b.TempDir()
				for name, content := range map[string]string{"match": "matched.test\n", "miss": "absent.test\n", "bound": "bound-origin.test\n"} {
					path := filepath.Join(dir, name)
					if err := os.WriteFile(path, []byte(content), 0600); err != nil {
						b.Fatal(err)
					}
					if err := srv.LoadDomainList(name, path); err != nil {
						b.Fatal(err)
					}
				}
				if path == "local" {
					hosts := filepath.Join(dir, "hosts")
					if err := os.WriteFile(hosts, []byte("192.0.2.1 matched.test\n"), 0600); err != nil {
						b.Fatal(err)
					}
					srv.local = newLocalDNS(filepath.Join(dir, "missing-config"))
					srv.local.configured = true
					srv.local.settings = config.LocalDNSConfig{HostsFiles: []string{hosts}}
				} else {
					srv.local = nil
				}
				if path == "bound-cache" || path == "bound-upstream" {
					srv.cfg.Rules = append([]config.Rule{{ID: "bound", DomainLists: []string{"bound"}, Action: "ipv4+ipv6", Upstreams: []string{"test"}}}, srv.cfg.Rules...)
					if err := srv.bindings.replace(srv, bindingSource{"bound-origin.test.", dns.TypeHTTPS}, "bound",
						[]bindingTarget{{name: "matched.test.", hops: 1}}); err != nil {
						b.Fatal(err)
					}
				}
				if path == "cache" || path == "upstream" || path == "bound-cache" || path == "bound-upstream" {
					pc, err := net.ListenPacket("udp", "127.0.0.1:0")
					if err != nil {
						b.Fatal(err)
					}
					ready := make(chan struct{})
					upstream := &dns.Server{
						PacketConn: pc, NotifyStartedFunc: func() { close(ready) },
						Handler: dns.HandlerFunc(func(w dns.ResponseWriter, query *dns.Msg) {
							response := new(dns.Msg)
							response.SetReply(query)
							response.Answer = []dns.RR{&dns.A{
								Hdr: dns.RR_Header{Name: query.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 3600},
								A:   net.IPv4(192, 0, 2, 1),
							}}
							if err := w.WriteMsg(response); err != nil {
								b.Errorf("upstream: %v", err)
							}
						}),
					}
					go func() {
						if err := upstream.ActivateAndServe(); err != nil {
							b.Errorf("upstream: %v", err)
						}
					}()
					<-ready
					defer upstream.Shutdown()
					if err := srv.RegisterUpstream(&config.UpstreamDNS{Name: "test", Protocol: "udp", Address: pc.LocalAddr().String(), Timeout: 1}); err != nil {
						b.Fatal(err)
					}
					if path == "upstream" || path == "bound-upstream" {
						srv.cache = nil
					}
				}
				first, err := srv.Query("matched.test.", dns.TypeA)
				if err != nil || first == nil {
					b.Fatalf("warm query: %v", err)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					result, err := srv.Query("matched.test.", dns.TypeA)
					if err != nil || result == nil {
						b.Fatalf("query: %v", err)
					}
				}
				b.StopTimer()
			})
		}
	}
}

func BenchmarkDynamicBindingUpdate(b *testing.B) {
	for _, count := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			cfg := config.DefaultConfig()
			cfg.Rules = []config.Rule{{ID: "source", DomainLists: []string{"list"}}}
			srv, err := NewServer(cfg)
			if err != nil {
				b.Fatal(err)
			}

			defer srv.Stop()
			list, err := rules.PrepareDomainList(strings.NewReader(strings.Repeat("root.test\n", count+1)), false)
			if err != nil {
				b.Fatal(err)
			}
			srv.matcher.ReplaceDomainList("list", list)
			for i := 0; i < count; i++ {
				srv.bindings.setObservation(bindingSource{fmt.Sprintf("s%d.root.test.", i), dns.TypeHTTPS},
					bindingObservation{"source", []bindingTarget{{fmt.Sprintf("t%d.other.test.", i), 1}}})
			}
			active, entries, links, err := srv.bindings.rebuild(srv, srv.bindings.sources)
			if err != nil {
				b.Fatal(err)
			}
			srv.bindings.sources, srv.bindings.entries, srv.bindings.links = active, entries, links
			srv.bindings.size.Store(int64(len(entries)))
			source := bindingSource{"s0.root.test.", dns.TypeHTTPS}
			i := 0
			b.ReportAllocs()
			for b.Loop() {
				i ^= 1
				if err := srv.bindings.replace(srv, source, "source", []bindingTarget{{fmt.Sprintf("new%d.other.test.", i), 1}}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkServiceStatus(b *testing.B) {
	for _, all := range []bool{false, true} {
		b.Run(fmt.Sprintf("all=%t", all), func(b *testing.B) {
			cfg := config.DefaultConfig()
			srv, err := NewServer(cfg)
			if err != nil {
				b.Fatal(err)
			}
			defer srv.Stop()
			for i := 0; i < cfg.CacheSize; i++ {
				name := fmt.Sprintf("%04d.example.", i)
				srv.cache.Set(name, &cache.CacheEntry{
					Query: name, QueryType: dns.TypeA, TTL: 3600,
					ExpireTime: time.Now().Add(time.Hour), HitCount: i % 23,
				})
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				srv.status(all)
			}
		})
	}
}

func BenchmarkQueryCachedParallel(b *testing.B) {
	for _, records := range []int{1, 16} {
		b.Run(fmt.Sprint(records), func(b *testing.B) {
			cfg := config.DefaultConfig()
			srv, err := NewServer(cfg)
			if err != nil {
				b.Fatal(err)
			}
			defer srv.Stop()
			srv.local = nil
			entry := &cache.CacheEntry{
				Query: "example.test.", QueryType: dns.TypeA, TTL: 3600,
				CreatedAt: time.Now(), ExpireTime: time.Now().Add(time.Hour),
			}
			for i := 0; i < records; i++ {
				entry.Answers = append(entry.Answers, &dns.A{
					Hdr: dns.RR_Header{Name: entry.Query, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 3600},
					A:   net.IPv4(192, 0, 2, byte(i)),
				})
			}
			srv.cache.Set("example.test.:1", entry)
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if _, err := srv.Query("example.test.", dns.TypeA); err != nil {
						b.Error(err)
					}
				}

			})
		})
	}
}

func BenchmarkProcessResponse(b *testing.B) {
	cfg := config.DefaultConfig()
	srv, err := NewServer(cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer srv.Stop()
	msg := &dns.Msg{}
	for i := 0; i < 16; i++ {
		msg.Answer = append(msg.Answer, &dns.A{
			Hdr: dns.RR_Header{Name: "example.test.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
			A:   net.IPv4(192, 0, 2, byte(i)),
		})
	}
	route := queryRoute{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		result := srv.metadataFor("example.test.", dns.TypeA, route)
		srv.processResponse(result, dns.TypeA, msg)
	}
}
