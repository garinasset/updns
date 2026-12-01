package server

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/garinasset/updns/config"
	"github.com/miekg/dns"
)

const maxServiceHops = 16

type bindingSource struct {
	domain    string
	queryType uint16
}

type bindingTarget struct {
	name string
	hops int
}

type bindingObservation struct {
	rule    string
	targets []bindingTarget
}

type bindingRoute struct {
	rule string
	hop  int
}

type serviceBindings struct {
	mu       sync.RWMutex
	sources  map[bindingSource]bindingObservation
	outgoing map[string]map[bindingSource]struct{}
	incoming map[string]map[bindingSource]bindingTarget
	entries  map[string]bindingRoute
	links    int
	size     atomic.Int64
}

func newServiceBindings() *serviceBindings {
	return &serviceBindings{
		sources:  make(map[bindingSource]bindingObservation),
		outgoing: make(map[string]map[bindingSource]struct{}),
		incoming: make(map[string]map[bindingSource]bindingTarget),
		entries:  make(map[string]bindingRoute),
	}
}

func (b *serviceBindings) lookup(name string) (bindingRoute, bool) {
	if b.size.Load() == 0 {
		return bindingRoute{}, false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	route, ok := b.entries[name]
	return route, ok
}

// rebuild derives reachable bindings from the current static lists and saved
// observations. A changed winning rule invalidates observations made under
// the previous rule, including their descendants.
func (b *serviceBindings) rebuild(s *Server, sources map[bindingSource]bindingObservation) (map[bindingSource]bindingObservation, map[string]bindingRoute, int, error) {
	rank := make(map[string]int, len(s.cfg.Rules))
	for i, rule := range s.cfg.Rules {
		rank[rule.ID] = i
	}
	byName := make(map[string][]bindingSource)
	indegree := make(map[string]int)
	for source, observation := range sources {
		byName[source.domain] = append(byName[source.domain], source)
		if _, ok := indegree[source.domain]; !ok {
			indegree[source.domain] = 0
		}
		for _, target := range observation.targets {
			indegree[target.name]++
		}
	}
	best := make(map[string]bindingRoute, len(indegree))
	blocked := make(map[string]bool)
	var ready []string
	for name, degree := range indegree {
		rule := s.findMatchingRule(name)
		if rule != nil && !rule.IgnoreDomainMatch {
			if isLocalAnswerAction(rule.Action) {
				blocked[name] = true
			} else {
				best[name] = bindingRoute{rule: rule.ID}
			}
		}
		if degree == 0 {
			ready = append(ready, name)
		}
	}
	active := make(map[bindingSource]bindingObservation)
	bound := make(map[string]bool)
	processed, links := 0, 0
	for len(ready) > 0 {
		name := ready[len(ready)-1]
		ready = ready[:len(ready)-1]
		processed++
		route, routed := best[name]
		for _, source := range byName[name] {
			observation := sources[source]
			valid := routed && !blocked[name] && observation.rule == route.rule
			kept := make([]bindingTarget, 0, len(observation.targets))
			for _, target := range observation.targets {
				if valid && !blocked[target.name] && route.hop+target.hops <= maxServiceHops {
					kept = append(kept, target)
					bound[target.name] = true
					candidate := bindingRoute{rule: route.rule, hop: route.hop + target.hops}
					existing, found := best[target.name]
					if !found || rank[candidate.rule] < rank[existing.rule] ||
						(candidate.rule == existing.rule && candidate.hop < existing.hop) {
						best[target.name] = candidate
					}
				}
				indegree[target.name]--
				if indegree[target.name] == 0 {
					ready = append(ready, target.name)
				}
			}
			if len(kept) > 0 {
				active[source] = bindingObservation{rule: observation.rule, targets: kept}
				links += len(kept)
			}
		}
	}
	if processed != len(indegree) {
		return nil, nil, 0, errors.New("dynamic binding chain contains a cycle")
	}
	entries := make(map[string]bindingRoute, len(bound))
	for name := range bound {
		entries[name] = best[name]
	}
	return active, entries, links, nil
}

func (b *serviceBindings) replace(s *Server, source bindingSource, rule string, targets []bindingTarget) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	old, exists := b.sources[source]
	if !exists && len(targets) == 0 {
		return nil
	}
	if old.rule == rule && slices.Equal(old.targets, targets) {
		return nil
	}
	proposed := bindingObservation{rule: rule, targets: targets}
	newTargets := make(map[string]bindingTarget, len(targets))
	for _, target := range targets {
		if _, exists := newTargets[target.name]; exists {
			return fmt.Errorf("duplicate dynamic binding target %s", target.name)
		}
		newTargets[target.name] = target
	}
	forOutgoing := func(name string, visit func(bindingSource, bindingObservation)) {
		for key := range b.outgoing[name] {
			if key == source {
				continue
			}
			visit(key, b.sources[key])
		}
		if name == source.domain && len(targets) > 0 {
			visit(source, proposed)
		}
	}

	// Only the changed source, its old/new targets and their descendants can change.
	affected := make(map[string]int)
	var names []string
	addName := func(name string) {
		if _, found := affected[name]; !found {
			affected[name] = 0
			names = append(names, name)
		}
	}
	addName(source.domain)
	for _, target := range old.targets {
		addName(target.name)
	}
	for _, target := range targets {
		addName(target.name)
	}
	for i := 0; i < len(names); i++ {
		forOutgoing(names[i], func(_ bindingSource, observation bindingObservation) {
			for _, target := range observation.targets {
				addName(target.name)
			}
		})
	}
	for _, name := range names {
		forOutgoing(name, func(_ bindingSource, observation bindingObservation) {
			for _, target := range observation.targets {
				affected[target.name]++
			}
		})
	}
	rank := make(map[string]int, len(s.cfg.Rules))
	for i, configured := range s.cfg.Rules {
		rank[configured.ID] = i
	}
	static := make(map[string]bindingRoute, len(names))
	blocked := make(map[string]bool)
	var ready []string
	for _, name := range names {
		own := s.findMatchingRule(name)
		if own != nil && !own.IgnoreDomainMatch {
			if isLocalAnswerAction(own.Action) {
				blocked[name] = true
			} else {
				static[name] = bindingRoute{rule: own.ID}
			}
		}
		if affected[name] == 0 {
			ready = append(ready, name)
		}
	}
	resolved := make(map[string]bindingRoute, len(names))
	entries := make(map[string]bindingRoute, len(names))
	planned := make(map[bindingSource]bindingObservation)
	if len(targets) == 0 {
		planned[source] = bindingObservation{}
	}
	processed := 0
	for len(ready) > 0 {
		name := ready[len(ready)-1]
		ready = ready[:len(ready)-1]
		processed++
		best, routed := static[name]
		bound := false
		consider := func(from bindingSource, observation bindingObservation, target bindingTarget) {
			var upstream bindingRoute
			var ok bool
			if _, inside := affected[from.domain]; inside {
				upstream, ok = resolved[from.domain]
				observation = planned[from]
				if len(observation.targets) == 0 {
					return
				}
			} else {
				own := s.findMatchingRule(from.domain)
				if own != nil && !own.IgnoreDomainMatch && !isLocalAnswerAction(own.Action) {
					upstream, ok = bindingRoute{rule: own.ID}, true
				}
				if route, found := b.entries[from.domain]; found {
					upstream, ok = route, true
				}
			}
			if !ok || blocked[name] || observation.rule != upstream.rule || upstream.hop+target.hops > maxServiceHops {
				return
			}
			bound = true
			candidate := bindingRoute{rule: upstream.rule, hop: upstream.hop + target.hops}
			if !routed || rank[candidate.rule] < rank[best.rule] ||
				(candidate.rule == best.rule && candidate.hop < best.hop) {
				best, routed = candidate, true
			}
		}
		for from, target := range b.incoming[name] {
			if from != source {
				consider(from, b.sources[from], target)
			}
		}
		if target, found := newTargets[name]; found {
			consider(source, proposed, target)
		}
		if routed && !blocked[name] {
			resolved[name] = best
			if bound {
				entries[name] = best
			}
		}
		forOutgoing(name, func(key bindingSource, observation bindingObservation) {
			kept := make([]bindingTarget, 0, len(observation.targets))
			for _, target := range observation.targets {
				if routed && !blocked[name] && observation.rule == best.rule &&
					!blocked[target.name] && best.hop+target.hops <= maxServiceHops {
					kept = append(kept, target)
				}
				affected[target.name]--
				if affected[target.name] == 0 {
					ready = append(ready, target.name)
				}
			}
			if len(kept) > 0 {
				planned[key] = bindingObservation{rule: observation.rule, targets: kept}
			} else {
				planned[key] = bindingObservation{}
			}
		})
	}
	if processed != len(names) {
		return errors.New("dynamic binding chain contains a cycle")
	}
	links := b.links
	for key, observation := range planned {
		links += len(observation.targets) - len(b.sources[key].targets)
	}
	entryCount := len(b.entries)
	for _, name := range names {
		_, before := b.entries[name]
		_, after := entries[name]
		if before != after {
			if after {
				entryCount++
			} else {
				entryCount--
			}
		}
	}
	limit := s.matcher.EntryCount()
	if (links > limit && links > b.links) || (entryCount > limit && entryCount > len(b.entries)) {
		return fmt.Errorf("dynamic binding capacity exceeded (limit %d)", limit)
	}
	if b.links > limit && links > limit {
		for _, target := range targets {
			if !slices.Contains(old.targets, target) {
				return fmt.Errorf("dynamic binding capacity exceeded (limit %d)", limit)
			}
		}
	}
	if len(b.entries) > limit && entryCount > limit {
		for name := range entries {
			if _, exists := b.entries[name]; !exists {
				return fmt.Errorf("dynamic binding capacity exceeded (limit %d)", limit)
			}
		}
	}
	if len(targets) > 0 {
		observation, ok := planned[source]
		if !ok || len(observation.targets) != len(targets) {
			return errors.New("dynamic binding source or target is no longer eligible")
		}
	}
	for key, observation := range planned {
		old := b.sources[key]
		if old.rule != observation.rule || !slices.Equal(old.targets, observation.targets) {
			b.setObservation(key, observation)
		}
	}
	for _, name := range names {
		if route, ok := entries[name]; ok {
			b.entries[name] = route
		} else {
			delete(b.entries, name)
		}
	}
	b.size.Store(int64(len(b.entries)))
	return nil
}

func (b *serviceBindings) setObservation(source bindingSource, observation bindingObservation) {
	if old, exists := b.sources[source]; exists {
		b.links -= len(old.targets)
		delete(b.sources, source)
		delete(b.outgoing[source.domain], source)
		if len(b.outgoing[source.domain]) == 0 {
			delete(b.outgoing, source.domain)
		}
		for _, target := range old.targets {
			delete(b.incoming[target.name], source)
			if len(b.incoming[target.name]) == 0 {
				delete(b.incoming, target.name)
			}
		}
	}
	if len(observation.targets) == 0 {
		return
	}
	b.sources[source] = observation
	if b.outgoing[source.domain] == nil {
		b.outgoing[source.domain] = make(map[bindingSource]struct{})
	}
	b.outgoing[source.domain][source] = struct{}{}
	for _, target := range observation.targets {
		if b.incoming[target.name] == nil {
			b.incoming[target.name] = make(map[bindingSource]bindingTarget)
		}
		b.incoming[target.name][source] = target
	}
	b.links += len(observation.targets)
}

func (b *serviceBindings) revalidate(s *Server) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	active, entries, _, err := b.rebuild(s, b.sources)
	if err != nil {
		return err
	}
	b.sources = make(map[bindingSource]bindingObservation, len(active))
	b.outgoing = make(map[string]map[bindingSource]struct{})
	b.incoming = make(map[string]map[bindingSource]bindingTarget)
	b.links = 0
	for source, observation := range active {
		b.setObservation(source, observation)
	}
	b.entries = entries
	b.size.Store(int64(len(entries)))
	return nil
}

type queryRoute struct {
	rule      *config.Rule
	ipv4Sets  []string
	ipv6Sets  []string
	hop       int
	signature string
}

func (s *Server) ruleByID(id string) *config.Rule {
	for i := range s.cfg.Rules {
		if s.cfg.Rules[i].ID == id {
			rule := s.cfg.Rules[i]
			return &rule
		}
	}
	return nil
}

func (s *Server) routeFor(domain string) queryRoute {
	return s.routeForRule(domain, s.findMatchingRule(domain))
}

func (s *Server) routeForRule(domain string, own *config.Rule) queryRoute {
	route := queryRoute{rule: own}
	if own != nil {
		route.ipv4Sets, route.ipv6Sets = own.IPv4NFTSets, own.IPv6NFTSets
		route.signature = "r:" + own.ID
		if !own.IgnoreDomainMatch && isLocalAnswerAction(own.Action) {
			return route
		}
	}
	bound, ok := s.bindings.lookup(domain)
	if !ok {
		return route
	}
	rule := s.ruleByID(bound.rule)
	if rule == nil || isLocalAnswerAction(rule.Action) {
		return route
	}
	route.rule, route.ipv4Sets, route.ipv6Sets = rule, rule.IPv4NFTSets, rule.IPv6NFTSets
	route.hop = bound.hop
	if own == nil || own.IgnoreDomainMatch || own.ID != rule.ID {
		route.signature = "b:" + rule.ID
	}
	return route
}

func filterServiceHints(rr dns.RR, allowIPv4, allowIPv6 bool) (dns.RR, []string, []string) {
	copied := dns.Copy(rr)
	var record *dns.SVCB
	switch typed := copied.(type) {
	case *dns.HTTPS:
		record = &typed.SVCB
	case *dns.SVCB:
		record = typed
	default:
		return copied, nil, nil
	}
	var ipv4s, ipv6s []string
	values := record.Value[:0:0]
	for _, value := range record.Value {
		switch hint := value.(type) {
		case *dns.SVCBIPv4Hint:
			if !allowIPv4 {
				continue
			}
			ipv4s = appendIPs(ipv4s, hint.Hint)
		case *dns.SVCBIPv6Hint:
			if !allowIPv6 {
				continue
			}
			ipv6s = appendIPs(ipv6s, hint.Hint)
		}
		values = append(values, value)
	}
	record.Value = values
	return copied, ipv4s, ipv6s
}

func appendIPs(list []string, ips []net.IP) []string {
	for _, ip := range ips {
		list = append(list, ip.String())
	}
	return list
}

func serviceTarget(rr dns.RR) (string, bool) {
	var record *dns.SVCB
	switch typed := rr.(type) {
	case *dns.HTTPS:
		record = &typed.SVCB
	case *dns.SVCB:
		record = typed
	default:
		return "", false
	}
	if record.Target == "." || record.Target == "" {
		if record.Priority == 0 {
			return "", true
		}
		return strings.ToLower(record.Hdr.Name), true
	}
	return strings.ToLower(dns.Fqdn(record.Target)), true
}

func (s *Server) updateBindings(result *QueryResult, queryType uint16, route queryRoute) error {
	if result == nil || (result.Rcode != dns.RcodeSuccess && result.Rcode != dns.RcodeNameError) {
		return nil
	}
	source := bindingSource{domain: result.Domain, queryType: queryType}
	if route.rule == nil || route.rule.IgnoreDomainMatch || isLocalAnswerAction(route.rule.Action) {
		return s.bindings.replace(s, source, "", nil)
	}
	var targets []bindingTarget
	seen := map[string]bool{result.Domain: true}
	name := result.Domain
	hops := 0
	add := func(target string, distance int) error {
		target = strings.ToLower(dns.Fqdn(target))
		if seen[target] {
			return fmt.Errorf("dynamic binding chain repeats %s", target)
		}
		if route.hop+distance > maxServiceHops {
			return fmt.Errorf("dynamic binding chain exceeds %d hops", maxServiceHops)
		}
		if own := s.findMatchingRule(target); own != nil && !own.IgnoreDomainMatch && isLocalAnswerAction(own.Action) {
			return fmt.Errorf("dynamic binding target %s is blocked", target)
		}
		seen[target] = true
		targets = append(targets, bindingTarget{name: target, hops: distance})
		return nil
	}
	for {
		next := ""
		for _, rr := range result.Records {
			if cname, ok := rr.(*dns.CNAME); ok && strings.EqualFold(cname.Hdr.Name, name) {
				next = strings.ToLower(dns.Fqdn(cname.Target))
				break
			}
		}
		if next == "" {
			break
		}
		hops++
		if err := add(next, hops); err != nil {
			return err
		}
		name = next
	}
	for _, rr := range result.Records {
		if !strings.EqualFold(rr.Header().Name, name) {
			continue
		}
		target, ok := serviceTarget(rr)
		if !ok || target == "" || target == name || seen[target] {
			continue
		}
		if err := add(target, hops+1); err != nil {
			return err
		}
	}
	return s.bindings.replace(s, source, route.rule.ID, targets)
}
