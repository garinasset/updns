package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/garinasset/updns/cache"
	"github.com/garinasset/updns/config"
	"github.com/garinasset/updns/logging"
	"github.com/garinasset/updns/nftset"
	"github.com/garinasset/updns/resolver"
	"github.com/garinasset/updns/rules"
	"github.com/miekg/dns"
)

// Server represents the DNS server
type Server struct {
	cfg                 *config.Config
	upstreamMu          sync.RWMutex
	resolver            *resolver.Resolver
	cache               *cache.Cache
	cacheTypes          map[uint16]struct{}
	matcher             *rules.Matcher
	nftMgr              nftSetManager
	lookupIPs           func(context.Context, string) ([]net.IP, error)
	udpServer           *dns.Server
	tcpServer           *dns.Server
	controlListener     net.Listener
	controlSocketPath   string
	stopChan            chan struct{}
	ctx                 context.Context
	cancel              context.CancelFunc
	preloadWG           sync.WaitGroup
	queryMu             sync.Mutex
	queryWG             sync.WaitGroup
	flights             map[string]*queryFlight
	nonrecursiveFlights map[nonrecursiveKey]*nonrecursiveFlight
	preloading          int
	preloadWake         chan struct{}
	nftRefreshNow       chan struct{}
	logQuery            bool
	started             bool
	warnLimit           *warnLimiter
	bindings            *serviceBindings
	local               *localDNS
	cacheStatusInfo     fs.FileInfo
	cacheStatusSize     int
	listUpdateMu        sync.Mutex
	listStatusMu        sync.RWMutex
	listStatuses        map[string]DomainListStatus
	listUpdateWG        sync.WaitGroup
	listStartMu         sync.Mutex
}

const cacheStatusPath = "/tmp/updns_cache_size"
const upstreamNFTRefreshInterval = 5 * time.Minute
const upstreamNFTRetryInterval = 30 * time.Second
const localResolverWatchInterval = 5 * time.Second

func preloadConcurrency(cacheSize int) int {
	concurrency := cacheSize / 128
	if cacheSize%128 != 0 {
		concurrency++
	}
	if concurrency < 16 {
		return 16
	}
	if concurrency > 64 {
		return 64
	}
	return concurrency
}

type nftSetManager interface {
	AddIPsToSet([]string, string) error
	FlushSet(string) error
	GetSetContents(string) ([]string, error)
}

// QueryResult contains information about a DNS query result
type QueryResult struct {
	Domain        string          `json:"domain"`
	QueryType     string          `json:"query_type"`
	Answers       []string        `json:"answers"`
	AnswerRecords []string        `json:"answer_records,omitempty"`
	CacheHit      bool            `json:"cache_hit"`
	PrefetchWait  bool            `json:"prefetch_wait,omitempty"`
	LocalAnswer   bool            `json:"local_answer,omitempty"`
	MatchedRule   string          `json:"matched_rule"`
	Action        string          `json:"action"`
	IPv4NFTSets   []string        `json:"ipv4_nft_sets"`
	IPv6NFTSets   []string        `json:"ipv6_nft_sets"`
	IPv4InSets    map[string]bool `json:"ipv4_in_sets"`
	IPv6InSets    map[string]bool `json:"ipv6_in_sets"`
	UsedUpstream  string          `json:"used_upstream"`
	Records       []dns.RR        `json:"-"`
	Authority     []dns.RR        `json:"-"`
	Additional    []dns.RR        `json:"-"`
	Rcode         int             `json:"rcode"`
	TTL           uint32          `json:"ttl"`
	// Error is a short, normalized failure reason; set only when the query failed.
	Error string `json:"error,omitempty"`
	route string
}

// NewServer creates a new DNS server
func NewServer(cfg *config.Config) (*Server, error) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:           cfg,
		stopChan:      make(chan struct{}),
		ctx:           ctx,
		cancel:        cancel,
		preloadWake:   make(chan struct{}, 1),
		nftRefreshNow: make(chan struct{}, 1),
		logQuery:      cfg.LogQuery,
		warnLimit:     newWarnLimiter(warnInterval),
		bindings:      newServiceBindings(),
		local:         newLocalDNS("/etc/config/dhcp"),
		listStatuses:  make(map[string]DomainListStatus),
	}

	// Initialize components
	s.controlSocketPath = controlSocketPath
	s.resolver = resolver.NewResolver(5 * time.Second)
	s.matcher = rules.NewMatcher()
	s.nftMgr = nftset.NewNFTSetManager()
	s.lookupIPs = func(ctx context.Context, host string) ([]net.IP, error) {
		return net.DefaultResolver.LookupIP(ctx, "ip", host)
	}

	// Initialize cache if enabled
	if cfg.CacheEnabled {
		if len(cfg.CacheRR) == 0 {
			cancel()
			return nil, errors.New("cache_rr must contain at least one type when caching is enabled")
		}
		s.cache = cache.NewCache(cfg.CacheSize)
		s.cacheTypes = make(map[uint16]struct{}, len(cfg.CacheRR))
		for _, rrtype := range cfg.CacheRR {
			s.cacheTypes[rrtype] = struct{}{}
		}
	}

	return s, nil
}

// RegisterUpstream registers an upstream DNS server
func (s *Server) RegisterUpstream(upstream *config.UpstreamDNS) error {
	return s.resolver.RegisterUpstream(upstream)
}

// LoadDomainList loads a domain list
func (s *Server) LoadDomainList(name, filename string) error {
	s.queryMu.Lock()
	defer s.queryMu.Unlock()
	if err := s.matcher.LoadDomainListAs(name, filename); err != nil {
		return err
	}
	return s.bindings.revalidate(s)
}

// Start starts the DNS server
func (s *Server) Start() error {
	addr := fmt.Sprintf(":%d", s.cfg.Port)
	udpConn, err := net.ListenPacket("udp", addr)
	if err != nil {
		return fmt.Errorf("listen on UDP %s: %w", addr, err)
	}
	tcpListener, err := net.Listen("tcp", addr)
	if err != nil {
		udpConn.Close()
		return fmt.Errorf("listen on TCP %s: %w", addr, err)
	}
	controlListener, err := listenControlSocket(s.controlSocketPath)
	if err != nil {
		tcpListener.Close()
		udpConn.Close()
		return fmt.Errorf("listen on control socket %s: %w", s.controlSocketPath, err)
	}
	s.controlListener = controlListener

	mux := dns.NewServeMux()
	mux.HandleFunc(".", s.handleQuery)

	s.udpServer = &dns.Server{
		PacketConn: udpConn,
		Net:        "udp",
		Handler:    mux,
	}

	s.tcpServer = &dns.Server{
		Listener: tcpListener,
		Net:      "tcp",
		Handler:  mux,
	}

	s.started = true
	s.publishCacheSize()

	// Start UDP and TCP servers in goroutines
	go func() {
		if err := s.udpServer.ActivateAndServe(); err != nil {
			logging.Errorf("UDP server error: %v", err)
		}
	}()

	go func() {
		if err := s.tcpServer.ActivateAndServe(); err != nil {
			logging.Errorf("TCP server error: %v", err)
		}
	}()
	go s.serveControl()
	s.startDomainListUpdates()

	if s.cfg.CachePrefetch && s.cache != nil {
		s.preloadWG.Add(1)
		go func() {
			defer s.preloadWG.Done()
			s.preloadLoop()
		}()
	}
	if s.cfg.UseLocalResolv {
		go s.watchLocalResolversLoop(localResolverWatchInterval)
	}
	if hasUpstreamNFTSetRules(s.cfg.Rules) {
		go s.refreshUpstreamNFTSetsLoop()
	}

	logging.Infof("DNS server started on %s (UDP/TCP)", addr)
	return nil
}

func hasUpstreamNFTSetRules(rules []config.Rule) bool {
	for _, rule := range rules {
		if rule.AddUpstreamIPs && !isLocalAnswerAction(rule.Action) &&
			(len(rule.IPv4NFTSets) > 0 || len(rule.IPv6NFTSets) > 0) {
			return true
		}
	}
	return false
}

// refreshUpstreamNFTSetsLoop refreshes upstream endpoint IPs periodically, on
// demand (for example when local resolvers change) and soon again after a
// failed attempt, such as when nftables sets or DNS are not ready yet.
func (s *Server) refreshUpstreamNFTSetsLoop() {
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-timer.C:
		case <-s.nftRefreshNow:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-s.stopChan:
			return
		}

		next := upstreamNFTRefreshInterval
		if !s.refreshUpstreamNFTSets() {
			next = upstreamNFTRetryInterval
		}
		timer.Reset(next)
	}
}

// requestUpstreamNFTRefresh asks the refresh loop to run as soon as possible.
func (s *Server) requestUpstreamNFTRefresh() {
	select {
	case s.nftRefreshNow <- struct{}{}:
	default:
	}
}

// refreshUpstreamNFTSets reports whether every lookup and nftables update succeeded.
func (s *Server) refreshUpstreamNFTSets() bool {
	complete := true
	configured := s.upstreamsSnapshot()
	upstreams := make(map[string]config.UpstreamDNS, len(configured))
	for _, upstream := range configured {
		upstreams[upstream.Name] = upstream
	}

	resolved := make(map[string][]net.IP)
	failed := make(map[string]bool)
	ipv4BySet := make(map[string]map[string]struct{})
	ipv6BySet := make(map[string]map[string]struct{})

	for _, rule := range s.cfg.Rules {
		if !rule.AddUpstreamIPs || isLocalAnswerAction(rule.Action) {
			continue
		}
		for _, name := range rule.Upstreams {
			upstream, found := upstreams[name]
			if !found {
				logging.Warnf("cannot add upstream IPs for rule %s: upstream %s is not configured", rule.ID, name)
				continue
			}
			ips, lookedUp := resolved[name]
			if !lookedUp && !failed[name] {
				var err error
				ips, err = s.resolveUpstreamEndpointIPs(upstream)
				if err != nil {
					logging.Warnf("failed to resolve upstream %s endpoint for nftsets: %v", name, err)
					complete = false
					failed[name] = true
					continue
				}
				resolved[name] = ips
			}
			for _, ip := range ips {
				if ipv4 := ip.To4(); ipv4 != nil {
					for _, setName := range rule.IPv4NFTSets {
						if ipv4BySet[setName] == nil {
							ipv4BySet[setName] = make(map[string]struct{})
						}
						ipv4BySet[setName][ipv4.String()] = struct{}{}
					}
				} else if ipv6 := ip.To16(); ipv6 != nil {
					for _, setName := range rule.IPv6NFTSets {
						if ipv6BySet[setName] == nil {
							ipv6BySet[setName] = make(map[string]struct{})
						}
						ipv6BySet[setName][ipv6.String()] = struct{}{}
					}
				}
			}
		}
	}

	addResolvedIPs := func(setName string, addresses map[string]struct{}) {
		if len(addresses) == 0 {
			return
		}
		existing, err := s.nftMgr.GetSetContents(setName)
		if err != nil {
			logging.Warnf("failed to inspect nftset %s before adding upstream IPs: %v", setName, err)
			complete = false
		} else {
			for _, ip := range existing {
				delete(addresses, ip)
			}
		}
		if len(addresses) == 0 {
			return
		}
		ips := make([]string, 0, len(addresses))
		for ip := range addresses {
			ips = append(ips, ip)
		}
		if err := s.nftMgr.AddIPsToSet(ips, setName); err != nil {
			logging.Warnf("failed to add upstream IPs to nftset %s: %v", setName, err)
			complete = false
		}
	}
	for setName, addresses := range ipv4BySet {
		addResolvedIPs(setName, addresses)
	}
	for setName, addresses := range ipv6BySet {
		addResolvedIPs(setName, addresses)
	}
	return complete
}

func (s *Server) resolveUpstreamEndpointIPs(upstream config.UpstreamDNS) ([]net.IP, error) {
	host, err := upstreamEndpointHost(upstream)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.lookupIPs(ctx, host)
}

func upstreamEndpointHost(upstream config.UpstreamDNS) (string, error) {
	if strings.EqualFold(upstream.Protocol, "doh") {
		endpoint, err := url.Parse(upstream.Address)
		if err != nil {
			return "", fmt.Errorf("invalid DoH URL %q: %w", upstream.Address, err)
		}
		if endpoint.Hostname() == "" {
			return "", fmt.Errorf("DoH URL %q has no host", upstream.Address)
		}
		return endpoint.Hostname(), nil
	}

	if host, _, err := net.SplitHostPort(upstream.Address); err == nil {
		return host, nil
	}
	host := strings.Trim(upstream.Address, "[]")
	if net.ParseIP(host) != nil {
		return host, nil
	}
	if strings.Contains(host, ":") {
		return "", fmt.Errorf("invalid upstream address %q", upstream.Address)
	}
	if host == "" {
		return "", fmt.Errorf("upstream address is empty")
	}
	return host, nil
}

// Stop stops the DNS server
func (s *Server) Stop() error {
	s.listStartMu.Lock()
	close(s.stopChan)
	s.cancel()
	s.listStartMu.Unlock()

	if s.controlListener != nil {
		s.controlListener.Close()
	}
	if s.udpServer != nil {
		s.udpServer.Shutdown()
	}
	if s.tcpServer != nil {
		s.tcpServer.Shutdown()
	}
	s.preloadWG.Wait()
	s.listUpdateWG.Wait()
	s.queryMu.Lock()
	for _, flight := range s.flights {
		flight.cancel()
	}
	s.queryMu.Unlock()
	s.queryWG.Wait()
	s.resolver.CloseIdleConnections()
	if s.cache != nil {
		s.cache.Stop()
	}
	if s.started {
		if err := os.Remove(cacheStatusPath); err != nil && !os.IsNotExist(err) {
			logging.Warnf("failed to remove cache status file: %v", err)
		}
	}

	return nil
}

// Query resolves a domain and reports the cache and rule metadata.
func (s *Server) Query(domain string, queryType uint16) (*QueryResult, error) {
	return s.queryFrom(domain, queryType, "")
}

// queryFrom is Query with the requesting client's address, used for logging.
func (s *Server) queryFrom(domain string, queryType uint16, client string) (*QueryResult, error) {
	return s.queryFromWithMembership(domain, queryType, client, true)
}

func (s *Server) queryFromWithMembership(domain string, queryType uint16, client string, membership bool) (*QueryResult, error) {
	return s.queryFromWithMembershipEDNS(domain, queryType, client, membership, nil)
}

func (s *Server) queryFromWithMembershipEDNS(domain string, queryType uint16, client string, membership bool, requestOPT *dns.OPT) (*QueryResult, error) {
	return s.queryFromWithOptions(domain, queryType, client, membership, requestOPT, resolver.QueryOptions{Class: dns.ClassINET})
}

func (s *Server) queryFromWithOptions(domain string, queryType uint16, client string, membership bool, requestOPT *dns.OPT, options resolver.QueryOptions) (*QueryResult, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	domain = strings.ToLower(dns.Fqdn(domain))
	for attempts := 0; attempts < 3; attempts++ {
		own := s.findMatchingRule(domain)
		route := s.routeForRule(domain, own)
		if route.rule != nil && isLocalAnswerAction(route.rule.Action) {
			s.discardLocalCache(domain, queryType)
			return s.resolveQueryForRouteWithEDNS(resolver.WithQueryOptions(s.ctx, options), domain, queryType, client, "", route, requestOPT)
		}
		if options.Class == dns.ClassINET {
			if result, found := s.queryLocal(domain, queryType, route); found {
				s.discardLocalCache(domain, queryType)
				return result, nil
			}
		}
		result, err := s.queryRoutedWithOptions(domain, queryType, client, own, membership, requestOPT, options)
		if errors.Is(err, errRouteChanged) {
			continue
		}
		if err == nil && result != nil {
			current := s.routeFor(domain)
			if result.route != current.signature {
				continue
			}
		}
		return result, err
	}
	return nil, errRouteChanged
}

func (s *Server) queryRoutedWithOptions(domain string, queryType uint16, client string, own *config.Rule, membership bool, requestOPT *dns.OPT, options resolver.QueryOptions) (*QueryResult, error) {
	_, cacheableType := s.cacheTypes[queryType]
	s.queryMu.Lock()
	if err := s.ctx.Err(); err != nil {
		s.queryMu.Unlock()
		return nil, err
	}
	own = s.findMatchingRule(domain)
	route := s.routeForRule(domain, own)
	cacheKey := cacheKeyFor(domain, queryType)
	if requestOPT != nil {
		var ecs *netip.Prefix
		if route.rule != nil {
			ecs = route.rule.ECS
		}
		fingerprint, err := resolver.EDNSFingerprint(requestOPT, ecs)
		if err != nil {
			s.queryMu.Unlock()
			return nil, err
		}
		if fingerprint != "" {
			cacheKey = cacheKeyForEDNS(domain, queryType, fingerprint)
		}
	}
	if options.Class != dns.ClassINET || options.CheckingDisabled {
		cacheKey += fmt.Sprintf(":class:%d:cd:%t", options.Class, options.CheckingDisabled)
	}
	if s.cache != nil && cacheableType {
		// An entry resolved under different routing (a service binding was
		// added or expired) is a miss, so its addresses reach the current sets.
		if hit, found := s.cache.GetForRouteSnapshot(cacheKey, route.signature); found {
			s.queryMu.Unlock()
			entry := hit.Copy()
			result := s.metadataFor(domain, queryType, route)
			result.CacheHit = true
			result.Records = entry.Answers
			result.Authority = entry.Authority
			result.Additional = entry.Additional
			result.UsedUpstream = entry.Upstream
			result.Rcode = entry.Rcode
			result.TTL = entry.TTL
			for _, rr := range result.Records {
				switch record := rr.(type) {
				case *dns.A:
					result.Answers = append(result.Answers, record.A.String())
				case *dns.AAAA:
					result.Answers = append(result.Answers, record.AAAA.String())
				}
			}
			if membership {
				s.populateNFTMembership(result)
			}
			return result, nil
		}
	}
	flight := s.flights[cacheKey]
	if flight != nil && flight.route != route.signature {
		flight.cancel()
		delete(s.flights, cacheKey)
		if flight.preload {
			s.preloading--
			s.wakePreloader()
		}
		flight = nil
	}
	waited := flight != nil && flight.preload
	if flight == nil {
		var previous *cache.CacheEntry
		var epoch uint64
		if s.cache != nil && cacheableType {
			previous, epoch = s.cache.Snapshot(cacheKey)
			s.cache.Suspend(cacheKey)
		}
		flight = s.startQueryLockedWithOptions(cacheKey, domain, queryType, client, own, route.signature, previous, epoch, false, requestOPT, options)
	}
	s.queryMu.Unlock()
	select {
	case <-flight.done:
		if flight.result == nil {
			if waited {
				result := s.metadataFor(domain, queryType, s.routeForRule(domain, own))
				result.PrefetchWait = true
				result.Rcode = dns.RcodeServerFailure
				result.Error = failureReason(flight.err)
				return result, flight.err
			}
			return nil, flight.err
		}
		result := cloneQueryResult(flight.result)
		result.PrefetchWait = waited
		return result, flight.err
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *Server) preloadLoop() {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	for {
		next, scheduled := s.preloadCacheEntries()
		var timerC <-chan time.Time
		if scheduled {
			timer.Reset(max(time.Until(next), 0))
			timerC = timer.C
		}
		select {
		case <-timerC:
		case <-s.preloadWake:
		case <-s.stopChan:
			return
		}
		timer.Stop()
	}
}

func (s *Server) wakePreloader() {
	if !s.cfg.CachePrefetch {
		return
	}
	select {
	case s.preloadWake <- struct{}{}:
	default:
	}
}

func (s *Server) preloadCacheEntries() (time.Time, bool) {
	s.queryMu.Lock()
	defer s.queryMu.Unlock()
	limit := preloadConcurrency(s.cfg.CacheSize)
	if s.cache == nil || s.ctx.Err() != nil || s.preloading >= limit {
		return time.Time{}, false
	}
	entries, epoch, next, scheduled := s.cache.TakePreloadsWithNext(limit - s.preloading)
	for _, entry := range entries {
		key := entry.CacheKey
		if key == "" {
			key = cacheKeyFor(entry.Query, entry.QueryType)
		}
		own := s.findMatchingRule(entry.Query)
		route := s.routeForRule(entry.Query, own)
		if route.rule != nil && isLocalAnswerAction(route.rule.Action) {
			s.cache.Remove(key)
			if s.started {
				s.publishCacheSize()
			}
			continue
		}
		if s.flights[key] == nil {
			class := entry.QueryClass
			if class == 0 {
				class = dns.ClassINET
			}
			s.startQueryLockedWithOptions(key, entry.Query, entry.QueryType, "", own, route.signature, entry, epoch, true, entry.RequestOPT, resolver.QueryOptions{Class: class, CheckingDisabled: entry.CheckingDisabled})
		}
	}
	if s.preloading >= limit {
		return time.Time{}, false
	}
	return next, scheduled
}

func (s *Server) queryMetadata(domain string, queryType uint16) *QueryResult {
	return s.metadataFor(domain, queryType, s.routeFor(domain))
}

func (s *Server) metadataFor(domain string, queryType uint16, route queryRoute) *QueryResult {
	result := &QueryResult{
		Domain:     domain,
		QueryType:  dns.Type(queryType).String(),
		Action:     "ipv4+ipv6",
		IPv4InSets: make(map[string]bool),
		IPv6InSets: make(map[string]bool),
		route:      route.signature,
	}
	if rule := route.rule; rule != nil {
		result.MatchedRule = rule.ID
		result.Action = rule.Action
		result.IPv4NFTSets = route.ipv4Sets
		result.IPv6NFTSets = route.ipv6Sets
	}
	return result
}

// handleQuery handles incoming DNS queries
func (s *Server) handleQuery(w dns.ResponseWriter, r *dns.Msg) {
	m := new(dns.Msg)
	m.SetReply(r)
	requestOPT := r.IsEdns0()
	s.upstreamMu.RLock()
	m.RecursionAvailable = len(s.cfg.UpstreamDNS) > 0
	s.upstreamMu.RUnlock()
	m.Compress = false

	client := clientAddr(w.RemoteAddr())
	ecs := ""
	if s.logQuery {
		ecs = clientSubnet(r)
	}
	for _, q := range r.Question {
		if requestOPT != nil && requestOPT.Version() != 0 {
			m.Rcode = dns.RcodeBadVers
			break
		}
		domain := q.Name
		queryType := q.Qtype
		if q.Qclass == 0 || q.Qclass == dns.ClassNONE || q.Qclass == dns.ClassANY {
			m.Rcode = dns.RcodeNotImplemented
			break
		}

		var result *QueryResult
		var err error
		options := resolver.QueryOptions{Class: q.Qclass, CheckingDisabled: r.CheckingDisabled}
		if r.RecursionDesired {
			result, err = s.queryFromWithOptions(domain, queryType, client, false, requestOPT, options)
		} else {
			result, err = s.queryNonRecursiveWithOptions(domain, queryType, client, requestOPT, options)
		}
		if s.logQuery {
			logResult := result
			if err != nil && logResult == nil {
				logResult = s.queryMetadata(domain, queryType)
				logResult.Rcode = dns.RcodeServerFailure
			}
			logging.Infof("%s", FormatQueryLog("SRV", logResult, client, ecs))
		}
		if err != nil {
			m.SetRcode(r, dns.RcodeServerFailure)
			continue
		}
		answers, authority, additional := result.Records, result.Authority, result.Additional
		if requestOPT == nil || !requestOPT.Do() {
			answers = filterDNSSECRecords(answers, q.Qtype, true)
			authority = filterDNSSECRecords(authority, q.Qtype, false)
			additional = filterDNSSECRecords(additional, q.Qtype, false)
		}
		m.Answer = append(m.Answer, answers...)
		m.Ns = append(m.Ns, authority...)
		m.Extra = append(m.Extra, additional...)
		m.Rcode = result.Rcode
	}

	responseEDNS := responseOPT(requestOPT, m.Extra)
	extra := m.Extra[:0]
	for _, rr := range m.Extra {
		if _, isOPT := rr.(*dns.OPT); !isOPT {
			extra = append(extra, rr)
		}
	}
	m.Extra = extra
	if requestOPT != nil {
		m.Extra = append(extra, responseEDNS)
	} else if m.Rcode > 15 {
		m.Rcode = dns.RcodeServerFailure
	}
	if strings.HasPrefix(w.RemoteAddr().Network(), "udp") {
		limit := int(responseUDPSize(requestOPT))
		m.Truncate(limit)
		if m.Len() > limit && responseEDNS != nil && len(responseEDNS.Option) > 0 {
			responseEDNS.Option = nil
			m.Truncated = true
			m.Truncate(limit)
		}
	}
	if err := w.WriteMsg(m); err != nil {
		logging.Warnf("failed to write DNS response: %v", err)
	}
}

func responseOPT(requestOPT *dns.OPT, records []dns.RR) *dns.OPT {
	if requestOPT == nil {
		return nil
	}
	response := &dns.OPT{Hdr: dns.RR_Header{Name: ".", Rrtype: dns.TypeOPT, Class: resolver.EDNSUDPSize}}
	response.SetDo(requestOPT.Do())
	for _, rr := range records {
		if upstreamOPT, ok := rr.(*dns.OPT); ok {
			copied := dns.Copy(upstreamOPT).(*dns.OPT)
			for _, option := range copied.Option {
				code := option.Option()
				if code != dns.EDNS0COOKIE && code != dns.EDNS0SUBNET &&
					(code < dns.EDNS0LOCALSTART || code > dns.EDNS0LOCALEND) {
					response.Option = append(response.Option, option)
				}
			}
			break
		}
	}
	return response
}

func responseUDPSize(requestOPT *dns.OPT) uint16 {
	if requestOPT == nil || requestOPT.UDPSize() < 512 {
		return 512
	}
	return min(requestOPT.UDPSize(), resolver.EDNSUDPSize)
}

func filterDNSSECRecords(records []dns.RR, queryType uint16, answer bool) []dns.RR {
	filtered := records[:0]
	for _, rr := range records {
		rrtype := rr.Header().Rrtype
		switch rrtype {
		case dns.TypeRRSIG, dns.TypeNSEC, dns.TypeNSEC3, dns.TypeDNSKEY, dns.TypeDS:
			if !answer || (queryType != rrtype && queryType != dns.TypeANY) {
				continue
			}
		}
		filtered = append(filtered, rr)
	}
	return filtered
}

func (s *Server) queryNonRecursive(domain string, queryType uint16, client string) (*QueryResult, error) {
	return s.queryNonRecursiveWithEDNS(domain, queryType, client, nil)
}

func (s *Server) queryNonRecursiveWithEDNS(domain string, queryType uint16, client string, requestOPT *dns.OPT) (*QueryResult, error) {
	return s.queryNonRecursiveWithOptions(domain, queryType, client, requestOPT, resolver.QueryOptions{Class: dns.ClassINET})
}

func (s *Server) queryNonRecursiveWithOptions(domain string, queryType uint16, client string, requestOPT *dns.OPT, options resolver.QueryOptions) (*QueryResult, error) {
	domain = strings.ToLower(dns.Fqdn(domain))
	for attempts := 0; attempts < 3; attempts++ {
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
		route := s.routeFor(domain)
		if route.rule != nil && isLocalAnswerAction(route.rule.Action) {
			return s.resolveQueryForRoute(resolver.WithQueryOptions(s.ctx, options), domain, queryType, client, "", route)
		}
		if options.Class == dns.ClassINET {
			if result, found := s.queryLocal(domain, queryType, route); found {
				return result, nil
			}
		}
		var names []string
		var ecs *netip.Prefix
		if route.rule != nil {
			names, ecs = route.rule.Upstreams, route.rule.ECS
		} else {
			names = s.upstreamNamesSnapshot()
		}
		if len(names) == 0 {
			return nil, errNoUpstream
		}
		response, upstream, err := s.resolveNonRecursiveSharedWithOptions(domain, queryType, route.signature, names, ecs, requestOPT, options)
		if err != nil {
			s.logResolveFailure(domain, dns.Type(queryType).String(), failureRule(s.metadataFor(domain, queryType, route)), client, err)
			return nil, err
		}
		s.queryMu.Lock()
		if s.routeFor(domain).signature != route.signature {
			s.queryMu.Unlock()
			continue
		}
		s.queryMu.Unlock()
		result := s.metadataFor(domain, queryType, route)
		result.UsedUpstream = upstream
		terminal, positive := resolver.PositiveTerminal(response)
		if options.Class != dns.ClassINET {
			result.Rcode = response.Rcode
			result.Records = copyRecords(response.Answer)
			result.Authority = copyRecords(response.Ns)
			result.Additional = copyRecords(response.Extra)
			return result, nil
		}
		s.processResponseWithNFT(result, queryType, response, func(rr dns.RR) bool {
			return positive && strings.EqualFold(rr.Header().Name, terminal) && rr.Header().Class == dns.ClassINET
		})
		// The shared upstream response must remain immutable for other waiters.
		result.Authority = copyRecords(response.Ns)
		for _, rr := range response.Extra {
			if _, isOPT := rr.(*dns.OPT); !isOPT || requestOPT != nil {
				result.Additional = append(result.Additional, dns.Copy(rr))
			}
		}
		return result, nil
	}
	return nil, errRouteChanged
}

// FormatQueryLog renders one query log line with optional client and ECS fields.
func FormatQueryLog(kind string, result *QueryResult, client, ecs string) string {
	path := result.Path()
	rcode := result.Rcode
	if result.Error != "" {
		rcode = dns.RcodeServerFailure
	}
	rcodeText, ok := dns.RcodeToString[rcode]
	if !ok {
		rcodeText = fmt.Sprintf("RCODE%d", rcode)
	}
	line := fmt.Sprintf("QUERY [%s] %s %-4s → %s → %s → %s",
		kind,
		result.Domain,
		result.QueryType,
		logValue(result.MatchedRule),
		path,
		rcodeText,
	)
	if client != "" {
		line += " @" + client
	}
	if ecs != "" {
		line += " #" + ecs
	}
	return line
}

func logValue(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

func clientSubnet(message *dns.Msg) string {
	edns := message.IsEdns0()
	if edns == nil {
		return ""
	}

	for _, option := range edns.Option {
		subnet, ok := option.(*dns.EDNS0_SUBNET)
		if !ok {
			continue
		}

		var address netip.Addr
		switch subnet.Family {
		case 1:
			if subnet.SourceNetmask > 32 || subnet.Address.To4() == nil {
				continue
			}
			address, _ = netip.AddrFromSlice(subnet.Address.To4())
		case 2:
			if subnet.SourceNetmask > 128 || subnet.Address.To4() != nil {
				continue
			}
			address, _ = netip.AddrFromSlice(subnet.Address.To16())
		default:
			continue
		}
		if !address.IsValid() {
			continue
		}

		return netip.PrefixFrom(address, int(subnet.SourceNetmask)).Masked().String()
	}
	return ""
}

// failureRule names the rule a failed query was handled by.
func failureRule(result *QueryResult) string {
	if result.MatchedRule == "" {
		return "default upstreams"
	}
	return result.MatchedRule
}

// clientAddr returns the host part of a client's network address.
func clientAddr(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	return host
}

// ruleContext renders the "(rule: ..., client: ...)" detail of failure logs.
func ruleContext(rule, client string) string {
	if client == "" {
		return "rule: " + rule
	}
	return "rule: " + rule + ", client: " + client
}

// formatSuppressed renders the suppressed-warning tail, listing the clients of
// the dropped warnings when known.
func formatSuppressed(summary warnSummary, interval time.Duration) string {
	text := fmt.Sprintf("suppressed %d similar in last %s", summary.Suppressed, interval)
	if len(summary.Clients) == 0 {
		return text
	}
	count := fmt.Sprintf("%d", len(summary.Clients))
	if summary.MoreClients {
		count += "+"
	}
	return fmt.Sprintf("%s from %s clients: %s", text, count, strings.Join(summary.Clients, ", "))
}

// logResolveFailure keeps "network not ready" failures at debug level and
// rate-limits the remaining warnings per rule.
func (s *Server) logResolveFailure(domain, queryType, rule, client string, err error) {
	detail := ruleContext(rule, client)
	if errors.Is(err, resolver.ErrNetworkNotReady) {
		logging.Debugf("DNS resolution failed for %s %s (%s), network not ready: %v", domain, queryType, detail, err)
		return
	}
	ok, summary := s.warnLimit.allow(rule, client)
	if !ok {
		logging.Debugf("DNS resolution failed for %s %s (%s): %v", domain, queryType, detail, err)
		return
	}
	if summary.Suppressed > 0 {
		logging.Warnf("DNS resolution failed for %s %s (%s): %v (%s)", domain, queryType, detail, err, formatSuppressed(summary, s.warnLimit.interval))
		return
	}
	logging.Warnf("DNS resolution failed for %s %s (%s): %v", domain, queryType, detail, err)
}

// resolveQuery resolves a single query and returns the result
func (s *Server) resolveQuery(domain string, queryType uint16) *QueryResult {
	return s.resolveQueryFrom(domain, queryType, "")
}

// resolveQueryFrom is resolveQuery with the requesting client's address, used
// for failure logs.
func (s *Server) resolveQueryFrom(domain string, queryType uint16, client string) *QueryResult {
	result, _ := s.resolveQueryDetail(domain, queryType, client)
	return result
}

// resolveQueryDetail also returns the failure cause when the result is nil.
func (s *Server) resolveQueryDetail(domain string, queryType uint16, client string) (*QueryResult, error) {
	return s.resolveQueryDetailContext(s.ctx, domain, queryType, client)
}

func (s *Server) resolveQueryDetailContext(ctx context.Context, domain string, queryType uint16, client string) (*QueryResult, error) {
	return s.resolveQueryForRoute(ctx, domain, queryType, client, "", s.routeFor(domain))
}

func (s *Server) resolveQueryForRoute(ctx context.Context, domain string, queryType uint16, client, preferred string, route queryRoute) (*QueryResult, error) {
	return s.resolveQueryForRouteGuarded(ctx, domain, queryType, client, preferred, route, nil)
}

func (s *Server) resolveQueryForRouteGuarded(ctx context.Context, domain string, queryType uint16, client, preferred string, route queryRoute, valid func() bool) (*QueryResult, error) {
	return s.resolveQueryForRouteGuardedEDNS(ctx, domain, queryType, client, preferred, route, valid, nil)
}

func (s *Server) resolveQueryForRouteWithEDNS(ctx context.Context, domain string, queryType uint16, client, preferred string, route queryRoute, requestOPT *dns.OPT) (*QueryResult, error) {
	return s.resolveQueryForRouteGuardedEDNS(ctx, domain, queryType, client, preferred, route, nil, requestOPT)
}

func (s *Server) resolveQueryForRouteGuardedEDNS(ctx context.Context, domain string, queryType uint16, client, preferred string, route queryRoute, valid func() bool, requestOPT *dns.OPT) (*QueryResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := s.metadataFor(domain, queryType, route)
	result.Rcode = dns.RcodeSuccess
	options := resolver.OptionsFromContext(ctx)

	matchedRule := route.rule
	if matchedRule != nil {
		switch normalizeAction(result.Action) {
		case "nxdomain":
			result.Rcode = dns.RcodeNameError
			result.TTL = localAnswerTTL
			return result, nil
		case "zeroip":
			result.TTL = localAnswerTTL
			if options.Class != dns.ClassINET {
				return result, nil
			}
			switch queryType {
			case dns.TypeA, dns.TypeANY:
				rr := &dns.A{Hdr: dns.RR_Header{Name: domain, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: localAnswerTTL}, A: net.IPv4zero.To4()}
				result.Records = append(result.Records, rr)
				result.Answers = append(result.Answers, "0.0.0.0")
			}
			switch queryType {
			case dns.TypeAAAA, dns.TypeANY:
				rr := &dns.AAAA{Hdr: dns.RR_Header{Name: domain, Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: localAnswerTTL}, AAAA: net.IPv6zero}
				result.Records = append(result.Records, rr)
				result.Answers = append(result.Answers, "::")
			}
			return result, nil
		}
	}
	if options.Class == dns.ClassINET {
		if local, found := s.queryLocal(domain, queryType, route); found {
			return local, nil
		}
	}

	var resp *dns.Msg
	var err error

	var upstreamNames []string
	var ecs *netip.Prefix
	if matchedRule == nil {
		// Use default upstreams
		upstreamNames = s.upstreamNamesSnapshot()
		if len(upstreamNames) == 0 {
			return nil, errNoUpstream
		}
	} else {
		upstreamNames = matchedRule.Upstreams
		ecs = matchedRule.ECS
	}
	if requestOPT == nil {
		resp, result.UsedUpstream, err = s.resolver.ResolveStrategy(ctx, domain, queryType, upstreamNames, s.cfg.QueryStrategy, preferred, ecs)
	} else {
		resp, result.UsedUpstream, err = s.resolver.ResolveStrategyWithEDNS(ctx, domain, queryType, upstreamNames, s.cfg.QueryStrategy, preferred, ecs, requestOPT)
	}

	if err != nil || resp == nil {
		rule := failureRule(result)
		s.logResolveFailure(domain, result.QueryType, rule, client, err)
		if err == nil {
			err = errors.New("no response")
		}
		return nil, err
	}

	if options.Class == dns.ClassINET && (resp.Rcode == dns.RcodeSuccess || resp.Rcode == dns.RcodeNameError) {
		s.queryMu.Lock()
		if err := ctx.Err(); err != nil {
			s.queryMu.Unlock()
			return nil, err
		}
		if valid != nil && !valid() {
			s.queryMu.Unlock()
			return nil, errRouteChanged
		}
		if s.routeFor(domain).signature != route.signature {
			s.queryMu.Unlock()
			return nil, errRouteChanged
		}
		bindingResult := &QueryResult{Domain: domain, Rcode: resp.Rcode, Records: resp.Answer}
		err = s.updateBindings(bindingResult, queryType, route)
		s.queryMu.Unlock()
		if err != nil {
			logging.Warnf("dynamic binding failed for %s %s: %v", domain, dns.Type(queryType), err)
			return nil, err
		}
	}
	if options.Class != dns.ClassINET {
		result.Rcode = resp.Rcode
		result.Records = copyRecords(resp.Answer)
		result.Authority = copyRecords(resp.Ns)
		result.Additional = copyRecords(resp.Extra)
		result.TTL = resolver.GetMinTTL(resp)
		return result, nil
	}
	s.processResponse(result, queryType, resp)
	for _, rr := range resp.Extra {
		result.Additional = append(result.Additional, dns.Copy(rr))
	}
	return result, nil
}

func (s *Server) processResponse(result *QueryResult, queryType uint16, resp *dns.Msg) {
	s.processResponseWithNFT(result, queryType, resp, func(dns.RR) bool { return true })
}

func (s *Server) processResponseWithNFT(result *QueryResult, queryType uint16, resp *dns.Msg, nftEligible func(dns.RR) bool) {
	result.Rcode = resp.Rcode
	action := normalizeAction(result.Action)
	allowIPv4 := action == "ipv4+ipv6" || action == "ipv4only"
	allowIPv6 := action == "ipv4+ipv6" || action == "ipv6only"
	type rrsetKey struct {
		name  string
		class uint16
		typ   uint16
	}
	changed := make(map[rrsetKey]bool)
	var ipv4s, ipv6s []string
	for _, rr := range resp.Answer {
		key := rrsetKey{strings.ToLower(rr.Header().Name), rr.Header().Class, rr.Header().Rrtype}
		switch record := rr.(type) {
		case *dns.A:
			if allowIPv4 && (queryType == dns.TypeA || queryType == dns.TypeANY) {
				result.Records = append(result.Records, dns.Copy(rr))
				address := record.A.String()
				if len(result.IPv4NFTSets) > 0 && nftEligible(rr) {
					ipv4s = append(ipv4s, address)
				}
				result.Answers = append(result.Answers, address)
			} else {
				changed[key] = true
			}
		case *dns.AAAA:
			if allowIPv6 && (queryType == dns.TypeAAAA || queryType == dns.TypeANY) {
				result.Records = append(result.Records, dns.Copy(rr))
				address := record.AAAA.String()
				if len(result.IPv6NFTSets) > 0 && nftEligible(rr) {
					ipv6s = append(ipv6s, address)
				}
				result.Answers = append(result.Answers, address)
			} else {
				changed[key] = true
			}
		case *dns.HTTPS, *dns.SVCB:
			filtered, hint4, hint6 := filterServiceHints(rr, allowIPv4, allowIPv6)
			if filtered.String() != rr.String() {
				changed[key] = true
			}
			result.Records = append(result.Records, filtered)
			if nftEligible(rr) {
				ipv4s = append(ipv4s, hint4...)
				ipv6s = append(ipv6s, hint6...)
			}
		default:
			result.Records = append(result.Records, dns.Copy(rr))
		}
	}
	if len(changed) > 0 {
		filtered := result.Records[:0]
		for _, rr := range result.Records {
			if sig, ok := rr.(*dns.RRSIG); ok && changed[rrsetKey{strings.ToLower(sig.Hdr.Name), sig.Hdr.Class, sig.TypeCovered}] {
				continue
			}
			filtered = append(filtered, rr)
		}
		result.Records = filtered
	}
	result.Authority = append(result.Authority, resp.Ns...)
	result.TTL = resolver.GetMinTTL(resp)

	// Error RCODE responses are returned verbatim but their addresses are not trusted.
	if resp.Rcode != dns.RcodeSuccess {
		ipv4s, ipv6s = nil, nil
	}
	if len(result.IPv4NFTSets) > 0 && len(ipv4s) > 0 {
		for _, setName := range result.IPv4NFTSets {
			if err := s.nftMgr.AddIPsToSet(ipv4s, setName); err != nil {
				logging.Warnf("failed to add resolved IPv4 addresses to nftset %s: %v", setName, err)
				continue
			}
			result.IPv4InSets[setName] = true
		}
	}

	if len(result.IPv6NFTSets) > 0 && len(ipv6s) > 0 {
		for _, setName := range result.IPv6NFTSets {
			if err := s.nftMgr.AddIPsToSet(ipv6s, setName); err != nil {
				logging.Warnf("failed to add resolved IPv6 addresses to nftset %s: %v", setName, err)
				continue
			}
			result.IPv6InSets[setName] = true
		}
	}

}

var errNoUpstream = errors.New("no upstream configured")
var errRouteChanged = errors.New("DNS route changed during resolution")

// failureReason maps a resolution error to a short, normalized reason.
func failureReason(err error) string {
	if err == nil {
		return "Unknown error"
	}
	msg := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, errNoUpstream):
		return "No upstream configured"
	case errors.Is(err, resolver.ErrNetworkNotReady):
		return "Network not ready"
	case errors.Is(err, resolver.ErrUpstreamNotFound), strings.Contains(msg, "not found"):
		return "Upstream not found"
	case strings.Contains(msg, "no such host"), strings.Contains(msg, "server misbehaving"):
		return "Upstream host unresolvable"
	case strings.Contains(msg, "connection refused"):
		return "Upstream connection refused"
	case strings.Contains(msg, "tls:"), strings.Contains(msg, "x509"):
		return "Upstream TLS error"
	case strings.Contains(msg, "http "):
		return "Upstream HTTP error"
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline exceeded"):
		return "Upstream timeout"
	case strings.Contains(msg, "unreachable"):
		return "Network unreachable"
	case strings.Contains(msg, "dns response"):
		return "Upstream returned an invalid response"
	}
	return "All upstreams failed"
}

func (s *Server) populateNFTMembership(result *QueryResult) {
	var ipv4s, ipv6s []string
	for _, rr := range result.Records {
		switch record := rr.(type) {
		case *dns.A:
			ipv4s = append(ipv4s, record.A.String())
		case *dns.AAAA:
			ipv6s = append(ipv6s, record.AAAA.String())
		case *dns.HTTPS, *dns.SVCB:
			_, hint4, hint6 := filterServiceHints(rr, true, true)
			ipv4s = append(ipv4s, hint4...)
			ipv6s = append(ipv6s, hint6...)
		}
	}
	for _, setName := range result.IPv4NFTSets {
		result.IPv4InSets[setName] = s.allIPsInSet(setName, ipv4s)
	}
	for _, setName := range result.IPv6NFTSets {
		result.IPv6InSets[setName] = s.allIPsInSet(setName, ipv6s)
	}
}

func (s *Server) allIPsInSet(setName string, addresses []string) bool {
	if len(addresses) == 0 {
		return false
	}
	contents, err := s.nftMgr.GetSetContents(setName)
	if err != nil {
		logging.Warnf("failed to read nftset %s: %v", setName, err)
		return false
	}
	set := make(map[string]struct{}, len(contents))
	for _, address := range contents {
		set[address] = struct{}{}
	}
	for _, address := range addresses {
		if _, found := set[address]; !found {
			return false
		}
	}
	return true
}

// findMatchingRule finds the first matching rule for a domain
func (s *Server) findMatchingRule(domain string) *config.Rule {
	domain = strings.TrimSuffix(strings.ToLower(strings.TrimSuffix(domain, ".")), ".")
	var fallback *config.Rule
	for _, rule := range s.cfg.Rules {
		if rule.IgnoreDomainMatch {
			matched := rule
			fallback = &matched
			continue
		}
		if s.matcher.MatchNormalizedListsOR(domain, rule.DomainLists) {
			matched := rule
			return &matched
		}
	}

	return fallback
}

// localAnswerTTL is the TTL of answers a rule produces without querying upstreams.
const localAnswerTTL = 60

// isLocalAnswerAction reports whether a rule answers without upstreams or nftsets.
func isLocalAnswerAction(action string) bool {
	switch normalizeAction(action) {
	case "nxdomain", "zeroip":
		return true
	}
	return false
}

func normalizeAction(action string) string {
	switch action {
	case "ipv4-only", "ipv4_only", "ipv4only":
		return "ipv4only"
	case "ipv6-only", "ipv6_only", "ipv6only":
		return "ipv6only"
	case "nxdomain", "zeroip":
		return action
	case "", "ipv4+ipv6":
		return "ipv4+ipv6"
	default:
		return action
	}
}

// ClearCache clears the DNS cache
func (s *Server) ClearCache() {
	s.queryMu.Lock()
	defer s.queryMu.Unlock()
	for _, flight := range s.flights {
		flight.cancel()
	}
	s.flights = nil
	s.preloading = 0
	if s.cache != nil {
		s.cache.Clear()
		s.wakePreloader()
		if s.started {
			s.publishCacheSize()
		}
	}
	s.resolver.ClearSelection()
}

// ClearNFTSets clears all nftsets referenced by rules
func (s *Server) ClearNFTSets() error {
	nftsetMap := make(map[string]bool)

	// Collect all nftsets from rules
	for _, rule := range s.cfg.Rules {
		for _, setName := range rule.IPv4NFTSets {
			nftsetMap[setName] = true
		}
		for _, setName := range rule.IPv6NFTSets {
			nftsetMap[setName] = true
		}
	}

	// Flush each nftset
	for setName := range nftsetMap {
		if err := s.nftMgr.FlushSet(setName); err != nil {
			return fmt.Errorf("failed to flush nftset %s: %w", setName, err)
		}
	}

	return nil
}

// GetCacheSize returns the current cache size
func (s *Server) GetCacheSize() int {
	if s.cache != nil {
		return s.cache.Size()
	}
	return 0
}

func cacheKeyFor(domain string, queryType uint16) string {
	return domain + ":" + strconv.FormatUint(uint64(queryType), 10)
}

func cacheKeyForEDNS(domain string, queryType uint16, fingerprint string) string {
	return cacheKeyFor(domain, queryType) + ":edns:" + fingerprint
}

func (s *Server) publishCacheSize() {
	s.publishCacheSizeAt(cacheStatusPath)
}

func (s *Server) publishCacheSizeAt(path string) {
	size := s.GetCacheSize()
	if s.cacheStatusInfo != nil && size == s.cacheStatusSize {
		info, err := os.Stat(path)
		if err == nil && sameLocalFile(info, s.cacheStatusInfo) {
			return
		}
	}
	s.cacheStatusInfo = nil
	if err := os.WriteFile(path, fmt.Appendf(nil, "%d\n", size), 0644); err != nil {
		logging.Warnf("failed to publish cache size: %v", err)
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		logging.Warnf("failed to stat cache size file: %v", err)
		return
	}
	s.cacheStatusInfo, s.cacheStatusSize = info, size
}

func (s *Server) upstreamsSnapshot() []config.UpstreamDNS {
	s.upstreamMu.RLock()
	defer s.upstreamMu.RUnlock()
	return append([]config.UpstreamDNS(nil), s.cfg.UpstreamDNS...)
}

func (s *Server) upstreamNamesSnapshot() []string {
	s.upstreamMu.RLock()
	defer s.upstreamMu.RUnlock()
	if len(s.cfg.UpstreamDNS) == 0 {
		return nil
	}
	names := make([]string, len(s.cfg.UpstreamDNS))
	for i := range s.cfg.UpstreamDNS {
		names[i] = s.cfg.UpstreamDNS[i].Name
	}
	return names
}

func (s *Server) watchLocalResolversLoop(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			s.refreshLocalResolvers()
		case <-s.stopChan:
			return
		}
	}
}

// refreshLocalResolvers re-reads the local resolver file so upstreams that
// appear later (for example after WAN comes up) or change are picked up
// without a service restart.
func (s *Server) refreshLocalResolvers() {
	current := s.upstreamsSnapshot()
	var configured, oldLocal []config.UpstreamDNS
	for _, upstream := range current {
		if strings.HasPrefix(upstream.Name, config.LocalResolverPrefix) {
			oldLocal = append(oldLocal, upstream)
		} else {
			configured = append(configured, upstream)
		}
	}

	newLocal, err := config.ParseLocalResolvers(s.cfg.LocalResolvFile, configured)
	if err != nil {
		logging.Warnf("failed to refresh local resolvers: %v", err)
		return
	}
	if sameUpstreams(oldLocal, newLocal) {
		return
	}

	pointers := make([]*config.UpstreamDNS, len(newLocal))
	for i := range newLocal {
		pointers[i] = &newLocal[i]
	}
	s.upstreamMu.Lock()
	s.cfg.UpstreamDNS = append(append([]config.UpstreamDNS(nil), newLocal...), configured...)
	s.upstreamMu.Unlock()
	s.resolver.ReplaceUpstreamsWithPrefix(config.LocalResolverPrefix, pointers)

	names := make([]string, len(newLocal))
	for i, upstream := range newLocal {
		names[i] = fmt.Sprintf("%s=%s", upstream.Name, upstream.Address)
	}
	logging.Infof("Local resolver upstreams updated (%d): %s", len(newLocal), strings.Join(names, ", "))
	s.requestUpstreamNFTRefresh()
}

func sameUpstreams(a, b []config.UpstreamDNS) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].Address != b[i].Address {
			return false
		}
	}
	return true
}
