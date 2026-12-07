package server

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/garinasset/updns/cache"
	"github.com/garinasset/updns/config"
	"github.com/miekg/dns"
)

func newFlightTestServer(t *testing.T, handler dns.HandlerFunc) *Server {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	upstream := &dns.Server{PacketConn: pc, Handler: handler, NotifyStartedFunc: func() { close(ready) }}
	go func() {
		if err := upstream.ActivateAndServe(); err != nil {
			t.Errorf("upstream: %v", err)
		}
	}()
	<-ready
	t.Cleanup(func() { _ = upstream.Shutdown() })
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.UpstreamDNS = []config.UpstreamDNS{{Name: "test", Protocol: "udp", Address: pc.LocalAddr().String(), Timeout: 2}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.RegisterUpstream(&cfg.UpstreamDNS[0]); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Stop() })
	return srv
}

func seedPreload(srv *Server, name string, remaining time.Duration) {
	now := time.Now()
	srv.cache.Set(name+":1", &cache.CacheEntry{
		Query: name, QueryType: dns.TypeA, TTL: 100, CreatedAt: now.Add(remaining - 100*time.Second),
		ExpireTime: now.Add(remaining), HitCount: 7,
	})
}

func writeFlightAnswer(t *testing.T, w dns.ResponseWriter, query *dns.Msg) {
	t.Helper()
	response := new(dns.Msg)
	response.SetReply(query)
	response.Answer = []dns.RR{&dns.A{
		Hdr: dns.RR_Header{Name: query.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 100},
		A:   net.IPv4(192, 0, 2, 1),
	}}
	if err := w.WriteMsg(response); err != nil {
		t.Errorf("write upstream: %v", err)
	}
}

func TestRuleECSCacheAndPreload(t *testing.T) {
	requests := make(chan string, 4)
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		requests <- clientSubnet(query)
		writeFlightAnswer(t, w, query)
	})
	prefix := netip.MustParsePrefix("203.0.113.42/24")
	srv.cfg.Rules = []config.Rule{{ID: "fallback", IgnoreDomainMatch: true, Upstreams: []string{"test"}, ECS: &prefix}}
	first, err := srv.Query("ecs.example.", dns.TypeA)
	if err != nil || first.CacheHit {
		t.Fatalf("first query: result=%v error=%v", first, err)
	}
	if got := <-requests; got != "203.0.113.0/24" {
		t.Fatalf("upstream ECS = %q", got)
	}
	second, err := srv.Query("ecs.example.", dns.TypeA)
	if err != nil || !second.CacheHit {
		t.Fatalf("cached query: result=%v error=%v", second, err)
	}
	select {
	case got := <-requests:
		t.Fatalf("cache hit queried upstream with ECS %q", got)
	default:
	}
	now := time.Now()
	srv.cache.Set("preload.example.:1", &cache.CacheEntry{
		Query: "preload.example.", QueryType: dns.TypeA, TTL: 100,
		CreatedAt: now.Add(-99 * time.Second), ExpireTime: now.Add(time.Second),
		Upstream: "test", Route: "r:fallback",
	})
	srv.preloadCacheEntries()
	select {
	case got := <-requests:
		if got != "203.0.113.0/24" {
			t.Fatalf("preload ECS = %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("preload did not query upstream")
	}
}

func TestEDNSCacheSharesCommonQueries(t *testing.T) {
	var calls atomic.Int32
	received := make(chan *dns.OPT, 16)
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		calls.Add(1)
		response := new(dns.Msg)
		response.SetReply(query)
		response.Answer = []dns.RR{&dns.A{
			Hdr: dns.RR_Header{Name: query.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 100},
			A:   net.IPv4(192, 0, 2, 1),
		}}
		if requestOPT := query.IsEdns0(); requestOPT != nil {
			received <- dns.Copy(requestOPT).(*dns.OPT)
			response.SetEdns0(1232, requestOPT.Do())
			response.IsEdns0().Option = append(response.IsEdns0().Option, &dns.EDNS0_SUBNET{
				Code: dns.EDNS0SUBNET, Family: 1, SourceNetmask: 24, SourceScope: 24,
				Address: net.IPv4(198, 51, 100, 0).To4(),
			})
		}
		if err := w.WriteMsg(response); err != nil {
			t.Errorf("write upstream: %v", err)
		}
	})
	prefix := netip.MustParsePrefix("198.51.100.0/24")
	srv.cfg.Rules = []config.Rule{{ID: "fallback", IgnoreDomainMatch: true, Upstreams: []string{"test"}, ECS: &prefix}}
	queryEDNS := func(opt *dns.OPT) (*QueryResult, error) {
		return srv.queryFromWithMembershipEDNS("edns-cache.example.", dns.TypeA, "", false, opt)
	}

	if result, err := srv.Query("edns-cache.example.", dns.TypeA); err != nil || result.CacheHit {
		t.Fatalf("initial non-EDNS query: result=%v error=%v", result, err)
	}
	plainOPT := &dns.OPT{Hdr: dns.RR_Header{Name: ".", Rrtype: dns.TypeOPT, Class: 1400}}
	first, err := queryEDNS(plainOPT)
	if err != nil || !first.CacheHit {
		t.Fatalf("initial EDNS query: result=%v error=%v", first, err)
	}
	plainOPT.SetUDPSize(512)
	second, err := queryEDNS(plainOPT)
	if err != nil || !second.CacheHit {
		t.Fatalf("same EDNS semantics with different UDP size: result=%v error=%v", second, err)
	}
	for _, rr := range second.Additional {
		if _, ok := rr.(*dns.OPT); ok {
			t.Fatal("cached result retained OPT")
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls after same EDNS query = %d, want 1", got)
	}

	doOPT := &dns.OPT{Hdr: dns.RR_Header{Name: ".", Rrtype: dns.TypeOPT, Class: 1232}}
	doOPT.SetDo(true)
	if result, err := queryEDNS(doOPT); err != nil || !result.CacheHit {
		t.Fatalf("initial DO query: result=%v error=%v", result, err)
	}
	doOPT.SetUDPSize(4096)
	if result, err := queryEDNS(doOPT); err != nil || !result.CacheHit {
		t.Fatalf("repeat DO query: result=%v error=%v", result, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls after DO variant = %d, want 1", got)
	}

	if result, err := srv.Query("edns-cache.example.", dns.TypeA); err != nil || !result.CacheHit {
		t.Fatalf("repeat non-EDNS query: result=%v error=%v", result, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls after non-EDNS cache hit = %d, want 1", got)
	}

	optionOPT := &dns.OPT{Hdr: dns.RR_Header{Name: ".", Rrtype: dns.TypeOPT, Class: 1232}}
	optionOPT.Option = []dns.EDNS0{&dns.EDNS0_LOCAL{Code: dns.EDNS0LOCALSTART, Data: []byte{1}}}
	if result, err := queryEDNS(optionOPT); err != nil || !result.CacheHit {
		t.Fatalf("initial option query: result=%v error=%v", result, err)
	}
	if result, err := queryEDNS(optionOPT); err != nil || !result.CacheHit {
		t.Fatalf("repeat option query: result=%v error=%v", result, err)
	}
	optionOPT.Option[0] = &dns.EDNS0_LOCAL{Code: dns.EDNS0LOCALSTART, Data: []byte{2}}
	if result, err := queryEDNS(optionOPT); err != nil || !result.CacheHit {
		t.Fatalf("different option payload: result=%v error=%v", result, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls after stripped option variants = %d, want 1", got)
	}

	entries := srv.cache.GetAllEntries()
	if len(entries) != 1 || entries[0].RequestOPT != nil {
		t.Fatalf("unexpected cached entries: %#v", entries)
	}
	dnssecEntry := entries[0]
	for len(received) > 0 {
		<-received
	}
	now := time.Now()
	dnssecEntry.TTL = 100
	dnssecEntry.CreatedAt = now.Add(-99 * time.Second)
	dnssecEntry.ExpireTime = now.Add(time.Second)
	srv.cache.Set(dnssecEntry.CacheKey, dnssecEntry)
	srv.preloadCacheEntries()
	select {
	case preloadOPT := <-received:
		if !preloadOPT.Do() {
			t.Fatal("EDNS prefetch did not retain the DO bit")
		}
		foundECS := false
		for _, option := range preloadOPT.Option {
			if ecs, ok := option.(*dns.EDNS0_SUBNET); ok && ecs.SourceNetmask == 24 {
				foundECS = true
			}
		}
		if !foundECS {
			t.Fatal("EDNS prefetch did not retain rule ECS")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("EDNS prefetch did not query upstream")
	}
}

func TestCacheRecordTypeSelection(t *testing.T) {
	var calls atomic.Int32
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		calls.Add(1)
		response := new(dns.Msg)
		response.SetReply(query)
		name := query.Question[0].Name
		switch query.Question[0].Qtype {
		case dns.TypeA:
			response.Answer = []dns.RR{
				&dns.CNAME{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 60}, Target: "target.example."},
				&dns.A{Hdr: dns.RR_Header{Name: "target.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.IPv4(192, 0, 2, 1)},
			}
		case dns.TypeTXT:
			response.Answer = []dns.RR{&dns.TXT{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 60}, Txt: []string{"test"}}}
		}
		if err := w.WriteMsg(response); err != nil {
			t.Errorf("write upstream: %v", err)
		}
	})
	for _, qtype := range []uint16{dns.TypeA, dns.TypeTXT} {
		first, err := srv.Query("selection.example.", qtype)
		if err != nil || first.CacheHit {
			t.Fatalf("first %s query: result=%#v error=%v", dns.Type(qtype), first, err)
		}
		second, err := srv.Query("selection.example.", qtype)
		if err != nil || second.CacheHit != (qtype == dns.TypeA) {
			t.Fatalf("second %s query: result=%#v error=%v", dns.Type(qtype), second, err)
		}
		if qtype == dns.TypeA && len(second.Records) != 2 {
			t.Fatalf("cached CNAME chain missing: %#v", second.Records)
		}
	}
	if calls.Load() != 3 || srv.cache.Size() != 1 {
		t.Fatalf("upstream calls=%d cache size=%d", calls.Load(), srv.cache.Size())
	}
}

func TestCacheRecordTypeSelectionFromConfig(t *testing.T) {
	for _, selected := range []uint16{dns.TypeTXT, dns.TypeANY} {
		t.Run(dns.Type(selected).String(), func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.CacheRR = []uint16{selected}
			cfg.UpstreamDNS = []config.UpstreamDNS{{Name: "test", Protocol: "udp", Address: startTestUpstream(t), Timeout: 2}}
			srv, err := NewServer(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Stop()
			if err := srv.RegisterUpstream(&cfg.UpstreamDNS[0]); err != nil {
				t.Fatal(err)
			}
			for _, qtype := range []uint16{dns.TypeA, dns.TypeTXT} {
				if _, err := srv.Query("configured.example.", qtype); err != nil {
					t.Fatal(err)
				}
				result, err := srv.Query("configured.example.", qtype)
				if err != nil || result.CacheHit != (qtype == selected) {
					t.Fatalf("type %s: result=%#v error=%v", dns.Type(qtype), result, err)
				}
			}
		})
	}
}

func TestUnselectedTypeSharesInFlightQueryWithoutCaching(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		response := new(dns.Msg)
		response.SetReply(query)
		response.Answer = []dns.RR{&dns.TXT{Hdr: dns.RR_Header{Name: query.Question[0].Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 60}, Txt: []string{"test"}}}
		if err := w.WriteMsg(response); err != nil {
			t.Errorf("write upstream: %v", err)
		}
	})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	results := make(chan error, 2)
	go func() { _, err := srv.Query("shared.example.", dns.TypeTXT); results <- err }()
	<-started
	go func() { _, err := srv.Query("shared.example.", dns.TypeTXT); results <- err }()
	select {
	case err := <-results:
		t.Fatalf("query returned before upstream response: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 || srv.cache.Size() != 0 {
		t.Fatalf("upstream calls=%d cache size=%d", calls.Load(), srv.cache.Size())
	}
	srv.preloadCacheEntries()
	if srv.preloading != 0 {
		t.Fatal("unselected type entered cache prefetch")
	}
	if _, err := srv.Query("shared.example.", dns.TypeTXT); err != nil || calls.Load() != 2 {
		t.Fatalf("subsequent query: calls=%d error=%v", calls.Load(), err)
	}
}

func TestExpiredClientsSharePreloadAndReportWait(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	var calls atomic.Int32
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		writeFlightAnswer(t, w, query)
	})
	defer unblock()
	seedPreload(srv, "wait.example.", -time.Second)
	srv.preloadCacheEntries()
	<-started
	const clients = 12
	results := make(chan *QueryResult, clients)
	for i := 0; i < clients; i++ {
		go func() {
			result, err := srv.Query("WAIT.example.", dns.TypeA)
			if err != nil {
				t.Errorf("wait: %v", err)
			}
			results <- result
		}()
	}
	select {
	case <-results:
		t.Fatal("expired answer served before refresh")
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	for i := 0; i < clients; i++ {
		select {
		case result := <-results:
			if result == nil || result.CacheHit || !result.PrefetchWait || len(result.Records) != 1 {
				t.Fatalf("incorrect waiting path: %#v", result)
			}
		case <-time.After(time.Second):
			t.Fatal("waiters not notified")
		}
	}
	if calls.Load() != 1 {
		t.Fatal("duplicate upstream queries")
	}
	entry, _ := srv.cache.Snapshot("wait.example.:1")
	if entry.HitCount != 7 {
		t.Fatal("wait counted as cache hit or history lost")
	}
	if result, _ := srv.Query("wait.example.", dns.TypeA); !result.CacheHit || result.PrefetchWait {
		t.Fatal("refreshed entry not usable")
	}
}

func TestPreloadFailureRetainsLiveEntryAndRetriesAtExpiry(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		if fail.Load() {
			response := new(dns.Msg)
			response.SetRcode(query, dns.RcodeServerFailure)
			if err := w.WriteMsg(response); err != nil {
				t.Errorf("write failure: %v", err)
			}
			return
		}
		writeFlightAnswer(t, w, query)
	})
	seedPreload(srv, "failed.example.", 10*time.Second)
	srv.preloadCacheEntries()
	srv.queryWG.Wait()
	if srv.cache.Size() != 1 {
		t.Fatal("failed prefetch deleted live entry")
	}
	srv.preloadCacheEntries()
	srv.queryMu.Lock()
	pending := srv.preloading
	srv.queryMu.Unlock()
	if pending != 0 {
		t.Fatal("failed live prefetch was immediately retried")
	}
	result, err := srv.Query("failed.example.", dns.TypeA)
	if err != nil || !result.CacheHit {
		t.Fatalf("live entry unavailable: %#v %v", result, err)
	}
	seedPreload(srv, "failed.example.", -time.Second)
	fail.Store(false)
	result, err = srv.Query("failed.example.", dns.TypeA)
	if err != nil || result.CacheHit {
		t.Fatalf("new query: %#v %v", result, err)
	}
	entry, _ := srv.cache.Snapshot("failed.example.:1")
	if entry.HitCount != 8 {
		t.Fatal("refresh lost hits on retained entry")
	}
}

func TestForegroundOwnsExpiredEntryAndPreservesHits(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		writeFlightAnswer(t, w, query)
	})
	defer unblock()
	seedPreload(srv, "foreground.example.", -time.Second)
	done := make(chan *QueryResult, 2)
	for i := 0; i < 2; i++ {
		go func() {
			result, err := srv.Query("foreground.example.", dns.TypeA)
			if err != nil {
				t.Errorf("foreground query: %v", err)
			}
			done <- result
		}()
	}
	<-started
	srv.preloadCacheEntries()
	select {
	case <-done:
		t.Fatal("expired entry served")
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	first, second := <-done, <-done
	if first == nil || second == nil || first.CacheHit || second.CacheHit ||
		first.PrefetchWait || second.PrefetchWait || calls.Load() != 1 {
		t.Fatal("foreground queries not merged or mislabeled")
	}
	first.Records[0].Header().Ttl = 0
	if second.Records[0].Header().Ttl != 100 {
		t.Fatal("waiters share mutable DNS records")
	}
	entry, _ := srv.cache.Snapshot("foreground.example.:1")
	if entry.HitCount != 7 {
		t.Fatal("expired foreground refresh lost count")
	}
}

func TestFailedPreloadWaitPreservesFailurePath(t *testing.T) {
	// An invalid reply (no question) fails; an upstream SERVFAIL is a valid winner.
	for _, invalid := range []bool{true, false} {
		t.Run(fmt.Sprintf("invalid=%t", invalid), func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
				close(started)
				<-release
				response := new(dns.Msg)
				response.SetRcode(query, dns.RcodeServerFailure)
				if invalid {
					response.Question = nil
				}
				if err := w.WriteMsg(response); err != nil {
					t.Errorf("write failure: %v", err)
				}
			})
			defer unblock()
			seedPreload(srv, "error.example.", -time.Second)
			srv.preloadCacheEntries()
			<-started
			done := make(chan *QueryResult, 1)
			go func() {
				result, err := srv.Query("error.example.", dns.TypeA)
				if (err != nil) != invalid {
					t.Errorf("error=%v, want failure=%t", err, invalid)
				}
				done <- result
			}()
			select {
			case <-done:
				t.Fatal("wait returned early")
			case <-time.After(50 * time.Millisecond):
			}
			unblock()
			result := <-done
			if result == nil || !result.PrefetchWait || (result.Error != "") != invalid || result.Rcode != dns.RcodeServerFailure {
				t.Fatalf("failed wait lost metadata: %#v", result)
			}
			if srv.cache.Size() != 0 {
				t.Fatal("failed wait left stale entry")
			}
		})
	}
}

func TestScanDoesNotWaitForSlowBatch(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{}, 2*preloadConcurrency(config.DefaultConfig().CacheSize))
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		calls.Add(1)
		started <- struct{}{}
		<-release
		writeFlightAnswer(t, w, query)
	})
	defer unblock()
	limit := preloadConcurrency(srv.cfg.CacheSize)
	for i := 0; i < 2*limit; i++ {
		seedPreload(srv, fmt.Sprintf("scan%d.example.", i), -time.Duration(i+1)*time.Second)
	}
	srv.preloadCacheEntries()
	for i := 0; i < limit; i++ {
		<-started
	}
	for i := 0; i < 10; i++ {
		srv.preloadCacheEntries()
	}
	if calls.Load() != int32(limit) {
		t.Fatal("scan exceeded global limit or duplicated requests")
	}
	unblock()
	srv.queryWG.Wait()
	srv.preloadCacheEntries()
	srv.queryWG.Wait()
	if calls.Load() != int32(2*limit) {
		t.Fatal("remaining pending tasks not scheduled")
	}
}

func TestPreloadSchedulerWakesForEarlierForegroundEntry(t *testing.T) {
	requests := make(chan string, 8)
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		name := query.Question[0].Name
		requests <- name
		response := new(dns.Msg)
		response.SetReply(query)
		ttl := uint32(100)
		if name == "early.example." {
			ttl = 1
		}
		response.Answer = []dns.RR{&dns.A{
			Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: ttl},
			A:   net.IPv4(192, 0, 2, 1),
		}}
		if err := w.WriteMsg(response); err != nil {
			t.Errorf("write upstream: %v", err)
		}
	})
	srv.preloadWG.Add(1)
	go func() {
		defer srv.preloadWG.Done()
		srv.preloadLoop()
	}()
	for _, name := range []string{"late.example.", "early.example."} {
		if _, err := srv.Query(name, dns.TypeA); err != nil {
			t.Fatal(err)
		}
		if got := <-requests; got != name {
			t.Fatalf("foreground query = %s, want %s", got, name)
		}
	}
	select {
	case got := <-requests:
		if got != "early.example." {
			t.Fatalf("prefetched %s instead of earlier entry", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler did not wake for earlier entry")
	}
}

func TestPreloadWakeOnlyForEarlierSchedule(t *testing.T) {
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		response := new(dns.Msg)
		response.SetReply(query)
		ttl := uint32(100)
		switch query.Question[0].Name {
		case "later.example.":
			ttl = 200
		case "early.example.":
			ttl = 10
		case "full.example.":
			ttl = 1
		}
		response.Answer = []dns.RR{&dns.A{
			Hdr: dns.RR_Header{Name: query.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: ttl},
			A:   net.IPv4(192, 0, 2, 1),
		}}
		if err := w.WriteMsg(response); err != nil {
			t.Errorf("write upstream: %v", err)
		}
	})
	for _, step := range []struct {
		name string
		wake bool
	}{
		{"first.example.", true},
		{"later.example.", false},
		{"early.example.", true},
	} {
		if _, err := srv.Query(step.name, dns.TypeA); err != nil {
			t.Fatal(err)
		}
		select {
		case <-srv.preloadWake:
			if !step.wake {
				t.Fatalf("%s caused an unnecessary wake", step.name)
			}
		default:
			if step.wake {
				t.Fatalf("%s did not wake the scheduler", step.name)
			}
		}
	}

	seedPreload(srv, "background.example.", -time.Second)
	srv.preloadCacheEntries()
	srv.queryWG.Wait()
	select {
	case <-srv.preloadWake:
		t.Fatal("non-full prefetch with a later refresh caused an unnecessary wake")
	default:
	}

	srv.queryMu.Lock()
	srv.preloading = preloadConcurrency(srv.cfg.CacheSize)
	srv.queryMu.Unlock()
	if _, err := srv.Query("full.example.", dns.TypeA); err != nil {
		t.Fatal(err)
	}
	select {
	case <-srv.preloadWake:
		t.Fatal("full scheduler woke before a slot was released")
	default:
	}
	srv.queryMu.Lock()
	srv.preloading = 0
	srv.queryMu.Unlock()
}

func TestPreloadSchedulerImmediatelyFillsFreedSlot(t *testing.T) {
	started := make(chan struct{}, 32)
	releaseOne := make(chan struct{}, 1)
	releaseAll := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(releaseAll) }) }
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		started <- struct{}{}
		select {
		case <-releaseOne:
		case <-releaseAll:
		}
		writeFlightAnswer(t, w, query)
	})
	defer unblock()
	limit := preloadConcurrency(srv.cfg.CacheSize)
	for i := 0; i <= limit; i++ {
		seedPreload(srv, fmt.Sprintf("slot%d.example.", i), -time.Second)
	}
	srv.preloadCacheEntries()
	for i := 0; i < limit; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("initial prefetch did not start")
		}
	}
	srv.preloadWG.Add(1)
	go func() {
		defer srv.preloadWG.Done()
		srv.preloadLoop()
	}()
	releaseOne <- struct{}{}
	select {
	case <-started:
	case <-time.After(90 * time.Millisecond):
		t.Fatal("scheduler did not immediately fill freed slot")
	}
	srv.queryMu.Lock()
	if srv.preloading > limit {
		t.Errorf("preloads %d exceed limit %d", srv.preloading, limit)
	}
	srv.queryMu.Unlock()
}

func TestPreloadSchedulerRetriesFailedEntryAtExpiry(t *testing.T) {
	requests := make(chan struct{}, 4)
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		requests <- struct{}{}
		response := new(dns.Msg)
		response.SetRcode(query, dns.RcodeServerFailure)
		if err := w.WriteMsg(response); err != nil {
			t.Errorf("write upstream: %v", err)
		}
	})
	seedPreload(srv, "retry.example.", 500*time.Millisecond)
	srv.preloadWG.Add(1)
	go func() {
		defer srv.preloadWG.Done()
		srv.preloadLoop()
	}()
	select {
	case <-requests:
	case <-time.After(2 * time.Second):
		t.Fatal("initial prefetch did not start")
	}
	select {
	case <-requests:
		t.Fatal("failed prefetch retried before expiry")
	case <-time.After(200 * time.Millisecond):
	}
	select {
	case <-requests:
	case <-time.After(2 * time.Second):
		t.Fatal("failed prefetch was not retried at expiry")
	}
}

func TestClearCancelsWaitersAndPreventsResurrection(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		close(started)
		<-release
		writeFlightAnswer(t, w, query)
	})
	defer unblock()
	seedPreload(srv, "clear.example.", -time.Second)
	srv.preloadCacheEntries()
	<-started
	srv.ClearCache()
	srv.queryWG.Wait()
	if srv.cache.Size() != 0 {
		t.Fatal("clear resurrected cache")
	}
	srv.queryMu.Lock()
	if len(srv.flights) != 0 || srv.preloading != 0 {
		t.Error("clear retained task pool")
	}
	srv.queryMu.Unlock()
}

func TestPrefetchWaitLog(t *testing.T) {
	result := &QueryResult{Domain: "wait.example.", QueryType: "A", PrefetchWait: true}
	if got := FormatQueryLog("SRV", result, "", ""); !strings.Contains(got, "→ Prefetch Hit →") {
		t.Fatalf("missing waiting path: %s", got)
	}
}

func BenchmarkPreloadIdleSchedule(b *testing.B) {
	srv, err := NewServer(config.DefaultConfig())
	if err != nil {
		b.Fatal(err)
	}
	defer srv.Stop()
	for i := 0; i < 1500; i++ {
		seedPreload(srv, fmt.Sprintf("bench%d.example.", i), time.Hour)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		srv.preloadCacheEntries()
	}
}

func TestCacheSeparatesClassAndCheckingDisabled(t *testing.T) {
	var calls atomic.Int32
	received := make(chan *dns.Msg, 8)
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		calls.Add(1)
		received <- query.Copy()
		response := new(dns.Msg)
		response.SetReply(query)
		response.Answer = []dns.RR{&dns.TXT{
			Hdr: dns.RR_Header{Name: query.Question[0].Name, Rrtype: dns.TypeTXT, Class: query.Question[0].Qclass, Ttl: 100},
			Txt: []string{fmt.Sprintf("%d-%t", query.Question[0].Qclass, query.CheckingDisabled)},
		}}
		response.SetEdns0(1232, true)
		if err := w.WriteMsg(response); err != nil {
			t.Errorf("write upstream: %v", err)
		}
	})
	srv.cacheTypes[dns.TypeTXT] = struct{}{}
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	listener := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(srv.handleQuery), NotifyStartedFunc: func() { close(ready) }}
	go func() { _ = listener.ActivateAndServe() }()
	<-ready
	defer listener.Shutdown()
	client := &dns.Client{Net: "udp", Timeout: time.Second}
	for _, tc := range []struct {
		class uint16
		cd    bool
	}{{dns.ClassINET, false}, {dns.ClassCHAOS, false}, {dns.ClassINET, true}, {dns.ClassCHAOS, true}} {
		for i := 0; i < 2; i++ {
			query := new(dns.Msg)
			query.SetQuestion("class.example.", dns.TypeTXT)
			query.Question[0].Qclass = tc.class
			query.CheckingDisabled = tc.cd
			response, _, err := client.Exchange(query, pc.LocalAddr().String())
			if err != nil || response.Rcode != dns.RcodeSuccess || response.CheckingDisabled != tc.cd ||
				len(response.Answer) != 1 || response.Answer[0].Header().Class != tc.class ||
				response.Answer[0].(*dns.TXT).Txt[0] != fmt.Sprintf("%d-%t", tc.class, tc.cd) {
				t.Fatalf("class %d CD %t: response=%v err=%v", tc.class, tc.cd, response, err)
			}
		}
		upstream := <-received
		if upstream.Question[0].Qclass != tc.class || upstream.CheckingDisabled != tc.cd || upstream.IsEdns0() == nil || !upstream.IsEdns0().Do() {
			t.Fatalf("unexpected upstream query: %v", upstream)
		}
	}
	if calls.Load() != 4 {
		t.Fatalf("upstream calls = %d, want four class/CD variants", calls.Load())
	}
	for _, entry := range srv.cache.GetAllEntries() {
		if entry.QueryClass == dns.ClassCHAOS && entry.CheckingDisabled {
			now := time.Now()
			entry.TTL, entry.CreatedAt, entry.ExpireTime = 100, now.Add(-99*time.Second), now.Add(time.Second)
			srv.cache.Set(entry.CacheKey, entry)
			srv.preloadCacheEntries()
			select {
			case query := <-received:
				if query.Question[0].Qclass != dns.ClassCHAOS || !query.CheckingDisabled {
					t.Fatalf("prefetch lost class or CD: %v", query)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("prefetch did not reach upstream")
			}
			return
		}
	}
	t.Fatal("missing CH/CD cache entry")
}

func TestDNSSECResponseAssemblyFromSharedCache(t *testing.T) {
	var calls atomic.Int32
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		calls.Add(1)
		name := query.Question[0].Name
		response := new(dns.Msg)
		response.SetReply(query)
		sig := &dns.RRSIG{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeRRSIG, Class: dns.ClassINET, Ttl: 100},
			TypeCovered: dns.TypeA, Algorithm: 8, Labels: 2, OrigTtl: 100, Expiration: 2000000000, Inception: 1700000000, KeyTag: 1, SignerName: "example.", Signature: "AQ=="}
		switch {
		case name == "missing.example.":
			response.Rcode = dns.RcodeNameError
			response.Ns = []dns.RR{
				&dns.SOA{Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 100}, Ns: "ns.example.", Mbox: "hostmaster.example.", Minttl: 100},
				&dns.NSEC{Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeNSEC, Class: dns.ClassINET, Ttl: 100}, NextDomain: "z.example.", TypeBitMap: []uint16{dns.TypeSOA, dns.TypeNSEC, dns.TypeRRSIG}},
				sig,
			}
		case query.Question[0].Qtype == dns.TypeRRSIG:
			response.Answer = []dns.RR{sig}
		default:
			response.Answer = []dns.RR{
				&dns.A{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 100}, A: net.IPv4(192, 0, 2, 1)},
				sig,
			}
		}
		response.SetEdns0(1232, true)
		if err := w.WriteMsg(response); err != nil {
			t.Errorf("write upstream: %v", err)
		}
	})
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	listener := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(srv.handleQuery), NotifyStartedFunc: func() { close(ready) }}
	go func() { _ = listener.ActivateAndServe() }()
	<-ready
	defer listener.Shutdown()
	client := &dns.Client{Net: "udp", Timeout: time.Second}
	exchange := func(name string, qtype uint16, edns, do bool) *dns.Msg {
		t.Helper()
		query := new(dns.Msg)
		query.SetQuestion(name, qtype)
		if edns {
			query.SetEdns0(1232, do)
		}
		response, _, err := client.Exchange(query, pc.LocalAddr().String())
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	for _, name := range []string{"signed.example.", "missing.example."} {
		plain := exchange(name, dns.TypeA, false, false)
		if plain.IsEdns0() != nil {
			t.Fatalf("plain response has OPT: %v", plain)
		}
		for _, rr := range append(plain.Answer, plain.Ns...) {
			if rr.Header().Rrtype == dns.TypeRRSIG || rr.Header().Rrtype == dns.TypeNSEC {
				t.Fatalf("plain response contains DNSSEC proof: %v", plain)
			}
		}
		edns := exchange(name, dns.TypeA, true, false)
		if edns.IsEdns0() == nil || edns.IsEdns0().Do() {
			t.Fatalf("DO=0 response has wrong OPT: %v", edns)
		}
		for _, rr := range append(edns.Answer, edns.Ns...) {
			if rr.Header().Rrtype == dns.TypeRRSIG || rr.Header().Rrtype == dns.TypeNSEC {
				t.Fatalf("DO=0 response contains DNSSEC proof: %v", edns)
			}
		}
		secure := exchange(name, dns.TypeA, true, true)
		if secure.IsEdns0() == nil || !secure.IsEdns0().Do() {
			t.Fatalf("DO response missing OPT: %v", secure)
		}
		foundSig, foundNSEC := false, false
		for _, rr := range append(secure.Answer, secure.Ns...) {
			foundSig = foundSig || rr.Header().Rrtype == dns.TypeRRSIG
			foundNSEC = foundNSEC || rr.Header().Rrtype == dns.TypeNSEC
		}
		if !foundSig || (name == "missing.example." && !foundNSEC) {
			t.Fatalf("DO cache hit missing DNSSEC records: %v", secure)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want two shared cache entries", calls.Load())
	}
	explicit := exchange("signed.example.", dns.TypeRRSIG, false, false)
	if len(explicit.Answer) != 1 || explicit.Answer[0].Header().Rrtype != dns.TypeRRSIG {
		t.Fatalf("explicit RRSIG query was filtered: %v", explicit)
	}
}
