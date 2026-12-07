package server

import (
	"fmt"
	"maps"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/garinasset/updns/cache"
	"github.com/garinasset/updns/config"
	"github.com/garinasset/updns/rules"
	"github.com/miekg/dns"
)

func startScriptedUpstream(t *testing.T, answer func(dns.Question) []dns.RR) string {
	t.Helper()
	packetConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &dns.Server{
		PacketConn: packetConn,
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, request *dns.Msg) {
			response := new(dns.Msg)
			response.SetReply(request)
			response.Answer = answer(request.Question[0])
			_ = w.WriteMsg(response)
		}),
	}
	go func() { _ = server.ActivateAndServe() }()
	t.Cleanup(func() { _ = server.Shutdown() })
	return packetConn.LocalAddr().String()
}

func httpsRecord(name, target string, ttl uint32, hints ...net.IP) *dns.HTTPS {
	record := &dns.HTTPS{SVCB: dns.SVCB{
		Hdr:      dns.RR_Header{Name: name, Rrtype: dns.TypeHTTPS, Class: dns.ClassINET, Ttl: ttl},
		Priority: 1, Target: target,
		Value: []dns.SVCBKeyValue{&dns.SVCBAlpn{Alpn: []string{"h3"}}},
	}}
	var v4, v6 []net.IP
	for _, hint := range hints {
		if hint.To4() != nil {
			v4 = append(v4, hint)
		} else {
			v6 = append(v6, hint)
		}
	}
	if len(v4) > 0 {
		record.Value = append(record.Value, &dns.SVCBIPv4Hint{Hint: v4})
	}
	if len(v6) > 0 {
		record.Value = append(record.Value, &dns.SVCBIPv6Hint{Hint: v6})
	}
	return record
}

// addressUpstream answers A queries with ip and HTTPS queries from https.
func addressUpstream(t *testing.T, ip string, https map[string]dns.RR) string {
	return startScriptedUpstream(t, func(q dns.Question) []dns.RR {
		switch q.Qtype {
		case dns.TypeA:
			return []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300}, A: net.ParseIP(ip)}}
		case dns.TypeHTTPS:
			if rr := https[q.Name]; rr != nil {
				return []dns.RR{dns.Copy(rr)}
			}
		}
		return nil
	})
}

type bindingFixture struct {
	srv *Server
	nft *recordingNFTSetManager
}

// newBindingFixture builds rules Y (y.test), Z (z.test), X (x.test),
// BLOCK (block.test, nxdomain) and a fallback rule F, each with its own
// upstream answering A queries with a distinct address.
func newBindingFixture(t *testing.T, bindingLimit int, https map[string]dns.RR) *bindingFixture {
	t.Helper()
	dir := t.TempDir()
	lists := map[string]string{"y": "y.test\n", "z": "z.test\n", "x": "x.test\n", "block": "block.test\n"}
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.CacheEnabled = true
	cfg.CacheSize = 64
	for name, content := range lists {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		cfg.DomainLists = append(cfg.DomainLists, config.DomainList{Name: name, File: path})
	}
	cfg.Rules = []config.Rule{
		{ID: "Y", DomainLists: []string{"y"}, Upstreams: []string{"uy"}, Action: "ipv4+ipv6", IPv4NFTSets: []string{"y4"}},
		{ID: "Z", DomainLists: []string{"z"}, Upstreams: []string{"uz"}, Action: "ipv4+ipv6", IPv4NFTSets: []string{"z4"}},
		{ID: "X", DomainLists: []string{"x"}, Upstreams: []string{"ux"}, Action: "ipv4+ipv6", IPv4NFTSets: []string{"x4"}},
		{ID: "BLOCK", DomainLists: []string{"block"}, Action: "nxdomain"},
		{ID: "F", IgnoreDomainMatch: true, Upstreams: []string{"uf"}, Action: "ipv4+ipv6"},
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Stop() })
	nft := &recordingNFTSetManager{added: map[string][]string{}, contents: map[string][]string{}}
	srv.nftMgr = nft
	for name, ip := range map[string]string{"uy": "198.51.100.1", "uz": "198.51.100.2", "ux": "198.51.100.3", "uf": "203.0.113.1"} {
		if err := srv.RegisterUpstream(&config.UpstreamDNS{Name: name, Address: addressUpstream(t, ip, https), Protocol: "udp", Timeout: 1}); err != nil {
			t.Fatal(err)
		}
	}
	for _, list := range cfg.DomainLists {
		if err := srv.LoadDomainList(list.Name, list.File); err != nil {
			t.Fatal(err)
		}
	}
	if bindingLimit == 1 {
		for _, name := range []string{"z", "x", "block"} {
			srv.matcher.ClearDomainList(name)
		}
	}
	return &bindingFixture{srv: srv, nft: nft}
}

func (f *bindingFixture) query(t *testing.T, name string, qtype uint16) *QueryResult {
	t.Helper()
	result, err := f.srv.queryFrom(name, qtype, "")
	if err != nil || result == nil {
		t.Fatalf("query %s %s failed: %v", name, dns.TypeToString[qtype], err)
	}
	return result
}

func addressOf(t *testing.T, result *QueryResult) string {
	t.Helper()
	if len(result.Answers) != 1 {
		t.Fatalf("expected one address for %s, got %v", result.Domain, result.Answers)
	}
	return result.Answers[0]
}

func TestServiceHintsFilteredAndWrittenToSets(t *testing.T) {
	f := newBindingFixture(t, 0, map[string]dns.RR{
		"www.y.test.": httpsRecord("www.y.test.", ".", 300, net.ParseIP("192.0.2.7"), net.ParseIP("2001:db8::7")),
	})
	f.srv.cfg.Rules[0].Action = "ipv4only"
	result := f.query(t, "www.y.test.", dns.TypeHTTPS)
	if len(result.Records) != 1 {
		t.Fatalf("HTTPS record not returned: %v", result.Records)
	}
	_, hint4, hint6 := filterServiceHints(result.Records[0], true, true)
	if !slices.Equal(hint4, []string{"192.0.2.7"}) || len(hint6) != 0 {
		t.Fatalf("hints = %v %v, want only the IPv4 hint", hint4, hint6)
	}
	if !f.nft.has("y4", "192.0.2.7") {
		t.Fatalf("IPv4 hint not written to y4: %v", f.nft.added)
	}
	if record := result.Records[0].(*dns.HTTPS); len(record.Value) != 2 {
		t.Fatalf("non-address parameters were not preserved: %v", record)
	}
}

func TestServiceTargetFollowsOriginRule(t *testing.T) {
	f := newBindingFixture(t, 0, map[string]dns.RR{
		"www.y.test.": httpsRecord("www.y.test.", "cdn.other.test.", 300),
	})
	// Cached under the fallback rule before any binding exists.
	if got := addressOf(t, f.query(t, "cdn.other.test.", dns.TypeA)); got != "203.0.113.1" {
		t.Fatalf("unbound target resolved to %s", got)
	}
	https := f.query(t, "www.y.test.", dns.TypeHTTPS)
	if len(https.Records) != 1 {
		t.Fatalf("HTTPS record with a bindable target was dropped: %v", https.Records)
	}
	target := f.query(t, "cdn.other.test.", dns.TypeA)
	if got := addressOf(t, target); got != "198.51.100.1" || target.MatchedRule != "Y" || target.CacheHit {
		t.Fatalf("bound target = %s via %s (cache hit %v), want Y's upstream", got, target.MatchedRule, target.CacheHit)
	}
	if !f.nft.has("y4", "198.51.100.1") {
		t.Fatalf("target address not written to y4: %v", f.nft.added)
	}
}

func TestServiceTargetBoundByMultipleRulesUsesWinningSet(t *testing.T) {
	f := newBindingFixture(t, 0, map[string]dns.RR{
		"www.y.test.": httpsRecord("www.y.test.", "cdn.x.test.", 300),
		"www.z.test.": httpsRecord("www.z.test.", "cdn.x.test.", 300),
	})
	f.query(t, "www.z.test.", dns.TypeHTTPS)
	f.query(t, "www.y.test.", dns.TypeHTTPS)
	target := f.query(t, "cdn.x.test.", dns.TypeA)
	if got := addressOf(t, target); got != "198.51.100.1" || target.MatchedRule != "Y" {
		t.Fatalf("target = %s via %s, want first configured rule Y", got, target.MatchedRule)
	}
	if !f.nft.has("y4", "198.51.100.1") || f.nft.has("z4", "198.51.100.1") || f.nft.has("x4", "198.51.100.1") {
		t.Fatalf("target address used incorrect sets: %v", f.nft.added)
	}
}

func TestServiceTargetRecordsDroppedWhenUnbindable(t *testing.T) {
	t.Run("blocked target", func(t *testing.T) {
		f := newBindingFixture(t, 0, map[string]dns.RR{"www.y.test.": httpsRecord("www.y.test.", "ads.block.test.", 300)})
		if result, err := f.srv.Query("www.y.test.", dns.TypeHTTPS); err == nil || result != nil {
			t.Fatalf("record targeting a blocked name was returned: %v, %v", result, err)
		}
	})
	t.Run("table full", func(t *testing.T) {
		f := newBindingFixture(t, 1, map[string]dns.RR{
			"a.y.test.": httpsRecord("a.y.test.", "one.other.test.", 300),
			"b.y.test.": httpsRecord("b.y.test.", "two.other.test.", 300),
		})
		if result := f.query(t, "a.y.test.", dns.TypeHTTPS); len(result.Records) != 1 {
			t.Fatalf("first binding failed: %v", result.Records)
		}
		if result, err := f.srv.Query("b.y.test.", dns.TypeHTTPS); err == nil || result != nil {
			t.Fatalf("record was returned although the binding table is full: %v, %v", result, err)
		}
		if got := addressOf(t, f.query(t, "one.other.test.", dns.TypeA)); got != "198.51.100.1" {
			t.Fatalf("existing binding was evicted: %s", got)
		}
	})
	t.Run("hop limit", func(t *testing.T) {
		f := newBindingFixture(t, 0, map[string]dns.RR{"deep.other.test.": httpsRecord("deep.other.test.", "next.other.test.", 300)})
		f.srv.bindings.mu.Lock()
		f.srv.bindings.entries["deep.other.test."] = bindingRoute{rule: "Y", hop: maxServiceHops}
		f.srv.bindings.size.Store(1)
		f.srv.bindings.mu.Unlock()
		if result, err := f.srv.Query("deep.other.test.", dns.TypeHTTPS); err == nil || result != nil {
			t.Fatalf("record beyond the hop limit was returned: %v, %v", result, err)
		}
	})
}

func TestServiceTargetSameRuleKeepsRoutingAndPrecedence(t *testing.T) {
	f := newBindingFixture(t, 0, map[string]dns.RR{
		"www.y.test.": httpsRecord("www.y.test.", "cdn.y.test.", 300),
		"www.z.test.": httpsRecord("www.z.test.", "cdn.y.test.", 300),
	})
	f.query(t, "www.y.test.", dns.TypeHTTPS)
	if _, ok := f.srv.bindings.lookup("cdn.y.test."); !ok {
		t.Fatal("same-rule target binding was not recorded")
	}
	if got := f.srv.routeFor("cdn.y.test.").signature; got != "r:Y" {
		t.Fatalf("same-rule binding changed routing signature to %q", got)
	}
	f.query(t, "www.z.test.", dns.TypeHTTPS)
	target := f.query(t, "cdn.y.test.", dns.TypeA)
	if got := addressOf(t, target); got != "198.51.100.1" || target.MatchedRule != "Y" {
		t.Fatalf("target = %s via %s, want Y to keep precedence", got, target.MatchedRule)
	}
	if !f.nft.has("y4", "198.51.100.1") || f.nft.has("z4", "198.51.100.1") {
		t.Fatalf("target address used incorrect sets: %v", f.nft.added)
	}
}

func TestServiceTargetChainCarriesAllRules(t *testing.T) {
	alias := httpsRecord("b.other.test.", "c.other.test.", 300)
	alias.Priority = 0
	alias.Value = nil
	f := newBindingFixture(t, 0, map[string]dns.RR{
		"www.y.test.":   httpsRecord("www.y.test.", "b.other.test.", 300),
		"www.z.test.":   httpsRecord("www.z.test.", "b.other.test.", 300),
		"b.other.test.": alias,
	})
	f.query(t, "www.y.test.", dns.TypeHTTPS)
	f.query(t, "www.z.test.", dns.TypeHTTPS)
	if result := f.query(t, "b.other.test.", dns.TypeHTTPS); len(result.Records) != 1 {
		t.Fatalf("AliasMode record was dropped: %v", result.Records)
	}
	route, ok := f.srv.bindings.lookup("c.other.test.")
	if !ok || route.rule != "Y" || route.hop != 2 {
		t.Fatalf("chained binding = %v, want Y hop 2", route)
	}
	target := f.query(t, "c.other.test.", dns.TypeA)
	if got := addressOf(t, target); got != "198.51.100.1" {
		t.Fatalf("chained target resolved to %s", got)
	}
	if !f.nft.has("y4", "198.51.100.1") || f.nft.has("z4", "198.51.100.1") {
		t.Fatalf("chained target used incorrect sets: %v", f.nft.added)
	}
}

func TestServiceBindingsLifecycle(t *testing.T) {
	f := newBindingFixture(t, 0, nil)
	y := bindingSource{domain: "a.y.test.", queryType: dns.TypeHTTPS}
	z := bindingSource{domain: "a.z.test.", queryType: dns.TypeHTTPS}
	target := []bindingTarget{{name: "cdn.other.test.", hops: 1}}
	if err := f.srv.bindings.replace(f.srv, y, "Y", target); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.bindings.replace(f.srv, z, "Z", target); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.bindings.replace(f.srv, y, "Y", nil); err != nil {
		t.Fatal(err)
	}
	if route, ok := f.srv.bindings.lookup("cdn.other.test."); !ok || route.rule != "Z" {
		t.Fatalf("remaining source route = %v, %v", route, ok)
	}
	if err := f.srv.bindings.replace(f.srv, z, "Z", nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.srv.bindings.lookup("cdn.other.test."); ok {
		t.Fatal("binding survived removal of every source")
	}
}

func TestDynamicBindingInvalidatesDescendants(t *testing.T) {
	f := newBindingFixture(t, 0, nil)
	root := bindingSource{"a.y.test.", dns.TypeHTTPS}
	middle := bindingSource{"middle.test.", dns.TypeHTTPS}
	if err := f.srv.bindings.replace(f.srv, root, "Y", []bindingTarget{{"middle.test.", 1}}); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.bindings.replace(f.srv, middle, "Y", []bindingTarget{{"end.test.", 1}}); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.bindings.replace(f.srv, bindingSource{"a.z.test.", dns.TypeHTTPS}, "Z", []bindingTarget{{"middle.test.", 1}}); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.bindings.replace(f.srv, root, "Y", nil); err != nil {
		t.Fatal(err)
	}
	if route, ok := f.srv.bindings.lookup("middle.test."); !ok || route.rule != "Z" {
		t.Fatalf("middle route = %v, %v", route, ok)
	}
	if _, ok := f.srv.bindings.lookup("end.test."); ok {
		t.Fatal("descendant observed under previous rule survived")
	}
}

func TestIncrementalBindingHopsAndCycleRollback(t *testing.T) {
	f := newBindingFixture(t, 0, nil)
	short := bindingSource{"a.y.test.", dns.TypeA}
	long := bindingSource{"b.y.test.", dns.TypeHTTPS}
	middle := bindingSource{"middle.test.", dns.TypeHTTPS}
	for _, update := range []struct {
		source  bindingSource
		targets []bindingTarget
	}{
		{short, []bindingTarget{{"middle.test.", 1}}},
		{long, []bindingTarget{{"middle.test.", 2}}},
		{middle, []bindingTarget{{"end.test.", 1}}},
	} {
		if err := f.srv.bindings.replace(f.srv, update.source, "Y", update.targets); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.srv.bindings.replace(f.srv, middle, "Y", []bindingTarget{{"a.y.test.", 1}}); err == nil {
		t.Fatal("cycle was accepted")
	}
	if route, ok := f.srv.bindings.lookup("end.test."); !ok || route.hop != 2 {
		t.Fatalf("rejected cycle changed descendant: %v, %v", route, ok)
	}
	if err := f.srv.bindings.replace(f.srv, short, "Y", nil); err != nil {
		t.Fatal(err)
	}
	if route, ok := f.srv.bindings.lookup("middle.test."); !ok || route.hop != 2 {
		t.Fatalf("remaining source hop = %v, %v", route, ok)
	}
	if route, ok := f.srv.bindings.lookup("end.test."); !ok || route.hop != 3 {
		t.Fatalf("descendant hop not updated = %v, %v", route, ok)
	}
}

func TestIncrementalBindingRetainsIndependentStaticSource(t *testing.T) {
	f := newBindingFixture(t, 0, nil)
	root := bindingSource{"a.y.test.", dns.TypeHTTPS}
	middle := bindingSource{"middle.y.test.", dns.TypeA}
	if err := f.srv.bindings.replace(f.srv, root, "Y", []bindingTarget{{middle.domain, 1}}); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.bindings.replace(f.srv, middle, "Y", []bindingTarget{{"end.test.", 1}}); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.bindings.replace(f.srv, root, "Y", nil); err != nil {
		t.Fatal(err)
	}
	if route, ok := f.srv.bindings.lookup("end.test."); !ok || route.rule != "Y" || route.hop != 1 {
		t.Fatalf("independently matched descendant lost its route: %v, %v", route, ok)
	}
}

func TestDynamicBindingCapacityAndReload(t *testing.T) {
	f := newBindingFixture(t, 1, nil)
	first := bindingSource{"a.y.test.", dns.TypeHTTPS}
	second := bindingSource{"b.y.test.", dns.TypeHTTPS}
	target := []bindingTarget{{"target.test.", 1}}
	if err := f.srv.bindings.replace(f.srv, first, "Y", target); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.bindings.replace(f.srv, second, "Y", target); err == nil {
		t.Fatal("second source association exceeded capacity")
	}
	if f.srv.bindings.links != 1 {
		t.Fatalf("failed update changed association count: %d", f.srv.bindings.links)
	}
	var listPath string
	for _, list := range f.srv.cfg.DomainLists {
		if list.Name == "y" {
			listPath = list.File
		}
	}
	if err := os.WriteFile(listPath, []byte("unrelated.test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.LoadDomainList("y", listPath); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.srv.bindings.lookup("target.test."); ok {
		t.Fatal("reload retained binding with no eligible source")
	}
	if err := f.srv.bindings.replace(f.srv, bindingSource{"unrelated.test.", dns.TypeHTTPS}, "Y",
		[]bindingTarget{{"new.test.", 1}}); err != nil {
		t.Fatalf("binding after list reload: %v", err)
	}
	if _, ok := f.srv.bindings.lookup("new.test."); !ok {
		t.Fatal("list reload left binding indexes unusable")
	}
}

func configureBindingFlightServer(t *testing.T, srv *Server) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "list")
	if err := os.WriteFile(path, []byte("origin.test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	srv.cfg.Rules = []config.Rule{{ID: "source", DomainLists: []string{"list"}, Upstreams: []string{"test"}}}
	if err := srv.LoadDomainList("list", path); err != nil {
		t.Fatal(err)
	}
	srv.local = nil
}

func TestBindingCacheHitAndPrefetch(t *testing.T) {
	var calls atomic.Int32
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		count := calls.Add(1)
		target := "old.test."
		if count > 1 {
			target = "new.test."
		}
		response := new(dns.Msg)
		response.SetReply(query)
		response.Answer = []dns.RR{httpsRecord(query.Question[0].Name, target, 100)}
		if err := w.WriteMsg(response); err != nil {
			t.Errorf("write upstream: %v", err)
		}
	})
	configureBindingFlightServer(t, srv)
	for i := 0; i < 2; i++ {
		result, err := srv.Query("origin.test.", dns.TypeHTTPS)
		if err != nil || result.CacheHit != (i == 1) {
			t.Fatalf("query %d: %#v %v", i, result, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("cache hit or target prewarming caused %d upstream calls", calls.Load())
	}
	if _, ok := srv.bindings.lookup("old.test."); !ok {
		t.Fatal("first binding missing")
	}
	if route := srv.routeFor("child.old.test."); route.rule != nil {
		t.Fatalf("binding matched a subdomain: %#v", route)
	}
	now := time.Now()
	srv.cache.Set("origin.test.:65", &cache.CacheEntry{
		Query: "origin.test.", QueryType: dns.TypeHTTPS, TTL: 100, Route: "r:source",
		CreatedAt: now.Add(-99 * time.Second), ExpireTime: now.Add(time.Second),
	})
	srv.preloadCacheEntries()
	srv.queryWG.Wait()
	if calls.Load() != 2 {
		t.Fatalf("prefetch caused %d upstream calls", calls.Load())
	}
	if _, ok := srv.bindings.lookup("old.test."); ok {
		t.Fatal("prefetch retained old binding")
	}
	if _, ok := srv.bindings.lookup("new.test."); !ok {
		t.Fatal("prefetch did not update binding")
	}
}

func TestEvictedPrefetchDoesNotUpdateBinding(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		close(started)
		<-release
		response := new(dns.Msg)
		response.SetReply(query)
		response.Answer = []dns.RR{httpsRecord(query.Question[0].Name, "new.test.", 100)}
		if err := w.WriteMsg(response); err != nil {
			t.Errorf("write upstream: %v", err)
		}
	})
	configureBindingFlightServer(t, srv)
	if err := srv.bindings.replace(srv, bindingSource{"origin.test.", dns.TypeHTTPS}, "source", []bindingTarget{{"old.test.", 1}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	srv.cache.Set("origin.test.:65", &cache.CacheEntry{
		Query: "origin.test.", QueryType: dns.TypeHTTPS, TTL: 100, Route: "r:source",
		CreatedAt: now.Add(-99 * time.Second), ExpireTime: now.Add(time.Second),
	})
	srv.preloadCacheEntries()
	<-started
	srv.queryMu.Lock()
	srv.cache.Remove("origin.test.:65")
	srv.queryMu.Unlock()
	close(release)
	srv.queryWG.Wait()
	if _, ok := srv.bindings.lookup("old.test."); !ok {
		t.Fatal("evicted prefetch removed old binding")
	}
	if _, ok := srv.bindings.lookup("new.test."); ok {
		t.Fatal("evicted prefetch committed a binding")
	}
}

func TestCNAMEBindingAndFallback(t *testing.T) {
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		response := new(dns.Msg)
		response.SetReply(query)
		if query.Question[0].Name == "target.test." {
			response.Answer = []dns.RR{&dns.A{
				Hdr: dns.RR_Header{Name: "target.test.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
				A:   net.IPv4(192, 0, 2, 1),
			}}
		} else {
			response.Answer = []dns.RR{&dns.CNAME{
				Hdr:    dns.RR_Header{Name: query.Question[0].Name, Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 60},
				Target: "target.test.",
			}}
		}
		if err := w.WriteMsg(response); err != nil {
			t.Errorf("write upstream: %v", err)
		}
	})
	configureBindingFlightServer(t, srv)
	if _, err := srv.Query("unmatched.test.", dns.TypeA); err != nil {
		t.Fatal(err)
	}
	if _, ok := srv.bindings.lookup("target.test."); ok {
		t.Fatal("unmatched source created a binding")
	}
	if _, err := srv.Query("origin.test.", dns.TypeA); err != nil {
		t.Fatal(err)
	}
	if route, ok := srv.bindings.lookup("target.test."); !ok || route.rule != "source" {
		t.Fatalf("CNAME target route = %v, %v", route, ok)
	}
}

func TestDynamicBindingOverridesBlockingFallback(t *testing.T) {
	f := newBindingFixture(t, 0, map[string]dns.RR{
		"www.y.test.": httpsRecord("www.y.test.", "target.other.test.", 300),
	})
	f.srv.cfg.Rules[len(f.srv.cfg.Rules)-1].Action = "nxdomain"
	f.query(t, "www.y.test.", dns.TypeHTTPS)
	target := f.query(t, "target.other.test.", dns.TypeA)
	if target.MatchedRule != "Y" || addressOf(t, target) != "198.51.100.1" {
		t.Fatalf("bound target incorrectly used blocking fallback: %#v", target)
	}
	unmatched := f.query(t, "unmatched.other.test.", dns.TypeA)
	if unmatched.Rcode != dns.RcodeNameError {
		t.Fatalf("unmatched name did not use blocking fallback: %#v", unmatched)
	}
}

func TestErrorResponsePreservesBinding(t *testing.T) {
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		response := new(dns.Msg)
		response.SetRcode(query, dns.RcodeServerFailure)
		if err := w.WriteMsg(response); err != nil {
			t.Errorf("write upstream: %v", err)
		}
	})
	configureBindingFlightServer(t, srv)
	source := bindingSource{"origin.test.", dns.TypeHTTPS}
	if err := srv.bindings.replace(srv, source, "source", []bindingTarget{{"old.test.", 1}}); err != nil {
		t.Fatal(err)
	}
	result, err := srv.Query("origin.test.", dns.TypeHTTPS)
	if err != nil || result.Rcode != dns.RcodeServerFailure {
		t.Fatalf("error response = %#v, %v", result, err)
	}
	if _, ok := srv.bindings.lookup("old.test."); !ok {
		t.Fatal("error response removed binding")
	}
}

func TestShrunkCapacityPreservesExistingBindings(t *testing.T) {
	f := newBindingFixture(t, 0, nil)
	first := bindingSource{"a.y.test.", dns.TypeHTTPS}
	second := bindingSource{"b.y.test.", dns.TypeHTTPS}
	if err := f.srv.bindings.replace(f.srv, first, "Y", []bindingTarget{{"one.test.", 1}}); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.bindings.replace(f.srv, second, "Y", []bindingTarget{{"two.test.", 1}}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"z", "x", "block"} {
		f.srv.matcher.ClearDomainList(name)
	}
	if err := f.srv.bindings.revalidate(f.srv); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.srv.bindings.lookup("one.test."); !ok {
		t.Fatal("shrinking capacity removed a valid binding")
	}
	if _, ok := f.srv.bindings.lookup("two.test."); !ok {
		t.Fatal("shrinking capacity removed a valid binding")
	}
	if err := f.srv.bindings.replace(f.srv, first, "Y", []bindingTarget{{"new.test.", 1}}); err == nil {
		t.Fatal("over-capacity update added a new target")
	}
	if _, ok := f.srv.bindings.lookup("one.test."); !ok {
		t.Fatal("rejected update partially removed binding")
	}
}

// referenceBindingReplace retains the previous full-graph algorithm as a
// behavioral oracle for incremental updates.
func referenceBindingReplace(b *serviceBindings, s *Server, source bindingSource, rule string, targets []bindingTarget) error {
	old, exists := b.sources[source]
	if (!exists && len(targets) == 0) || (old.rule == rule && slices.Equal(old.targets, targets)) {
		return nil
	}
	proposed := maps.Clone(b.sources)
	if len(targets) == 0 {
		delete(proposed, source)
	} else {
		proposed[source] = bindingObservation{rule: rule, targets: targets}
	}
	active, entries, links, err := b.rebuild(s, proposed)
	if err != nil {
		return err
	}
	limit := s.matcher.EntryCount()
	if (links > limit && links > b.links) || (len(entries) > limit && len(entries) > len(b.entries)) {
		return fmt.Errorf("capacity exceeded")
	}
	if b.links > limit && links > limit {
		for _, target := range targets {
			if !slices.Contains(old.targets, target) {
				return fmt.Errorf("capacity exceeded")
			}
		}
	}
	if len(b.entries) > limit && len(entries) > limit {
		for name := range entries {
			if _, exists := b.entries[name]; !exists {
				return fmt.Errorf("capacity exceeded")
			}
		}
	}
	if len(targets) > 0 {
		observation, ok := active[source]
		if !ok || len(observation.targets) != len(targets) {
			return fmt.Errorf("ineligible source or target")
		}
	}
	b.sources, b.entries, b.links = active, entries, links
	return nil
}

func TestIncrementalBindingsMatchFullGraph(t *testing.T) {
	f := newBindingFixture(t, 0, nil)
	padding, err := rules.PrepareDomainList(strings.NewReader(strings.Repeat("padding.test\n", 24)), false)
	if err != nil {
		t.Fatal(err)
	}
	f.srv.matcher.ReplaceDomainList("padding", padding)
	reference := newServiceBindings()
	random := rand.New(rand.NewSource(42))
	names := []string{"a.y.test.", "b.y.test.", "a.z.test.", "a.x.test.",
		"a.block.test.", "n0.test.", "n1.test.", "n2.test.", "n3.test.", "n4.test."}
	for step := 0; step < 3000; step++ {
		if step == 2000 {
			f.srv.matcher.ClearDomainList("padding")
		}
		source := bindingSource{names[random.Intn(len(names))], []uint16{dns.TypeA, dns.TypeHTTPS}[random.Intn(2)]}
		rule := []string{"Y", "Z", "X"}[random.Intn(3)]
		if own := f.srv.findMatchingRule(source.domain); own != nil && !own.IgnoreDomainMatch && !isLocalAnswerAction(own.Action) {
			rule = own.ID
		}
		if route, ok := reference.entries[source.domain]; ok {
			rule = route.rule
		}
		var targets []bindingTarget
		for count := random.Intn(4); len(targets) < count; {
			target := bindingTarget{names[random.Intn(len(names))], random.Intn(3) + 1}
			duplicate := false
			for _, existing := range targets {
				duplicate = duplicate || existing.name == target.name
			}
			if !duplicate {
				targets = append(targets, target)
			}
		}
		wantErr := referenceBindingReplace(reference, f.srv, source, rule, targets)
		gotErr := f.srv.bindings.replace(f.srv, source, rule, targets)
		if (wantErr == nil) != (gotErr == nil) {
			t.Fatalf("step %d %v -> %v: incremental=%v full=%v", step, source, targets, gotErr, wantErr)
		}
		if !maps.Equal(f.srv.bindings.entries, reference.entries) ||
			!reflect.DeepEqual(f.srv.bindings.sources, reference.sources) || f.srv.bindings.links != reference.links {
			t.Fatalf("step %d %v -> %v: incremental and full graph differ", step, source, targets)
		}
		for key, observation := range f.srv.bindings.sources {
			if _, ok := f.srv.bindings.outgoing[key.domain][key]; !ok {
				t.Fatalf("step %d: missing outgoing index for %v", step, key)
			}
			for _, target := range observation.targets {
				if got, ok := f.srv.bindings.incoming[target.name][key]; !ok || got != target {
					t.Fatalf("step %d: invalid incoming index for %v -> %v", step, key, target)
				}
			}
		}
	}
}

func TestModifiedServiceHintsDoNotRetainSignature(t *testing.T) {
	record := httpsRecord("signed.example.", ".", 100, net.ParseIP("192.0.2.1"), net.ParseIP("2001:db8::1"))
	signature := &dns.RRSIG{Hdr: dns.RR_Header{Name: "signed.example.", Rrtype: dns.TypeRRSIG, Class: dns.ClassINET, Ttl: 100}, TypeCovered: dns.TypeHTTPS}
	response := &dns.Msg{Answer: []dns.RR{record, signature}}
	for _, tc := range []struct {
		action string
		count  int
	}{{"ipv4only", 1}, {"ipv4+ipv6", 2}} {
		result := &QueryResult{Action: tc.action}
		(&Server{}).processResponse(result, dns.TypeHTTPS, response)
		if len(result.Records) != tc.count {
			t.Fatalf("action %s produced records %v", tc.action, result.Records)
		}
	}
}
