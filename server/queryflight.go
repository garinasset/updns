package server

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"time"

	"github.com/garinasset/updns/cache"
	"github.com/garinasset/updns/config"
	"github.com/garinasset/updns/resolver"
	"github.com/miekg/dns"
)

type queryFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	preload bool
	route   string
	result  *QueryResult
	err     error
}

type nonrecursiveKey struct {
	domain    string
	queryType uint16
	route     string
	upstreams string
	revision  uint64
	strategy  config.QueryStrategy
	ecs       netip.Prefix
	hasECS    bool
	edns      string
}

type nonrecursiveFlight struct {
	done     chan struct{}
	response *dns.Msg
	upstream string
	err      error
}

func (s *Server) resolveNonRecursiveSharedWithEDNS(domain string, queryType uint16, route string, names []string, ecs *netip.Prefix, requestOPT *dns.OPT) (*dns.Msg, string, error) {
	key := nonrecursiveKey{
		domain: domain, queryType: queryType, route: route, upstreams: resolver.UpstreamGroupKey(names),
		revision: s.resolver.UpstreamRevision(), strategy: s.cfg.QueryStrategy,
	}
	if ecs != nil {
		key.ecs, key.hasECS = *ecs, true
	}
	if requestOPT != nil {
		fingerprint, err := resolver.EDNSFingerprint(requestOPT, ecs)
		if err != nil {
			return nil, "", err
		}
		key.edns = fingerprint
	}
	s.queryMu.Lock()
	if err := s.ctx.Err(); err != nil {
		s.queryMu.Unlock()
		return nil, "", err
	}
	if s.nonrecursiveFlights == nil {
		s.nonrecursiveFlights = make(map[nonrecursiveKey]*nonrecursiveFlight)
	}
	flight := s.nonrecursiveFlights[key]
	leader := flight == nil
	if flight == nil {
		flight = &nonrecursiveFlight{done: make(chan struct{})}
		s.nonrecursiveFlights[key] = flight
		s.queryWG.Add(1)
	}
	s.queryMu.Unlock()
	if leader {
		defer s.queryWG.Done()
		var response *dns.Msg
		var upstream string
		var err error
		if requestOPT == nil {
			response, upstream, err = s.resolver.ResolveNonRecursive(s.ctx, domain, queryType, names, key.strategy, ecs)
		} else {
			response, upstream, err = s.resolver.ResolveNonRecursiveWithEDNS(s.ctx, domain, queryType, names, key.strategy, ecs, requestOPT)
		}
		s.queryMu.Lock()
		flight.response, flight.upstream, flight.err = response, upstream, err
		delete(s.nonrecursiveFlights, key)
		close(flight.done)
		s.queryMu.Unlock()
	}
	select {
	case <-flight.done:
		return flight.response, flight.upstream, flight.err
	case <-s.ctx.Done():
		return nil, "", s.ctx.Err()
	}
}

// queryMu protects registration and commit; network I/O never holds it.
func (s *Server) startQueryLocked(key, domain string, queryType uint16, client string, own *config.Rule, route string, previous *cache.CacheEntry, epoch uint64, preload bool, requestOPT *dns.OPT) *queryFlight {
	ctx, cancel := context.WithCancel(s.ctx)
	requestOPT = cloneOPT(requestOPT)
	flight := &queryFlight{done: make(chan struct{}), cancel: cancel, preload: preload, route: route}
	if s.flights == nil {
		s.flights = make(map[string]*queryFlight)
	}
	s.flights[key] = flight
	if preload {
		s.preloading++
	}
	s.queryWG.Add(1)
	go func() {
		defer s.queryWG.Done()
		defer cancel()
		preferred := ""
		if previous != nil && previous.Route == route {
			preferred = previous.Upstream
		}
		current := s.routeForRule(domain, own)
		if current.signature != route {
			preferred = ""
		}
		valid := func() bool {
			_, cacheable := s.cacheTypes[queryType]
			return s.flights[key] == flight &&
				(s.cache == nil || !cacheable || s.cache.IsCurrent(key, previous, epoch))
		}
		result, err := s.resolveQueryForRouteGuardedEDNS(ctx, domain, queryType, client, preferred, current, valid, requestOPT)
		s.queryMu.Lock()
		defer s.queryMu.Unlock()
		if s.flights[key] != flight && s.ctx.Err() == nil {
			result, err = nil, errRouteChanged
		} else if ctx.Err() != nil {
			result, err = nil, ctx.Err()
		} else if result != nil && (s.routeFor(domain).signature != result.route || !valid()) {
			result, err = nil, errRouteChanged
		}
		if result == nil && err == nil {
			err = errors.New("DNS resolution returned no result")
		}
		if s.flights[key] == flight {
			wakePreloader := false
			_, cacheableType := s.cacheTypes[queryType]
			if s.cache != nil && cacheableType {
				var replacement *cache.CacheEntry
				if err == nil && result != nil && result.TTL > 0 && !result.LocalAnswer && !isLocalAnswerAction(result.Action) && !hasEDNSResponseOptions(result.Additional) {
					now := time.Now()
					replacement = &cache.CacheEntry{
						Query: domain, QueryType: queryType, Answers: result.Records, Authority: result.Authority,
						Additional: result.Additional, RequestOPT: requestOPT,
						Upstream: result.UsedUpstream, Rcode: result.Rcode, TTL: result.TTL, Route: result.route,
						CreatedAt: now, ExpireTime: now.Add(time.Duration(result.TTL) * time.Second),
					}
				}
				committed, earlier := s.cache.CommitWithSchedule(key, previous, epoch, replacement)
				wakePreloader = earlier
				if committed && s.started && (replacement != nil || previous != nil) {
					s.publishCacheSize()
				}
			}
			delete(s.flights, key)
			if preload {
				wakePreloader = wakePreloader || s.preloading >= preloadConcurrency(s.cfg.CacheSize)
				s.preloading--
			}
			// A full scheduler is woken when a preload releases a slot.
			if wakePreloader && s.preloading < preloadConcurrency(s.cfg.CacheSize) {
				s.wakePreloader()
			}
		}
		flight.result, flight.err = result, err
		close(flight.done)
	}()
	return flight
}

func hasEDNSResponseOptions(records []dns.RR) bool {
	for _, rr := range records {
		opt, ok := rr.(*dns.OPT)
		if !ok {
			continue
		}
		for _, option := range opt.Option {
			if _, isECS := option.(*dns.EDNS0_SUBNET); !isECS {
				return true
			}
		}
	}
	return false
}

func cloneQueryResult(original *QueryResult) *QueryResult {
	result := *original
	result.Answers = append([]string(nil), original.Answers...)
	result.Records = copyRecords(original.Records)
	result.Authority = copyRecords(original.Authority)
	result.Additional = copyRecords(original.Additional)
	result.IPv4InSets, result.IPv6InSets = maps.Clone(original.IPv4InSets), maps.Clone(original.IPv6InSets)
	result.IPv4NFTSets = append([]string(nil), original.IPv4NFTSets...)
	result.IPv6NFTSets = append([]string(nil), original.IPv6NFTSets...)
	return &result
}

func cloneOPT(opt *dns.OPT) *dns.OPT {
	if opt == nil {
		return nil
	}
	return dns.Copy(opt).(*dns.OPT)
}

func copyRecords(records []dns.RR) []dns.RR {
	result := make([]dns.RR, len(records))
	for i, rr := range records {
		result[i] = dns.Copy(rr)
	}
	return result
}
