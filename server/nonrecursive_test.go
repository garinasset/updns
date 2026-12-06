package server

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/garinasset/updns/config"
	"github.com/miekg/dns"
)

func TestNonRecursiveWireQueries(t *testing.T) {
	for _, strategy := range []config.QueryStrategy{config.StrategyStrict, config.StrategyConcurrent, config.StrategyOptimal} {
		t.Run(string(strategy), func(t *testing.T) {
			var recursive, nonrecursive atomic.Int32
			srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
				response := new(dns.Msg)
				response.SetReply(query)
				if query.RecursionDesired {
					recursive.Add(1)
					response.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: query.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.IPv4(192, 0, 2, 1)}}
				} else {
					nonrecursive.Add(1)
					switch query.Question[0].Name {
					case "referral.example.":
						response.Ns = []dns.RR{&dns.NS{Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeNS, Class: dns.ClassINET, Ttl: 60}, Ns: "ns.example."}}
						response.Extra = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "ns.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.IPv4(192, 0, 2, 53)}}
					case "cname.example.":
						response.Answer = []dns.RR{&dns.CNAME{Hdr: dns.RR_Header{Name: query.Question[0].Name, Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 60}, Target: "target.example."}}
					default:
						response.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: query.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.IPv4(192, 0, 2, 2)}}
					}
				}
				if err := w.WriteMsg(response); err != nil {
					t.Errorf("upstream reply: %v", err)
				}
			})
			srv.cfg.QueryStrategy = strategy
			srv.cfg.Rules = []config.Rule{{ID: "default", IgnoreDomainMatch: true, Upstreams: []string{"test"}, Action: "ipv4+ipv6", IPv4NFTSets: []string{"test4"}}}
			nft := &recordingNFTSetManager{added: map[string][]string{}, contents: map[string][]string{}}
			srv.nftMgr = nft
			if _, err := srv.Query("cached.example.", dns.TypeA); err != nil {
				t.Fatal(err)
			}
			for _, network := range []string{"udp", "tcp"} {
				t.Run(network, func(t *testing.T) {
					listener := &dns.Server{Handler: dns.HandlerFunc(srv.handleQuery)}
					var addr string
					var err error
					if network == "udp" {
						listener.PacketConn, err = net.ListenPacket("udp", "127.0.0.1:0")
						if err == nil {
							addr = listener.PacketConn.LocalAddr().String()
						}
					} else {
						listener.Listener, err = net.Listen("tcp", "127.0.0.1:0")
						if err == nil {
							addr = listener.Listener.Addr().String()
						}
					}
					if err != nil {
						t.Fatal(err)
					}
					ready := make(chan struct{})
					listener.NotifyStartedFunc = func() { close(ready) }
					go func() {
						if err := listener.ActivateAndServe(); err != nil {
							t.Errorf("downstream: %v", err)
						}
					}()
					<-ready
					defer listener.Shutdown()
					client := &dns.Client{Net: network, Timeout: time.Second}
					for _, name := range []string{"referral.example.", "cname.example.", "cached.example."} {
						query := new(dns.Msg)
						query.SetQuestion(name, dns.TypeA)
						query.RecursionDesired = false
						response, _, err := client.Exchange(query, addr)
						if err != nil {
							t.Fatal(err)
						}
						if response.RecursionDesired || !response.RecursionAvailable || response.Rcode != dns.RcodeSuccess {
							t.Fatalf("%s flags or code: %v", name, response)
						}
						switch name {
						case "referral.example.":
							if len(response.Answer) != 0 || len(response.Ns) != 1 || len(response.Extra) != 1 {
								t.Fatalf("referral lost: %v", response)
							}
						case "cname.example.":
							if len(response.Answer) != 1 || response.Answer[0].Header().Rrtype != dns.TypeCNAME {
								t.Fatalf("CNAME was followed: %v", response)
							}
						default:
							if len(response.Answer) != 1 || response.Answer[0].(*dns.A).A.String() != "192.0.2.2" {
								t.Fatalf("recursive cache was used: %v", response)
							}
						}
					}
					query := new(dns.Msg)
					query.SetQuestion("cached.example.", dns.TypeA)
					response, _, err := client.Exchange(query, addr)
					if err != nil || !response.RecursionDesired || !response.RecursionAvailable || len(response.Answer) != 1 || response.Answer[0].(*dns.A).A.String() != "192.0.2.1" {
						t.Fatalf("recursive cached reply: %v error=%v", response, err)
					}
				})
			}
			if recursive.Load() != 1 || nonrecursive.Load() != 6 || srv.GetCacheSize() != 1 {
				t.Fatalf("queries recursive=%d nonrecursive=%d cache=%d", recursive.Load(), nonrecursive.Load(), srv.GetCacheSize())
			}
			if nft.has("test4", "192.0.2.53") || !nft.has("test4", "192.0.2.2") {
				t.Fatalf("unexpected nftset content: %#v", nft.added)
			}
		})
	}
}

func TestNonRecursiveDoesNotWaitForRecursiveFlight(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		if query.RecursionDesired {
			close(started)
			<-release
		}
		writeFlightAnswer(t, w, query)
	})
	done := make(chan error, 1)
	go func() {
		_, err := srv.Query("flight.example.", dns.TypeA)
		done <- err
	}()
	<-started
	result, err := srv.queryNonRecursive("flight.example.", dns.TypeA, "")
	close(release)
	if err != nil || result == nil || result.CacheHit {
		t.Fatalf("nonrecursive result=%v error=%v", result, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestNonRecursiveConcurrentQueriesShareOnlyInflightResult(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		response := new(dns.Msg)
		response.SetReply(query)
		response.Ns = []dns.RR{&dns.NS{Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeNS, Class: dns.ClassINET, Ttl: 60}, Ns: "ns.example."}}
		response.Extra = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "ns.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.IPv4(192, 0, 2, 53)}}
		if err := w.WriteMsg(response); err != nil {
			t.Errorf("write upstream response: %v", err)
		}
	})
	const count = 24
	results := make(chan *QueryResult, count)
	errors := make(chan error, count)
	start := make(chan struct{})
	var launched sync.WaitGroup
	launched.Add(count)
	for i := 0; i < count; i++ {
		go func() {
			launched.Done()
			<-start
			result, err := srv.queryNonRecursive("shared.example.", dns.TypeA, "")
			results <- result
			errors <- err
		}()
	}
	launched.Wait()
	close(start)
	<-started
	time.Sleep(100 * time.Millisecond)
	releaseOnce.Do(func() { close(release) })
	var first *QueryResult
	for i := 0; i < count; i++ {
		result, err := <-results, <-errors
		if err != nil || result == nil || result.CacheHit || len(result.Authority) != 1 || len(result.Additional) != 1 {
			t.Fatalf("result=%v error=%v", result, err)
		}
		if first == nil {
			first = result
		} else if first.Authority[0] == result.Authority[0] || first.Additional[0] == result.Additional[0] {
			t.Fatal("waiters shared mutable DNS records")
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent upstream calls = %d, want 1", got)
	}
	if srv.GetCacheSize() != 0 {
		t.Fatal("nonrecursive response entered the cache")
	}
	if _, err := srv.queryNonRecursive("shared.example.", dns.TypeA, ""); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("completed response was reused: calls=%d", got)
	}
}

func TestNonRecursiveFlightSeparatesUpstreamRevisions(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		close(started)
		<-release
		writeFlightAnswer(t, w, query)
	})
	done := make(chan error, 1)
	go func() {
		_, err := srv.queryNonRecursive("revision.example.", dns.TypeA, "")
		done <- err
	}()
	<-started
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	upstream := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, query *dns.Msg) {
		writeFlightAnswer(t, w, query)
	}), NotifyStartedFunc: func() { close(ready) }}
	go func() { _ = upstream.ActivateAndServe() }()
	<-ready
	defer upstream.Shutdown()
	if err := srv.RegisterUpstream(&config.UpstreamDNS{Name: "test", Protocol: "udp", Address: pc.LocalAddr().String(), Timeout: 2}); err != nil {
		t.Fatal(err)
	}
	second := make(chan error, 1)
	go func() {
		_, err := srv.queryNonRecursive("revision.example.", dns.TypeA, "")
		second <- err
	}()
	select {
	case err := <-second:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("new upstream joined an outdated flight")
	}
	once.Do(func() { close(release) })
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestNonRecursiveFlightSeparatesQuestionTypes(t *testing.T) {
	started := make(chan uint16, 2)
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		started <- query.Question[0].Qtype
		<-release
		response := new(dns.Msg)
		response.SetReply(query)
		_ = w.WriteMsg(response)
	})
	done := make(chan error, 2)
	for _, queryType := range []uint16{dns.TypeA, dns.TypeAAAA} {
		go func(queryType uint16) {
			_, err := srv.queryNonRecursive("types.example.", queryType, "")
			done <- err
		}(queryType)
	}
	types := make(map[uint16]bool)
	for i := 0; i < 2; i++ {
		select {
		case qtype := <-started:
			types[qtype] = true
		case <-time.After(time.Second):
			t.Fatal("different query types did not reach the upstream separately")
		}
	}
	if !types[dns.TypeA] || !types[dns.TypeAAAA] {
		t.Fatalf("unexpected upstream query types: %v", types)
	}
	once.Do(func() { close(release) })
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestNonRecursiveFlightStopsOnServiceCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	srv := newFlightTestServer(t, func(dns.ResponseWriter, *dns.Msg) {
		close(started)
		<-release
	})
	done := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := srv.queryNonRecursive("cancel.example.", dns.TypeA, "")
			done <- err
		}()
	}
	<-started
	srv.cancel()
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want context cancellation", err)
			}
		case <-time.After(time.Second):
			t.Fatal("canceled query did not exit")
		}
	}
}

func TestRecursionAvailableOnUpstreamFailure(t *testing.T) {
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		response := new(dns.Msg)
		response.SetRcode(query, dns.RcodeServerFailure)
		if err := w.WriteMsg(response); err != nil {
			t.Errorf("upstream reply: %v", err)
		}
	})
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	listener := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(srv.handleQuery), NotifyStartedFunc: func() { close(ready) }}
	go func() {
		if err := listener.ActivateAndServe(); err != nil {
			t.Errorf("downstream: %v", err)
		}
	}()
	<-ready
	defer listener.Shutdown()
	for _, rd := range []bool{false, true} {
		query := new(dns.Msg)
		query.SetQuestion("failure.example.", dns.TypeA)
		query.RecursionDesired = rd
		response, _, err := (&dns.Client{Timeout: time.Second}).Exchange(query, pc.LocalAddr().String())
		if err != nil || !response.RecursionAvailable || response.RecursionDesired != rd || response.Rcode != dns.RcodeServerFailure {
			t.Fatalf("rd=%t response=%v err=%v", rd, response, err)
		}
	}
}

func TestRecursionAvailableWithoutUpstream(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.UpstreamDNS = nil
	cfg.Rules = []config.Rule{{ID: "blocked", IgnoreDomainMatch: true, Action: "nxdomain"}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	listener := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(srv.handleQuery), NotifyStartedFunc: func() { close((ready)) }}
	go func() {
		if err := listener.ActivateAndServe(); err != nil {
			t.Errorf("downstream: %v", err)
		}
	}()
	<-ready
	defer listener.Shutdown()
	for _, rd := range []bool{false, true} {
		query := new(dns.Msg)
		query.SetQuestion("blocked.example.", dns.TypeA)
		query.RecursionDesired = rd
		response, _, err := (&dns.Client{Timeout: time.Second}).Exchange(query, pc.LocalAddr().String())
		if err != nil || response.RecursionAvailable || response.RecursionDesired != rd || response.Rcode != dns.RcodeNameError {
			t.Fatalf("rd=%t response=%v err=%v", rd, response, err)
		}
	}
}
