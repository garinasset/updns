package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/garinasset/updns/cache"
	"github.com/garinasset/updns/config"
	"github.com/garinasset/updns/resolver"
	"github.com/miekg/dns"
)

type recordingNFTSetManager struct {
	mu       sync.Mutex
	added    map[string][]string
	contents map[string][]string
	reads    int
}

func (m *recordingNFTSetManager) has(setName, ip string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Contains(m.added[setName], ip)
}

func (m *recordingNFTSetManager) AddIPsToSet(ips []string, setName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.added[setName] = append(m.added[setName], ips...)
	m.contents[setName] = append(m.contents[setName], ips...)
	return nil
}

func (m *recordingNFTSetManager) FlushSet(string) error {
	return nil
}

func (m *recordingNFTSetManager) GetSetContents(setName string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	return append([]string(nil), m.contents[setName]...), nil
}

func TestDNSCacheHitSkipsNFTMembershipRead(t *testing.T) {
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		writeFlightAnswer(t, w, query)
	})
	srv.cfg.Rules = []config.Rule{{
		ID: "default", IgnoreDomainMatch: true, Upstreams: []string{"test"},
		Action: "ipv4+ipv6", IPv4NFTSets: []string{"test4"},
	}}
	nft := &recordingNFTSetManager{added: map[string][]string{}, contents: map[string][]string{}}
	srv.nftMgr = nft
	if _, err := srv.queryFromWithMembership("example.test.", dns.TypeA, "", false); err != nil {
		t.Fatal(err)
	}
	result, err := srv.queryFromWithMembership("example.test.", dns.TypeA, "", false)
	if err != nil || !result.CacheHit || nft.reads != 0 {
		t.Fatalf("DNS cache hit: result=%v error=%v reads=%d", result, err, nft.reads)
	}
	result, err = srv.Query("example.test.", dns.TypeA)
	if err != nil || !result.CacheHit || !result.IPv4InSets["test4"] || nft.reads != 1 {
		t.Fatalf("CLI cache hit: result=%v error=%v reads=%d", result, err, nft.reads)
	}
}

func TestResolveQueryPreservesAddressFamilyAndTTL(t *testing.T) {
	upstreamAddress := startTestUpstream(t)
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.CacheEnabled = false
	cfg.UpstreamDNS = []config.UpstreamDNS{{
		Name:     "test",
		Address:  upstreamAddress,
		Protocol: "udp",
		Timeout:  1,
	}}

	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	if err := srv.RegisterUpstream(&cfg.UpstreamDNS[0]); err != nil {
		t.Fatal(err)
	}

	a := srv.resolveQuery("example.com.", dns.TypeA)
	if a == nil || len(a.Records) != 1 {
		t.Fatalf("A query returned unexpected result: %#v", a)
	}
	if a.Records[0].Header().Rrtype != dns.TypeA || a.Records[0].Header().Ttl != 77 {
		t.Fatalf("A response did not preserve type/TTL: %v", a.Records[0])
	}

	aaaa := srv.resolveQuery("example.com.", dns.TypeAAAA)
	if aaaa == nil || len(aaaa.Records) != 1 {
		t.Fatalf("AAAA query returned unexpected result: %#v", aaaa)
	}
	if aaaa.Records[0].Header().Rrtype != dns.TypeAAAA || aaaa.Records[0].Header().Ttl != 42 {
		t.Fatalf("AAAA response did not preserve type/TTL: %v", aaaa.Records[0])
	}
}

func TestResolveQueryAppliesRuleAddressFilter(t *testing.T) {
	upstreamAddress := startTestUpstream(t)
	listPath := filepath.Join(t.TempDir(), "ipv4.txt")
	if err := os.WriteFile(listPath, []byte("example.com\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.CacheEnabled = false
	cfg.DomainLists = []config.DomainList{{Name: "ipv4", File: listPath}}
	cfg.Rules = []config.Rule{{
		ID:          "v4-only",
		DomainLists: []string{"ipv4"},
		Upstreams:   []string{"test"},
		Action:      "ipv4only",
	}}

	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	if err := srv.RegisterUpstream(&config.UpstreamDNS{
		Name: "test", Address: upstreamAddress, Protocol: "udp", Timeout: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.LoadDomainList("ipv4", listPath); err != nil {
		t.Fatal(err)
	}

	result := srv.resolveQuery("example.com.", dns.TypeAAAA)
	if result == nil || result.MatchedRule != "v4-only" {
		t.Fatalf("expected v4-only rule to match, got %#v", result)
	}
	if len(result.Answers) != 0 || len(result.Records) != 0 {
		t.Fatalf("IPv4-only rule returned an AAAA answer: %#v", result.Records)
	}
}

func TestResolveQueryPassesThroughNonAddressRecords(t *testing.T) {
	upstreamAddress := startTestUpstream(t)
	listPath := filepath.Join(t.TempDir(), "ipv4.txt")
	if err := os.WriteFile(listPath, []byte("example.com\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.CacheEnabled = false
	cfg.DomainLists = []config.DomainList{{Name: "ipv4", File: listPath}}
	cfg.Rules = []config.Rule{{
		ID:          "v4-only",
		DomainLists: []string{"ipv4"},
		Upstreams:   []string{"test"},
		Action:      "ipv4only",
	}}

	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	if err := srv.RegisterUpstream(&config.UpstreamDNS{
		Name: "test", Address: upstreamAddress, Protocol: "udp", Timeout: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.LoadDomainList("ipv4", listPath); err != nil {
		t.Fatal(err)
	}

	for _, qtype := range []uint16{dns.TypeMX, dns.TypeTXT} {
		result := srv.resolveQuery("example.com.", qtype)
		if result == nil || len(result.Records) != 1 || result.Records[0].Header().Rrtype != qtype {
			t.Fatalf("%s answer was not passed through: %#v", dns.TypeToString[qtype], result)
		}
		if result.TTL != 55 {
			t.Fatalf("%s TTL = %d, want 55", dns.TypeToString[qtype], result.TTL)
		}
	}

	https := srv.resolveQuery("example.com.", dns.TypeHTTPS)
	if https == nil || len(https.Records) != 1 {
		t.Fatalf("HTTPS record was not returned: %#v", https)
	}
	if _, hint4, hint6 := filterServiceHints(https.Records[0], true, true); len(hint4) != 0 || len(hint6) != 0 {
		t.Fatalf("IPv4-only rule kept a disallowed address hint: %v", https.Records[0])
	}
}

func TestFindMatchingRuleUsesConfiguredOrder(t *testing.T) {
	listPath := filepath.Join(t.TempDir(), "domains.txt")
	if err := os.WriteFile(listPath, []byte("example.com\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.DomainLists = []config.DomainList{{Name: "example", File: listPath}}
	cfg.Rules = []config.Rule{
		{ID: "first", DomainLists: []string{"example"}},
		{ID: "second", DomainLists: []string{"example"}},
	}

	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	if err := srv.LoadDomainList("example", listPath); err != nil {
		t.Fatal(err)
	}

	if rule := srv.findMatchingRule("example.com."); rule == nil || rule.ID != "first" {
		t.Fatalf("findMatchingRule() = %#v, want first configured rule", rule)
	}
}

func TestFindMatchingRuleUsesIgnoreDomainMatchAsLastFallback(t *testing.T) {
	listPath := filepath.Join(t.TempDir(), "domains.txt")
	if err := os.WriteFile(listPath, []byte("example.com\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.DomainLists = []config.DomainList{{Name: "example-list", File: listPath}}
	cfg.Rules = []config.Rule{
		{ID: "fallback", IgnoreDomainMatch: true},
		{ID: "matching", DomainLists: []string{"example-list"}},
	}

	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	if err := srv.LoadDomainList("example-list", listPath); err != nil {
		t.Fatal(err)
	}

	if rule := srv.findMatchingRule("example.com."); rule == nil || rule.ID != "matching" {
		t.Fatalf("matching list rule should precede fallback regardless of row order, got %#v", rule)
	}
	if rule := srv.findMatchingRule("other.example."); rule == nil || rule.ID != "fallback" {
		t.Fatalf("unmatched query should use ignore-domain-match rule, got %#v", rule)
	}
}

func TestFindMatchingRuleWithoutRulesKeepsDefaultBehavior(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	if rule := srv.findMatchingRule("example.com."); rule != nil {
		t.Fatalf("expected no rule so default upstream behavior is used, got %#v", rule)
	}
}

func TestUpstreamEndpointHostSupportsDNSProtocols(t *testing.T) {
	tests := []struct {
		name     string
		upstream config.UpstreamDNS
		want     string
	}{
		{name: "IPv4 with port", upstream: config.UpstreamDNS{Address: "192.0.2.53:5353", Protocol: "udp"}, want: "192.0.2.53"},
		{name: "IPv6 literal", upstream: config.UpstreamDNS{Address: "[2001:db8::53]:853", Protocol: "dot"}, want: "2001:db8::53"},
		{name: "hostname with port", upstream: config.UpstreamDNS{Address: "resolver.example:5353", Protocol: "tcp"}, want: "resolver.example"},
		{name: "DoH URL", upstream: config.UpstreamDNS{Address: "https://resolver.example:8443/dns-query", Protocol: "doh"}, want: "resolver.example"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := upstreamEndpointHost(test.upstream)
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("upstreamEndpointHost() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestRefreshUpstreamNFTSetsAddsBothAddressFamilies(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.Rules = []config.Rule{{
		ID:             "route-upstream",
		AddUpstreamIPs: true,
		Upstreams:      []string{"doh", "literal"},
		IPv4NFTSets:    []string{"inet/fw4/ipv4"},
		IPv6NFTSets:    []string{"inet/fw4/ipv6"},
	}}
	cfg.UpstreamDNS = []config.UpstreamDNS{
		{Name: "doh", Address: "https://resolver.example/dns-query", Protocol: "doh"},
		{Name: "literal", Address: "[2001:db8::10]:853", Protocol: "dot"},
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	manager := &recordingNFTSetManager{
		added:    make(map[string][]string),
		contents: make(map[string][]string),
	}
	srv.nftMgr = manager
	srv.lookupIPs = func(_ context.Context, host string) ([]net.IP, error) {
		if host != "resolver.example" {
			t.Fatalf("lookup host = %q, want resolver.example", host)
		}
		return []net.IP{net.ParseIP("192.0.2.7"), net.ParseIP("2001:db8::7")}, nil
	}

	srv.refreshUpstreamNFTSets()
	srv.refreshUpstreamNFTSets()

	assertContains := func(setName, ip string) {
		t.Helper()
		for _, got := range manager.added[setName] {
			if got == ip {
				return
			}
		}
		t.Errorf("nftset %s did not receive %s: %#v", setName, ip, manager.added[setName])
	}
	assertContains("inet/fw4/ipv4", "192.0.2.7")
	assertContains("inet/fw4/ipv6", "2001:db8::7")
	assertContains("inet/fw4/ipv6", "2001:db8::10")
	if got := manager.added["inet/fw4/ipv4"]; len(got) != 1 {
		t.Errorf("unexpected IPv4 nftset elements: %#v", got)
	}
}

func TestQueryReturnsAnswersAndReportsCacheHit(t *testing.T) {
	upstreamAddress := startTestUpstream(t)
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.UpstreamDNS = []config.UpstreamDNS{{
		Name:     "test",
		Address:  upstreamAddress,
		Protocol: "udp",
		Timeout:  1,
	}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	if err := srv.RegisterUpstream(&cfg.UpstreamDNS[0]); err != nil {
		t.Fatal(err)
	}

	first, err := srv.Query("example.com", dns.TypeA)
	if err != nil {
		t.Fatal(err)
	}
	if first.CacheHit || len(first.Answers) != 1 || first.Answers[0] != "192.0.2.1" || first.UsedUpstream != "test" {
		t.Fatalf("unexpected first query result: %#v", first)
	}
	second, err := srv.Query("example.com", dns.TypeA)
	if err != nil {
		t.Fatal(err)
	}
	if !second.CacheHit || len(second.Answers) != 1 || second.Answers[0] != first.Answers[0] || second.UsedUpstream != "test" {
		t.Fatalf("unexpected cached query result: %#v", second)
	}
}

func TestControlSocketQueryUsesRunningServiceCache(t *testing.T) {
	upstreamAddress := startTestUpstream(t)
	cfg := config.DefaultConfig()
	cfg.Port = 0
	cfg.UseLocalResolv = false
	cfg.UpstreamDNS = []config.UpstreamDNS{{
		Name:     "test",
		Address:  upstreamAddress,
		Protocol: "udp",
		Timeout:  1,
	}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	socketDir, err := os.MkdirTemp("/tmp", "updns-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(socketDir); err != nil {
			t.Errorf("remove temporary socket directory: %v", err)
		}
	})
	srv.controlSocketPath = filepath.Join(socketDir, "updns.sock")
	defer srv.Stop()
	if err := srv.RegisterUpstream(&cfg.UpstreamDNS[0]); err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := listenControlSocket(srv.controlSocketPath); err == nil {
		t.Fatal("opening an active control socket succeeded")
	}

	first, err := queryControlSocket(srv.controlSocketPath, "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 2 || first[0].CacheHit || first[1].CacheHit {
		t.Fatalf("first control query did not miss both cache entries: %#v", first)
	}

	second, err := queryControlSocket(srv.controlSocketPath, "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 2 || !second[0].CacheHit || !second[1].CacheHit {
		t.Fatalf("second control query did not use both service cache entries: %#v", second)
	}

	if _, err := srv.Query("mixed.example", dns.TypeA); err != nil {
		t.Fatal(err)
	}
	mixed, err := queryControlSocket(srv.controlSocketPath, "mixed.example")
	if err != nil {
		t.Fatal(err)
	}
	if len(mixed) != 2 || !mixed[0].CacheHit || mixed[1].CacheHit {
		t.Fatalf("control query did not preserve mixed A/AAAA cache paths: %#v", mixed)
	}

	for _, queryType := range []uint16{dns.TypeHTTPS, dns.TypeMX, dns.TypeTXT, 65400} {
		for i := 0; i < 2; i++ {
			results, err := queryControlSocket(srv.controlSocketPath, "example.com", queryType)
			if err != nil || len(results) != 1 || results[0].QueryType != dns.Type(queryType).String() {
				t.Fatalf("query %s: results %#v, error %v", dns.Type(queryType), results, err)
			}
			if queryType != 65400 && (len(results[0].AnswerRecords) != 1 || !strings.Contains(results[0].AnswerRecords[0], dns.Type(queryType).String())) {
				t.Fatalf("query %s missing full answer: %#v", dns.Type(queryType), results[0])
			}
		}
	}
}

func TestControlSocketUnavailableForMissingSocket(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "updns-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(dir); err != nil {
			t.Errorf("remove socket directory: %v", err)
		}
	})
	_, err = queryControlSocket(filepath.Join(dir, "missing.sock"), "example.com", dns.TypeHTTPS)
	if err == nil || !ControlSocketUnavailable(err) {
		t.Fatalf("missing socket was not identified as unavailable: %v", err)
	}
}

func TestControlStatusReportsCacheRankingWithoutHits(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Port = 0
	cfg.UseLocalResolv = false
	cfg.CacheRR = []uint16{dns.TypeA, dns.TypeHTTPS, 65400}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("/tmp", "updns-status-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(dir); err != nil {
			t.Errorf("remove socket directory: %v", err)
		}
	})
	srv.controlSocketPath = filepath.Join(dir, "updns.sock")
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	for i := 0; i < 12; i++ {
		domain := fmt.Sprintf("%02d.example.", i)
		srv.cache.Set(domain, &cache.CacheEntry{
			Query: domain, QueryType: dns.TypeA, TTL: 300,
			ExpireTime: time.Now().Add(5 * time.Minute), HitCount: i / 2,
		})
	}
	status, err := readServiceStatus(srv.controlSocketPath, false)
	if err != nil {
		t.Fatal(err)
	}
	if !status.CacheEnabled || !status.CachePrefetch || status.Entries != 12 || len(status.Ranking) != 10 ||
		!slices.Equal(status.CacheTypes, cfg.CacheRR) {
		t.Fatalf("unexpected status: %#v", status)
	}
	if status.Ranking[0].Domain != "10.example." || status.Ranking[0].HitCount != 5 || status.Ranking[1].Domain != "11.example." {
		t.Fatalf("ranking not sorted by hits and domain: %#v", status.Ranking)
	}
	all, err := readServiceStatus(srv.controlSocketPath, true)
	if err != nil || len(all.Ranking) != 12 || all.Ranking[0].HitCount != 5 {
		t.Fatalf("all status = %#v, error = %v", all, err)
	}
	if !slices.Equal(status.Ranking, all.Ranking[:10]) {
		t.Fatalf("top ranking differs from complete ranking: %#v vs %#v", status.Ranking, all.Ranking[:10])
	}
	if entry, _ := srv.cache.Snapshot("10.example."); entry.HitCount != 5 {
		t.Fatalf("status changed hit count: %d", entry.HitCount)
	}
}

func TestStatusWithCacheDisabled(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.CacheEnabled = false
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	status := srv.status(false)
	if status.CacheEnabled || status.CachePrefetch || status.Entries != 0 || len(status.Ranking) != 0 {
		t.Fatalf("unexpected disabled-cache status: %#v", status)
	}
}

func TestStatusTopRankingMatchesFullRankingWithTypeTies(t *testing.T) {
	srv, err := NewServer(config.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	for i := 0; i < 80; i++ {
		queryType := []uint16{dns.TypeA, dns.TypeAAAA, dns.TypeHTTPS, 65400}[i%4]
		srv.cache.Set(fmt.Sprint(i), &cache.CacheEntry{
			Query: fmt.Sprintf("%02d.example.", i/4), QueryType: queryType,
			TTL: 300, ExpireTime: time.Now().Add(time.Minute), HitCount: i % 7,
		})
	}
	full, top := srv.status(true), srv.status(false)
	if full.Entries != 80 || top.Entries != 80 || len(top.Ranking) != 10 ||
		!slices.Equal(top.Ranking, full.Ranking[:10]) {
		t.Fatalf("top ranking = %#v; complete ranking = %#v", top.Ranking, full.Ranking)
	}
}

func TestCacheKeyForPreservesDecimalQueryType(t *testing.T) {
	for _, queryType := range []uint16{0, dns.TypeA, dns.TypeHTTPS, 255, 256, 65535} {
		want := fmt.Sprintf("%s:%d", "example.", queryType)
		if got := cacheKeyFor("example.", queryType); got != want {
			t.Errorf("cache key = %q, want %q", got, want)
		}
	}
}

func TestControlStatusReportsLiveUpstreamSockets(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "updns-sockets-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(dir) })
	started := make(chan struct{})
	release := make(chan struct{})
	srv := newFlightTestServer(t, func(w dns.ResponseWriter, query *dns.Msg) {
		close(started)
		<-release
		writeFlightAnswer(t, w, query)
	})
	defer close(release)
	srv.cfg.Port = 0
	srv.controlSocketPath = filepath.Join(dir, "updns.sock")
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := srv.Query("sockets.example.", dns.TypeA)
		done <- err
	}()
	<-started
	status, err := readServiceStatus(srv.controlSocketPath, false)
	if err != nil || status.Sockets == nil || status.Sockets.UDP != 1 || status.Sockets.TCP != 0 || status.Sockets.DoT != 0 || status.Sockets.DoH != 0 {
		t.Fatalf("active sockets: status=%+v error=%v", status, err)
	}
	if status.InFlight == nil || status.InFlight.UDP != 1 {
		t.Fatalf("active queries: %+v", status.InFlight)
	}
	release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	status, err = readServiceStatus(srv.controlSocketPath, false)
	if err != nil || status.Sockets == nil || status.Sockets.UDP != 1 {
		t.Fatalf("completed sockets: status=%+v error=%v", status, err)
	}
	if status.InFlight == nil || *status.InFlight != (resolver.UpstreamQueries{}) {
		t.Fatalf("completed queries: %+v", status.InFlight)
	}
}

func TestPublishCacheSizeRestoresChangedFile(t *testing.T) {
	srv := &Server{cache: cache.NewCache(2)}
	path := filepath.Join(t.TempDir(), "cache-size")
	srv.publishCacheSizeAt(path)
	first, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	srv.publishCacheSizeAt(path)
	second, err := os.Stat(path)
	if err != nil || !sameLocalFile(first, second) {
		t.Fatalf("unchanged status was rewritten: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	srv.publishCacheSizeAt(path)
	if data, err := os.ReadFile(path); err != nil || string(data) != "0\n" {
		t.Fatalf("deleted status not restored: %q, %v", data, err)
	}
	if err := os.WriteFile(path, []byte("wrong\n"), 0600); err != nil {
		t.Fatal(err)
	}
	srv.publishCacheSizeAt(path)
	if data, err := os.ReadFile(path); err != nil || string(data) != "0\n" {
		t.Fatalf("changed status not restored: %q, %v", data, err)
	}
	srv.cache.Set("example", &cache.CacheEntry{TTL: 60, ExpireTime: time.Now().Add(time.Minute)})
	srv.publishCacheSizeAt(path)
	if data, err := os.ReadFile(path); err != nil || string(data) != "1\n" {
		t.Fatalf("new size not published: %q, %v", data, err)
	}
	unavailable := filepath.Join(t.TempDir(), "missing", "cache-size")
	srv.publishCacheSizeAt(unavailable)
	if err := os.Mkdir(filepath.Dir(unavailable), 0700); err != nil {
		t.Fatal(err)
	}
	srv.publishCacheSizeAt(unavailable)
	if data, err := os.ReadFile(unavailable); err != nil || string(data) != "1\n" {
		t.Fatalf("failed publication not retried: %q, %v", data, err)
	}
}

func TestStopRemovesCacheStatusFile(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Port = 0
	cfg.UseLocalResolv = false
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	socketDir, err := os.MkdirTemp("/tmp", "updns-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(socketDir); err != nil {
			t.Errorf("remove temporary socket directory: %v", err)
		}
	})
	srv.controlSocketPath = filepath.Join(socketDir, "updns.sock")
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(cacheStatusPath); err != nil {
		t.Fatalf("cache status file was not created: %v", err)
	}
	if err := srv.Stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cacheStatusPath); !os.IsNotExist(err) {
		t.Fatalf("cache status file still exists after stopping service: %v", err)
	}
}

func TestFormatQueryLog(t *testing.T) {
	tests := []struct {
		name   string
		kind   string
		result QueryResult
		client string
		ecs    string
		want   string
	}{
		{
			name:   "server cache hit",
			kind:   "SRV",
			result: QueryResult{Domain: "qq.com.", QueryType: "A", CacheHit: true, MatchedRule: "默认"},
			client: "127.0.0.1", ecs: "127.0.0.1/32",
			want: "QUERY [SRV] qq.com. A    → 默认 → Cache Hit → NOERROR @127.0.0.1 #127.0.0.1/32",
		},
		{
			name:   "nxdomain rule without ecs",
			kind:   "SRV",
			result: QueryResult{Domain: "ads.example.com.", QueryType: "A", MatchedRule: "adblock", Action: "nxdomain", Rcode: dns.RcodeNameError},
			client: "192.168.1.23",
			want:   "QUERY [SRV] ads.example.com. A    → adblock → NXDOMAIN RULE → NXDOMAIN @192.168.1.23",
		},
		{
			name:   "cli failure",
			kind:   "CLI",
			result: QueryResult{Domain: "baidu.jp.", QueryType: "AAAA", MatchedRule: "JP Access", Error: "x"},
			want:   "QUERY [CLI] baidu.jp. AAAA → JP Access → Upstream Query → SERVFAIL",
		},
		{
			name:   "cli cache hit",
			kind:   "CLI",
			result: QueryResult{Domain: "www.qq.com.", QueryType: "A", MatchedRule: "CN Access", CacheHit: true},
			want:   "QUERY [CLI] www.qq.com. A    → CN Access → Cache Hit → NOERROR",
		},
		{
			name:   "cli AAAA cache hit",
			kind:   "CLI",
			result: QueryResult{Domain: "www.qq.com.", QueryType: "AAAA", MatchedRule: "CN Access", CacheHit: true},
			want:   "QUERY [CLI] www.qq.com. AAAA → CN Access → Cache Hit → NOERROR",
		},
		{
			name:   "server A cache hit",
			kind:   "SRV",
			result: QueryResult{Domain: "dns.google.", QueryType: "A", MatchedRule: "CN Access", CacheHit: true},
			client: "127.0.0.1", ecs: "127.0.0.1/32",
			want: "QUERY [SRV] dns.google. A    → CN Access → Cache Hit → NOERROR @127.0.0.1 #127.0.0.1/32",
		},
		{
			name:   "server AAAA cache hit",
			kind:   "SRV",
			result: QueryResult{Domain: "dns.google.", QueryType: "AAAA", MatchedRule: "CN Access", CacheHit: true},
			client: "127.0.0.1", ecs: "127.0.0.1/32",
			want: "QUERY [SRV] dns.google. AAAA → CN Access → Cache Hit → NOERROR @127.0.0.1 #127.0.0.1/32",
		},
		{
			name:   "server IPv6 client and ecs",
			kind:   "SRV",
			result: QueryResult{Domain: "dns.google.", QueryType: "AAAA", MatchedRule: "CN Access", CacheHit: true},
			client: "2001:db8::1", ecs: "2001:db8::/32",
			want: "QUERY [SRV] dns.google. AAAA → CN Access → Cache Hit → NOERROR @2001:db8::1 #2001:db8::/32",
		},
		{
			name:   "ecs without client or matching rule",
			kind:   "SRV",
			result: QueryResult{Domain: "example.com.", QueryType: "HTTPS", Rcode: 99},
			ecs:    "192.0.2.0/24",
			want:   "QUERY [SRV] example.com. HTTPS → - → Upstream Query → RCODE99 #192.0.2.0/24",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := FormatQueryLog(tt.kind, &tt.result, tt.client, tt.ecs); got != tt.want {
				t.Fatalf("FormatQueryLog() =\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}

func TestClientSubnet(t *testing.T) {
	tests := []struct {
		name    string
		family  uint16
		mask    uint8
		address net.IP
		want    string
		wire    bool
	}{
		{name: "IPv4 subnet", family: 1, mask: 24, address: net.ParseIP("192.168.1.23"), want: "192.168.1.0/24", wire: true},
		{name: "IPv6 subnet", family: 2, mask: 96, address: net.ParseIP("2001:db8:1234:5678::1"), want: "2001:db8:1234:5678::/96", wire: true},
		{name: "IPv4 zero prefix", family: 1, mask: 0, address: net.IPv4zero, want: "0.0.0.0/0", wire: true},
		{name: "invalid prefix", family: 1, mask: 33, address: net.ParseIP("192.168.1.23")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			message := new(dns.Msg)
			message.SetEdns0(1232, false)
			message.IsEdns0().Option = append(message.IsEdns0().Option, &dns.EDNS0_SUBNET{
				Code:          dns.EDNS0SUBNET,
				Family:        tt.family,
				SourceNetmask: tt.mask,
				Address:       tt.address,
			})
			if tt.wire {
				packed, err := message.Pack()
				if err != nil {
					t.Fatal(err)
				}
				message = new(dns.Msg)
				if err := message.Unpack(packed); err != nil {
					t.Fatal(err)
				}
			}
			if got := clientSubnet(message); got != tt.want {
				t.Fatalf("clientSubnet() = %q, want %q", got, tt.want)
			}
		})
	}

	if got := clientSubnet(new(dns.Msg)); got != "" {
		t.Fatalf("clientSubnet() without EDNS = %q, want empty", got)
	}
}

func TestHandleQueryForwardsEDNSAndUsesAdvertisedUDPSize(t *testing.T) {
	upstreamListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	receivedOPT := make(chan *dns.OPT, 1)
	upstream := &dns.Server{
		Listener: upstreamListener,
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, request *dns.Msg) {
			if opt := request.IsEdns0(); opt != nil {
				receivedOPT <- dns.Copy(opt).(*dns.OPT)
			} else {
				t.Error("upstream request has no OPT record")
			}
			response := new(dns.Msg)
			response.SetReply(request)
			for i := 0; i < 30; i++ {
				response.Answer = append(response.Answer, &dns.TXT{
					Hdr: dns.RR_Header{Name: request.Question[0].Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 60},
					Txt: []string{strings.Repeat("x", 40)},
				})
			}
			responseUDPSize := uint16(1232)
			if requestOPT := request.IsEdns0(); requestOPT != nil {
				responseUDPSize = requestOPT.UDPSize()
			}
			response.SetEdns0(responseUDPSize, true)
			response.IsEdns0().Option = append(response.IsEdns0().Option, &dns.EDNS0_NSID{
				Code: dns.EDNS0NSID, Nsid: "0304",
			})
			if err := w.WriteMsg(response); err != nil {
				t.Errorf("write upstream DNS response: %v", err)
			}
		}),
	}
	go func() { _ = upstream.ActivateAndServe() }()
	defer upstream.Shutdown()

	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.UpstreamDNS = []config.UpstreamDNS{{
		Name: "test-edns", Address: upstreamListener.Addr().String(), Protocol: "tcp", Timeout: 3,
	}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	if err := srv.RegisterUpstream(&cfg.UpstreamDNS[0]); err != nil {
		t.Fatal(err)
	}

	downstreamConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	downstream := &dns.Server{
		PacketConn: downstreamConn, Handler: dns.HandlerFunc(srv.handleQuery),
	}
	go func() { _ = downstream.ActivateAndServe() }()
	defer downstream.Shutdown()

	query := new(dns.Msg)
	query.SetQuestion("edns.example.", dns.TypeTXT)
	query.SetEdns0(1400, true)
	query.IsEdns0().Option = append(query.IsEdns0().Option, &dns.EDNS0_LOCAL{
		Code: dns.EDNS0LOCALSTART, Data: []byte{1, 2},
	})
	query.IsEdns0().Option = append(query.IsEdns0().Option, &dns.EDNS0_NSID{Code: dns.EDNS0NSID})
	queryBytes, err := query.Pack()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialUDP("udp", nil, downstreamConn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(queryBytes); err != nil {
		t.Fatal(err)
	}
	wire := make([]byte, 4096)
	n, err := conn.Read(wire)
	if err != nil {
		t.Fatal(err)
	}
	wire = wire[:n]
	response := new(dns.Msg)
	if err := response.Unpack(wire); err != nil {
		t.Fatal(err)
	}
	select {
	case upstreamOPT := <-receivedOPT:
		if upstreamOPT.UDPSize() != 1232 || !upstreamOPT.Do() || len(upstreamOPT.Option) != 1 {
			t.Fatalf("upstream OPT = %#v, want 1232, DO, and NSID", upstreamOPT)
		}
		if _, ok := upstreamOPT.Option[0].(*dns.EDNS0_NSID); !ok {
			t.Fatalf("upstream EDNS options = %v, want NSID", upstreamOPT.Option)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive query")
	}
	if !response.Truncated || len(response.Answer) >= 30 {
		t.Fatalf("response truncated=%t, answers=%d; want truncation at 1232", response.Truncated, len(response.Answer))
	}
	if len(wire) <= 512 || len(wire) > 1232 {
		t.Fatalf("response size = %d, want greater than 512 and at most 1232", len(wire))
	}
	responseOPT := response.IsEdns0()
	if responseOPT == nil || responseOPT.UDPSize() != 1232 || !responseOPT.Do() || len(responseOPT.Option) != 1 {
		t.Fatalf("response OPT = %v, want NSID, DO, and server UDP size", responseOPT)
	}
	if option, ok := responseOPT.Option[0].(*dns.EDNS0_NSID); !ok || option.Nsid != "0304" {
		t.Fatalf("response EDNS options = %v, want upstream NSID", responseOPT.Option)
	}
	if _, _, err := (&dns.Client{Net: "udp", Timeout: 5 * time.Second}).Exchange(query, downstreamConn.LocalAddr().String()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-receivedOPT:
	case <-time.After(2 * time.Second):
		t.Fatal("response with an EDNS option was cached")
	}
	query.IsEdns0().SetUDPSize(512)
	queryWire, err := query.Pack()
	if err != nil {
		t.Fatal(err)
	}
	udpClient, err := net.DialUDP("udp", nil, downstreamConn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer udpClient.Close()
	if err := udpClient.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := udpClient.Write(queryWire); err != nil {
		t.Fatal(err)
	}
	udpResponseWire := make([]byte, 4096)
	responseSize, err := udpClient.Read(udpResponseWire)
	if err != nil {
		t.Fatal(err)
	}
	if responseSize > 512 {
		t.Fatalf("truncated UDP response size = %d, want at most 512", responseSize)
	}
	smallResponse := new(dns.Msg)
	if err := smallResponse.Unpack(udpResponseWire[:responseSize]); err != nil {
		t.Fatal(err)
	}
	select {
	case opt := <-receivedOPT:
		if opt.UDPSize() != 1232 {
			t.Fatalf("upstream UDP size = %d, want 1232", opt.UDPSize())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive the 512-byte EDNS query")
	}
	if !smallResponse.Truncated {
		t.Fatal("512-byte EDNS payload limit did not truncate the response")
	}
	tcpListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	tcpServer := &dns.Server{Listener: tcpListener, Handler: dns.HandlerFunc(srv.handleQuery), NotifyStartedFunc: func() { close(ready) }}
	go func() { _ = tcpServer.ActivateAndServe() }()
	<-ready
	defer tcpServer.Shutdown()
	tcpResponse, _, err := (&dns.Client{Net: "tcp", Timeout: 5 * time.Second}).Exchange(query, tcpListener.Addr().String())
	if err != nil || tcpResponse.Truncated || len(tcpResponse.Answer) != 30 {
		t.Fatalf("TCP response = %v, error %v; want all 30 answers", tcpResponse, err)
	}
}

func TestPreloadRefreshesNearExpiryCacheEntry(t *testing.T) {
	upstreamAddress := startTestUpstream(t)
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.UpstreamDNS = []config.UpstreamDNS{{
		Name:     "test",
		Address:  upstreamAddress,
		Protocol: "udp",
		Timeout:  1,
	}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	if err := srv.RegisterUpstream(&cfg.UpstreamDNS[0]); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	srv.cache.Set("example.com.:1", &cache.CacheEntry{
		Query:      "example.com.",
		QueryType:  dns.TypeA,
		Answers:    []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "example.com.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 8}, A: net.IPv4(198, 51, 100, 1)}},
		TTL:        8,
		CreatedAt:  now.Add(-6 * time.Second),
		ExpireTime: now.Add(time.Second),
		HitCount:   9,
	})

	srv.preloadCacheEntries()
	srv.queryWG.Wait()

	entry, found := srv.cache.Get("example.com.:1")
	if !found {
		t.Fatal("expected refreshed cache entry")
	}
	answer, ok := entry.Answers[0].(*dns.A)
	if !ok || !answer.A.Equal(net.IPv4(192, 0, 2, 1)) {
		t.Fatalf("expected refreshed A record, got %#v", entry.Answers)
	}
	if !entry.CreatedAt.After(now) {
		t.Fatalf("expected refresh timestamp after %v, got %v", now, entry.CreatedAt)
	}
	if entry.HitCount != 10 {
		t.Fatalf("refresh lost hit count: got %d, want 10 including Get", entry.HitCount)
	}
}

func TestPreloadConcurrency(t *testing.T) {
	tests := []struct {
		cacheSize int
		want      int
	}{
		{1, 16}, {128, 16}, {2048, 16}, {2049, 17},
		{2176, 17}, {2177, 18}, {4096, 32}, {8064, 63},
		{8065, 64}, {8192, 64}, {8193, 64}, {int(^uint(0) >> 1), 64},
	}
	for _, tt := range tests {
		if got := preloadConcurrency(tt.cacheSize); got != tt.want {
			t.Errorf("preloadConcurrency(%d) = %d, want %d", tt.cacheSize, got, tt.want)
		}
	}
}

func TestPreloadUsesBoundedConcurrentWorkers(t *testing.T) {
	for _, tt := range []struct {
		cacheSize int
		limit     int
	}{{2048, 16}, {2049, 17}, {4096, 32}, {8193, 64}} {
		t.Run(fmt.Sprint(tt.cacheSize), func(t *testing.T) {
			testPreloadUsesBoundedConcurrentWorkers(t, tt.cacheSize, tt.limit)
		})
	}
}

func testPreloadUsesBoundedConcurrentWorkers(t *testing.T, cacheSize, limit int) {
	t.Helper()
	packetConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 2*limit)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	upstream := &dns.Server{
		PacketConn: packetConn,
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, request *dns.Msg) {
			started <- struct{}{}
			<-release
			response := new(dns.Msg)
			response.SetReply(request)
			response.Answer = []dns.RR{&dns.A{
				Hdr: dns.RR_Header{Name: request.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 120},
				A:   net.IPv4(192, 0, 2, 1),
			}}
			if err := w.WriteMsg(response); err != nil {
				t.Errorf("write upstream response: %v", err)
			}
		}),
	}
	go func() { _ = upstream.ActivateAndServe() }()
	defer func() { unblock(); _ = upstream.Shutdown() }()
	cfg := config.DefaultConfig()
	cfg.CacheSize = cacheSize
	cfg.UseLocalResolv = false
	cfg.UpstreamDNS = []config.UpstreamDNS{{Name: "test", Protocol: "udp", Address: packetConn.LocalAddr().String(), Timeout: 5}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	if err := srv.RegisterUpstream(&cfg.UpstreamDNS[0]); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i := 0; i < 2*limit; i++ {
		name := fmt.Sprintf("preload%d.example.", i)
		srv.cache.Set(name+":1", &cache.CacheEntry{
			Query: name, QueryType: dns.TypeA, TTL: 120,
			CreatedAt: now.Add(-100 * time.Second), ExpireTime: now.Add(20 * time.Second), HitCount: 5,
		})
	}
	srv.preloadCacheEntries()
	defer func() { unblock(); srv.queryWG.Wait() }()
	for i := 0; i < limit; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d refreshes started concurrently", i)
		}
	}
	select {
	case <-started:
		t.Fatal("preload exceeded its concurrency bound")
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	done := make(chan struct{})
	go func() {
		srv.queryWG.Wait()
		srv.preloadCacheEntries()
		srv.queryWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("preload batch did not finish")
	}
	for _, entry := range srv.cache.GetAllEntries() {
		if entry.CreatedAt.Before(now) || entry.HitCount != 5 || len(entry.Answers) != 1 {
			t.Fatalf("entry not refreshed correctly: %#v", entry)
		}
	}
}

func TestStartReturnsListenErrorsAndReleasesPartialBinds(t *testing.T) {
	tcpListener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcpListener.Close()

	cfg := config.DefaultConfig()
	cfg.Port = tcpListener.Addr().(*net.TCPAddr).Port
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	if err := srv.Start(); err == nil {
		t.Fatal("expected Start to report the occupied TCP port")
	}
	udpConn, err := net.ListenPacket("udp", fmt.Sprintf(":%d", cfg.Port))
	if err != nil {
		t.Fatalf("Start did not release its UDP socket after TCP bind failed: %v", err)
	}
	udpConn.Close()
}

func TestResolveQueryNXDOMAINRuleDoesNotQueryUpstream(t *testing.T) {
	listPath := filepath.Join(t.TempDir(), "blocked.txt")
	if err := os.WriteFile(listPath, []byte("blocked.example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.CacheEnabled = false
	cfg.DomainLists = []config.DomainList{{Name: "blocked", File: listPath}}
	cfg.Rules = []config.Rule{{
		ID:          "blocked",
		DomainLists: []string{"blocked"},
		Action:      "nxdomain",
	}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	if err := srv.LoadDomainList("blocked", listPath); err != nil {
		t.Fatal(err)
	}

	result := srv.resolveQuery("blocked.example.", dns.TypeA)
	if result == nil || result.Rcode != dns.RcodeNameError || result.MatchedRule != "blocked" {
		t.Fatalf("unexpected NXDOMAIN result: %#v", result)
	}
}

func TestQueryZeroIPRuleBypassesCacheWithoutUpstream(t *testing.T) {
	listPath := filepath.Join(t.TempDir(), "blocked.txt")
	if err := os.WriteFile(listPath, []byte("blocked.example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.DomainLists = []config.DomainList{{Name: "blocked", File: listPath}}
	cfg.Rules = []config.Rule{{ID: "blocked", DomainLists: []string{"blocked"}, Action: "zeroip"}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	if err := srv.LoadDomainList("blocked", listPath); err != nil {
		t.Fatal(err)
	}

	for i, qtype := range []uint16{dns.TypeA, dns.TypeAAAA} {
		want := []string{"0.0.0.0", "::"}[i]
		for pass := 0; pass < 2; pass++ {
			result, err := srv.Query("blocked.example.", qtype)
			if err != nil {
				t.Fatal(err)
			}
			if result.CacheHit || result.PrefetchWait || result.TTL != localAnswerTTL || result.Path() != "ZERO-IP RULE" || result.Rcode != dns.RcodeSuccess ||
				len(result.Answers) != 1 || result.Answers[0] != want {
				t.Fatalf("type %d pass %d: unexpected result %#v", qtype, pass, result)
			}
			if srv.GetCacheSize() != 0 {
				t.Fatal("zero-IP rule response entered cache")
			}
		}
	}
}

func TestQueryNXDOMAINRuleBypassesCache(t *testing.T) {
	listPath := filepath.Join(t.TempDir(), "blocked.txt")
	if err := os.WriteFile(listPath, []byte("blocked.example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.DomainLists = []config.DomainList{{Name: "blocked", File: listPath}}
	cfg.Rules = []config.Rule{{ID: "blocked", DomainLists: []string{"blocked"}, Action: "nxdomain"}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	if err := srv.LoadDomainList("blocked", listPath); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 2; pass++ {
		result, err := srv.Query("blocked.example.", dns.TypeA)
		if err != nil {
			t.Fatal(err)
		}
		if result.CacheHit || result.PrefetchWait || result.TTL != localAnswerTTL || result.Path() != "NXDOMAIN RULE" || result.Rcode != dns.RcodeNameError {
			t.Fatalf("pass %d: unexpected result %#v", pass, result)
		}
		if srv.GetCacheSize() != 0 {
			t.Fatal("NXDOMAIN rule response entered cache")
		}
	}
}

func startTestUpstream(t *testing.T) string {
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
			switch request.Question[0].Qtype {
			case dns.TypeA:
				response.Answer = append(response.Answer, &dns.A{
					Hdr: dns.RR_Header{Name: request.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 77},
					A:   net.IPv4(192, 0, 2, 1),
				})
			case dns.TypeAAAA:
				response.Answer = append(response.Answer, &dns.AAAA{
					Hdr:  dns.RR_Header{Name: request.Question[0].Name, Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: 42},
					AAAA: net.ParseIP("2001:db8::1"),
				})
			case dns.TypeMX:
				response.Answer = append(response.Answer, &dns.MX{
					Hdr:        dns.RR_Header{Name: request.Question[0].Name, Rrtype: dns.TypeMX, Class: dns.ClassINET, Ttl: 55},
					Preference: 10, Mx: "mx.example.com.",
				})
			case dns.TypeTXT:
				response.Answer = append(response.Answer, &dns.TXT{
					Hdr: dns.RR_Header{Name: request.Question[0].Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 55},
					Txt: []string{"v=spf1 -all"},
				})
			case dns.TypeHTTPS:
				response.Answer = append(response.Answer, &dns.HTTPS{SVCB: dns.SVCB{
					Hdr:      dns.RR_Header{Name: request.Question[0].Name, Rrtype: dns.TypeHTTPS, Class: dns.ClassINET, Ttl: 55},
					Priority: 1, Target: ".",
					Value: []dns.SVCBKeyValue{&dns.SVCBIPv6Hint{Hint: []net.IP{net.ParseIP("2001:db8::1")}}},
				}})
			}
			_ = w.WriteMsg(response)
		}),
	}
	go func() {
		_ = server.ActivateAndServe()
	}()
	t.Cleanup(func() {
		_ = server.Shutdown()
	})
	return packetConn.LocalAddr().String()
}

func TestRefreshLocalResolversPicksUpFileCreatedAfterStart(t *testing.T) {
	upstreamAddress := startTestUpstream(t)
	resolvFile := filepath.Join(t.TempDir(), "resolv.conf.auto")

	cfg := config.DefaultConfig()
	cfg.CacheEnabled = false
	cfg.UseLocalResolv = true
	cfg.LocalResolvFile = resolvFile
	cfg.Rules = []config.Rule{{ID: "fallback", IgnoreDomainMatch: true, Upstreams: []string{"local-resolv-1"}}}

	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	if result := srv.resolveQuery("example.com.", dns.TypeA); result != nil {
		t.Fatalf("query succeeded before the resolver file existed: %#v", result)
	}

	if err := os.WriteFile(resolvFile, []byte("nameserver "+upstreamAddress+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv.refreshLocalResolvers()

	result := srv.resolveQuery("example.com.", dns.TypeA)
	if result == nil || len(result.Records) != 1 || result.UsedUpstream != "local-resolv-1" {
		t.Fatalf("query after resolver file appeared returned unexpected result: %#v", result)
	}

	if err := os.WriteFile(resolvFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	srv.refreshLocalResolvers()
	for _, upstream := range srv.upstreamsSnapshot() {
		if strings.HasPrefix(upstream.Name, config.LocalResolverPrefix) {
			t.Fatalf("stale local upstream was kept: %#v", upstream)
		}
	}
}

func TestLocalResolverChangeTriggersUpstreamNFTRefresh(t *testing.T) {
	resolvFile := filepath.Join(t.TempDir(), "resolv.conf.auto")
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = true
	cfg.LocalResolvFile = resolvFile
	cfg.Rules = []config.Rule{{
		ID:             "direct",
		AddUpstreamIPs: true,
		Upstreams:      []string{"local-resolv-1", "local-resolv-2"},
		IPv4NFTSets:    []string{"inet/fw4/ipv4"},
		IPv6NFTSets:    []string{"inet/fw4/ipv6"},
	}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	manager := &recordingNFTSetManager{added: make(map[string][]string), contents: make(map[string][]string)}
	srv.nftMgr = manager

	if complete := srv.refreshUpstreamNFTSets(); !complete {
		t.Fatal("missing upstreams must not force retries; the local resolver trigger covers them")
	}
	if len(manager.added) != 0 {
		t.Fatalf("nothing should be added before resolvers exist: %#v", manager.added)
	}

	if err := os.WriteFile(resolvFile, []byte("nameserver 192.0.2.53\nnameserver 2001:db8::53\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv.refreshLocalResolvers()

	select {
	case <-srv.nftRefreshNow:
	default:
		t.Fatal("local resolver update did not request an upstream nftset refresh")
	}

	srv.refreshUpstreamNFTSets()
	if got := manager.added["inet/fw4/ipv4"]; len(got) != 1 || got[0] != "192.0.2.53" {
		t.Errorf("IPv4 set = %#v, want 192.0.2.53", got)
	}
	if got := manager.added["inet/fw4/ipv6"]; len(got) != 1 || got[0] != "2001:db8::53" {
		t.Errorf("IPv6 set = %#v, want 2001:db8::53", got)
	}
}

func TestRefreshUpstreamNFTSetsReportsIncompleteOnLookupFailure(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.UpstreamDNS = []config.UpstreamDNS{{Name: "doh", Address: "https://resolver.example/dns-query", Protocol: "doh"}}
	cfg.Rules = []config.Rule{{ID: "r", AddUpstreamIPs: true, Upstreams: []string{"doh"}, IPv4NFTSets: []string{"inet/fw4/ipv4"}}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	srv.nftMgr = &recordingNFTSetManager{added: make(map[string][]string), contents: make(map[string][]string)}
	srv.lookupIPs = func(context.Context, string) ([]net.IP, error) { return nil, fmt.Errorf("dns not ready") }

	if srv.refreshUpstreamNFTSets() {
		t.Fatal("a failed endpoint lookup must be reported so the refresh is retried soon")
	}
}

func TestSequentialUpstreamsUseTheirOwnTimeouts(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for two upstream timeouts")
	}
	silent := func() string {
		conn, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn.LocalAddr().String()
	}
	good := startTestUpstream(t)

	cfg := config.DefaultConfig()
	cfg.QueryStrategy = config.StrategyStrict
	cfg.UseLocalResolv = false
	cfg.CacheEnabled = false
	cfg.UpstreamDNS = []config.UpstreamDNS{
		{Name: "silent-1", Address: silent(), Protocol: "udp", Timeout: 3},
		{Name: "silent-2", Address: silent(), Protocol: "udp", Timeout: 3},
		{Name: "good", Address: good, Protocol: "udp", Timeout: 3},
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	for i := range cfg.UpstreamDNS {
		if err := srv.RegisterUpstream(&cfg.UpstreamDNS[i]); err != nil {
			t.Fatal(err)
		}
	}

	result := srv.resolveQuery("example.com.", dns.TypeA)
	if result == nil || result.UsedUpstream != "good" {
		t.Fatalf("later upstream was not tried after earlier ones timed out: %#v", result)
	}
}

func startServFailUpstream(t *testing.T, queries *atomic.Int32) string {
	t.Helper()
	packetConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &dns.Server{
		PacketConn: packetConn,
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, request *dns.Msg) {
			queries.Add(1)
			// Omitting the question makes the SERVFAIL invalid, so it cannot win.
			response := new(dns.Msg)
			response.SetRcode(request, dns.RcodeServerFailure)
			response.Question = nil
			_ = w.WriteMsg(response)
		}),
	}
	go func() {
		_ = server.ActivateAndServe()
	}()
	t.Cleanup(func() {
		_ = server.Shutdown()
	})
	return packetConn.LocalAddr().String()
}

func TestServiceAndPTRFailuresAreRetried(t *testing.T) {
	var queries atomic.Int32
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.CacheEnabled = true
	cfg.CachePrefetch = false
	cfg.UpstreamDNS = []config.UpstreamDNS{{Name: "bad", Address: startServFailUpstream(t, &queries), Protocol: "udp", Timeout: 3}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	for i := range cfg.UpstreamDNS {
		if err := srv.RegisterUpstream(&cfg.UpstreamDNS[i]); err != nil {
			t.Fatal(err)
		}
	}

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	listener := &dns.Server{
		PacketConn: pc, Handler: dns.HandlerFunc(srv.handleQuery),
		NotifyStartedFunc: func() { close(ready) },
	}
	go func() {
		if err := listener.ActivateAndServe(); err != nil {
			t.Errorf("serve downstream DNS: %v", err)
		}
	}()
	<-ready
	defer listener.Shutdown()
	for _, queryType := range []uint16{dns.TypeHTTPS, dns.TypeSVCB, dns.TypePTR, dns.TypeA} {
		t.Run(dns.TypeToString[queryType], func(t *testing.T) {
			before := queries.Load()
			query := new(dns.Msg)
			query.SetQuestion("failure.example.", queryType)
			for i := 0; i < 2; i++ {
				response, _, err := (&dns.Client{Timeout: 5 * time.Second}).Exchange(query, pc.LocalAddr().String())
				if err != nil || response.Rcode != dns.RcodeServerFailure {
					t.Fatalf("response = %v, error = %v; want SERVFAIL", response, err)
				}
			}
			if got := queries.Load() - before; got != 2 {
				t.Fatalf("upstream queried %d times, want 2", got)
			}
		})
	}
}

func TestServiceQueriesUseUpstreamTimeout(t *testing.T) {
	for _, queryType := range []uint16{dns.TypeHTTPS, dns.TypeSVCB} {
		queryType := queryType
		t.Run(dns.TypeToString[queryType], func(t *testing.T) {
			t.Parallel()
			pc, err := net.ListenPacket("udp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			upstream := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, request *dns.Msg) {
				time.Sleep(5250 * time.Millisecond)
				response := new(dns.Msg)
				response.SetReply(request)
				record := dns.SVCB{
					Hdr:      dns.RR_Header{Name: request.Question[0].Name, Rrtype: queryType, Class: dns.ClassINET, Ttl: 60},
					Priority: 1, Target: ".",
				}
				if queryType == dns.TypeHTTPS {
					response.Answer = []dns.RR{&dns.HTTPS{SVCB: record}}
				} else {
					response.Answer = []dns.RR{&record}
				}
				_ = w.WriteMsg(response)
			})}
			go func() {
				if err := upstream.ActivateAndServe(); err != nil {
					t.Errorf("serve upstream DNS: %v", err)
				}
			}()
			defer upstream.Shutdown()
			cfg := config.DefaultConfig()
			cfg.UseLocalResolv = false
			cfg.CacheEnabled = false
			cfg.UpstreamDNS = []config.UpstreamDNS{{Name: "slow", Address: pc.LocalAddr().String(), Protocol: "udp", Timeout: 8}}
			srv, err := NewServer(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Stop()
			if err := srv.RegisterUpstream(&cfg.UpstreamDNS[0]); err != nil {
				t.Fatal(err)
			}
			result, err := srv.Query("slow.example.", queryType)
			if err != nil || result == nil || result.Rcode != dns.RcodeSuccess || len(result.Records) != 1 {
				t.Fatalf("slow upstream response = %#v, error = %v", result, err)
			}
		})
	}
}

func TestServiceAndPTRFailuresUseWarningLimiter(t *testing.T) {
	srv, err := NewServer(config.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	for _, queryType := range []uint16{dns.TypeHTTPS, dns.TypeSVCB, dns.TypePTR} {
		rule := dns.TypeToString[queryType]
		srv.logResolveFailure("failure.example.", rule, rule, "", errors.New("upstream timeout"))
		if _, ok := srv.warnLimit.entries[rule]; !ok {
			t.Errorf("%s failure did not use the warning limiter", rule)
		}
	}
}

func TestFailureReason(t *testing.T) {
	tests := map[string]string{
		"all upstreams failed for x.: u: UDP query failed for 1.1.1.1:53: read udp: i/o timeout": "Upstream timeout",
		"u: UDP query failed: dial udp: connect: connection refused":                             "Upstream connection refused",
		"u: DoH query failed for https://h: dial tcp: lookup h: no such host":                    "Upstream host unresolvable",
		"something odd": "All upstreams failed",
	}
	for msg, want := range tests {
		if got := failureReason(errors.New(msg)); got != want {
			t.Errorf("failureReason(%q) = %q, want %q", msg, got, want)
		}
	}
	if got := failureReason(errNoUpstream); got != "No upstream configured" {
		t.Errorf("got %q", got)
	}
}

func TestStopCancelsCachePrefetch(t *testing.T) {
	packetConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 1)
	upstream := &dns.Server{
		PacketConn: packetConn,
		Handler: dns.HandlerFunc(func(dns.ResponseWriter, *dns.Msg) {
			started <- struct{}{}
		}),
	}
	go func() { _ = upstream.ActivateAndServe() }()
	defer upstream.Shutdown()
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.UpstreamDNS = []config.UpstreamDNS{{Name: "silent", Protocol: "udp", Address: packetConn.LocalAddr().String(), Timeout: 10}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.RegisterUpstream(&cfg.UpstreamDNS[0]); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	srv.cache.Set("www.example.:1", &cache.CacheEntry{
		Query: "www.example.", QueryType: dns.TypeA, TTL: 120,
		CreatedAt: now.Add(-100 * time.Second), ExpireTime: now.Add(20 * time.Second),
	})
	srv.preloadWG.Add(1)
	go func() { defer srv.preloadWG.Done(); srv.preloadLoop() }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		srv.Stop()
		t.Fatal("preload did not start")
	}
	done := make(chan struct{})
	go func() { srv.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Stop did not cancel and join active preload")
	}
}

func TestConcurrentQueryOnlyProcessesWinningResponse(t *testing.T) {
	badReturned := make(chan struct{})
	start := func(bad bool) (*dns.Server, string) {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		upstream := &dns.Server{
			PacketConn: pc,
			Handler: dns.HandlerFunc(func(w dns.ResponseWriter, request *dns.Msg) {
				response := new(dns.Msg)
				response.SetReply(request)
				ip := net.IPv4(192, 0, 2, 1)
				if bad {
					response.Question[0].Qtype = dns.TypeAAAA
					ip = net.IPv4(192, 0, 2, 99)
				} else {
					<-badReturned
				}
				response.Answer = []dns.RR{&dns.A{
					Hdr: dns.RR_Header{Name: request.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
					A:   ip,
				}}
				if err := w.WriteMsg(response); err != nil {
					t.Errorf("write upstream response: %v", err)
				}
				if bad {
					close(badReturned)
				}
			}),
		}
		go func() { _ = upstream.ActivateAndServe() }()
		return upstream, pc.LocalAddr().String()
	}
	bad, badAddress := start(true)
	defer bad.Shutdown()
	good, goodAddress := start(false)
	defer good.Shutdown()
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.QueryStrategy = config.StrategyConcurrent
	cfg.Rules = []config.Rule{{
		ID: "fallback", IgnoreDomainMatch: true, Action: "ipv4+ipv6",
		Upstreams: []string{"bad", "good"}, IPv4NFTSets: []string{"inet/fw4/test"},
	}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	manager := &recordingNFTSetManager{added: make(map[string][]string), contents: make(map[string][]string)}
	srv.nftMgr = manager
	for _, upstream := range []*config.UpstreamDNS{
		{Name: "bad", Protocol: "udp", Address: badAddress, Timeout: 1},
		{Name: "good", Protocol: "udp", Address: goodAddress, Timeout: 1},
	} {
		if err := srv.RegisterUpstream(upstream); err != nil {
			t.Fatal(err)
		}
	}
	for pass := 0; pass < 2; pass++ {
		result, err := srv.Query("www.example.", dns.TypeA)
		if err != nil || result == nil || result.UsedUpstream != "good" || result.CacheHit != (pass == 1) {
			t.Fatalf("pass %d: result=%#v, error=%v", pass, result, err)
		}
	}
	if got := manager.added["inet/fw4/test"]; len(got) != 1 || got[0] != "192.0.2.1" {
		t.Fatalf("non-winning response entered nftables processing: %v", got)
	}
	if entries := srv.cache.GetAllEntries(); len(entries) != 1 || entries[0].Upstream != "good" {
		t.Fatalf("non-winning response entered cache: %#v", entries)
	}
}

func TestCNAMECompletionCachesTerminalNegativeResult(t *testing.T) {
	for _, code := range []int{dns.RcodeSuccess, dns.RcodeNameError} {
		t.Run(dns.RcodeToString[code], func(t *testing.T) {
			pc, err := net.ListenPacket("udp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			upstream := &dns.Server{
				PacketConn: pc,
				Handler: dns.HandlerFunc(func(w dns.ResponseWriter, query *dns.Msg) {
					calls.Add(1)
					response := new(dns.Msg)
					response.SetReply(query)
					if query.Question[0].Name == "alias.example." {
						response.Answer = []dns.RR{&dns.CNAME{
							Hdr:    dns.RR_Header{Name: "alias.example.", Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 300},
							Target: "terminal.example.",
						}}
					} else {
						response.Rcode = code
						response.Ns = []dns.RR{&dns.SOA{
							Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 120},
							Ns:  "ns.example.", Mbox: "hostmaster.example.", Minttl: 20,
						}}
					}
					if err := w.WriteMsg(response); err != nil {
						t.Errorf("write upstream response: %v", err)
					}
				}),
			}
			go func() { _ = upstream.ActivateAndServe() }()
			defer upstream.Shutdown()
			cfg := config.DefaultConfig()
			cfg.UseLocalResolv = false
			cfg.QueryStrategy = config.StrategyConcurrent
			cfg.UpstreamDNS = []config.UpstreamDNS{{Name: "test", Protocol: "udp", Address: pc.LocalAddr().String(), Timeout: 1}}
			srv, err := NewServer(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Stop()
			if err := srv.RegisterUpstream(&cfg.UpstreamDNS[0]); err != nil {
				t.Fatal(err)
			}
			for pass := 0; pass < 2; pass++ {
				result, err := srv.Query("alias.example.", dns.TypeAAAA)
				if err != nil {
					t.Fatal(err)
				}
				if result.CacheHit != (pass == 1) || result.Rcode != code || result.TTL != 20 ||
					len(result.Records) != 1 || len(result.Authority) != 1 {
					t.Fatalf("pass %d: incorrect combined negative result: %#v", pass, result)
				}
				if got := result.Authority[0].Header().Ttl; got != 20 {
					t.Fatalf("pass %d: CNAME terminal SOA TTL=%d, want 20", pass, got)
				}
			}

			if got := calls.Load(); got != 2 {
				t.Fatalf("want initial plus terminal query only, got %d calls", got)
			}
		})
	}
}

func TestSOALessCNAMENODATAIsReturnedButNotCached(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	upstream := &dns.Server{
		PacketConn: pc,
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, query *dns.Msg) {
			calls.Add(1)
			response := new(dns.Msg)
			response.SetReply(query)
			if query.Question[0].Name == "alias.example." {
				response.Answer = []dns.RR{&dns.CNAME{
					Hdr:    dns.RR_Header{Name: "alias.example.", Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: 300},
					Target: "terminal.example.",
				}}
			}
			if err := w.WriteMsg(response); err != nil {
				t.Errorf("write upstream response: %v", err)
			}
		}),
	}
	go func() { _ = upstream.ActivateAndServe() }()
	defer upstream.Shutdown()
	cfg := config.DefaultConfig()
	cfg.UseLocalResolv = false
	cfg.QueryStrategy = config.StrategyConcurrent
	cfg.UpstreamDNS = []config.UpstreamDNS{{Name: "test", Protocol: "udp", Address: pc.LocalAddr().String(), Timeout: 1}}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	if err := srv.RegisterUpstream(&cfg.UpstreamDNS[0]); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 2; pass++ {
		result, err := srv.Query("alias.example.", dns.TypeAAAA)
		if err != nil {
			t.Fatal(err)
		}
		if result.CacheHit || result.Rcode != dns.RcodeSuccess || result.TTL != 0 ||
			len(result.Records) != 1 || len(result.Authority) != 0 {
			t.Fatalf("incorrect uncacheable CNAME NODATA: %#v", result)
		}
	}
	if got := calls.Load(); got != 4 || srv.cache.Size() != 0 {
		t.Fatalf("SOA-less NODATA was cached: upstream calls=%d cache size=%d", got, srv.cache.Size())
	}
}
