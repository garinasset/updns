package cache

import (
	"container/heap"
	"math"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/miekg/dns"
)

type CacheEntry struct {
	Query      string
	QueryType  uint16
	Answers    []dns.RR
	Authority  []dns.RR
	Additional []dns.RR
	RequestOPT *dns.OPT
	CacheKey   string
	Upstream   string
	Rcode      int
	TTL        uint32
	ExpireTime time.Time
	CreatedAt  time.Time
	HitCount   int
	// Route identifies the rule routing the entry was resolved under.
	Route   string
	version uint64
}

type EntryStatus struct {
	Domain    string `json:"domain"`
	QueryType uint16 `json:"query_type"`
	HitCount  int    `json:"hit_count"`
	EDNS      bool   `json:"edns,omitempty"`
	DNSSEC    bool   `json:"dnssec,omitempty"`
	Profile   string `json:"profile,omitempty"`
}

// Hit holds an immutable cache snapshot captured at the time of a cache hit.
type Hit struct {
	entry CacheEntry
	now   time.Time
}

type node struct {
	key     string
	entry   CacheEntry
	index   [3]int
	touched uint64
	refresh time.Time
}

type queryTypeKey struct {
	query string
	qtype uint16
}

// Independent indices track eviction, refresh due, and ready tasks.
type entryHeap struct {
	nodes []*node
	kind  int
}

func (h entryHeap) Len() int { return len(h.nodes) }
func (h entryHeap) Less(i, j int) bool {
	a, b := h.nodes[i], h.nodes[j]
	switch h.kind {
	case 0:
		if a.entry.HitCount != b.entry.HitCount {
			return a.entry.HitCount < b.entry.HitCount
		}
		if a.touched != b.touched {
			return a.touched < b.touched
		}
	case 1:
		if !a.refresh.Equal(b.refresh) {
			return a.refresh.Before(b.refresh)
		}
		fallthrough
	case 2:
		if !a.entry.ExpireTime.Equal(b.entry.ExpireTime) {
			return a.entry.ExpireTime.Before(b.entry.ExpireTime)
		}
	}
	return a.key < b.key
}
func (h entryHeap) Swap(i, j int) {
	h.nodes[i], h.nodes[j] = h.nodes[j], h.nodes[i]
	h.nodes[i].index[h.kind], h.nodes[j].index[h.kind] = i, j
}
func (h *entryHeap) Push(value interface{}) {
	n := value.(*node)
	n.index[h.kind] = len(h.nodes)
	h.nodes = append(h.nodes, n)
}
func (h *entryHeap) Pop() interface{} {
	i := len(h.nodes) - 1
	n := h.nodes[i]
	h.nodes[i] = nil
	h.nodes = h.nodes[:i]
	n.index[h.kind] = -1
	return n
}

// Cache retains expired entries for refresh, never for serving stale DNS data.
type Cache struct {
	mu       sync.Mutex
	entries  map[string]*node
	byQuery  map[queryTypeKey]map[string]struct{}
	maxSize  int
	eviction entryHeap
	due      entryHeap
	ready    entryHeap
	sequence uint64
	epoch    uint64
}

func NewCache(maxSize int) *Cache {
	if maxSize < 0 {
		maxSize = 0
	}
	return &Cache{
		entries: make(map[string]*node), byQuery: make(map[queryTypeKey]map[string]struct{}), maxSize: maxSize,
		eviction: entryHeap{kind: 0}, due: entryHeap{kind: 1}, ready: entryHeap{kind: 2},
	}
}

func (c *Cache) Set(key string, entry *CacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setLocked(key, entry)
}

func (c *Cache) setLocked(key string, entry *CacheEntry) {
	if entry == nil || entry.TTL == 0 {
		c.removeLocked(key)
		return
	}
	if c.maxSize == 0 {
		return
	}
	copyEntry := *entry
	// Stored records stay immutable so hits can copy them after unlocking.
	copyEntry.Answers, copyEntry.Authority = cloneRecords(entry.Answers), cloneRecords(entry.Authority)
	copyEntry.Additional = cloneRecords(entry.Additional)
	copyEntry.RequestOPT = cloneOPT(entry.RequestOPT)
	copyEntry.CacheKey = key
	if copyEntry.CreatedAt.IsZero() {
		copyEntry.CreatedAt = time.Now()
	}
	touched := uint64(0)
	if previous := c.entries[key]; previous != nil {
		copyEntry.HitCount = previous.entry.HitCount
		touched = previous.touched
		c.unindexQueryLocked(key, previous.entry)
		c.detachLocked(previous)
	} else {
		if len(c.entries) >= c.maxSize {
			c.removeLocked(c.eviction.nodes[0].key)
		}
	}
	c.sequence++
	copyEntry.version = c.sequence
	if touched == 0 {
		touched = c.sequence
	}
	n := &node{key: key, entry: copyEntry, index: [3]int{-1, -1, -1}, touched: touched, refresh: copyEntry.preloadAt()}
	c.entries[key] = n
	c.indexQueryLocked(key, copyEntry)
	heap.Push(&c.eviction, n)
	heap.Push(&c.due, n)
}

func (c *Cache) detachLocked(n *node) {
	heap.Remove(&c.eviction, n.index[0])
	c.unscheduleLocked(n)
	delete(c.entries, n.key)
}

func (c *Cache) unscheduleLocked(n *node) {
	// A scheduled entry is absent from both due queues.
	if n.index[1] >= 0 {
		heap.Remove(&c.due, n.index[1])
	}
	if n.index[2] >= 0 {
		heap.Remove(&c.ready, n.index[2])
	}
}

func (c *Cache) removeLocked(key string) {
	n := c.entries[key]
	if n == nil {
		return
	}
	c.unindexQueryLocked(key, n.entry)
	c.detachLocked(n)
}

func (c *Cache) indexQueryLocked(key string, entry CacheEntry) {
	query := queryTypeKey{query: entry.Query, qtype: entry.QueryType}
	keys := c.byQuery[query]
	if keys == nil {
		keys = make(map[string]struct{})
		c.byQuery[query] = keys
	}
	keys[key] = struct{}{}
}

func (c *Cache) unindexQueryLocked(key string, entry CacheEntry) {
	query := queryTypeKey{query: entry.Query, qtype: entry.QueryType}
	keys := c.byQuery[query]
	delete(keys, key)
	if len(keys) == 0 {
		delete(c.byQuery, query)
	}
}

// Snapshot supplies a version token without counting a cache hit.
func (c *Cache) Snapshot(key string) (*CacheEntry, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := c.entries[key]; n != nil {
		entry := n.entry
		entry.Answers, entry.Authority, entry.Additional = nil, nil, nil
		entry.RequestOPT = nil
		return &entry, c.epoch
	}
	return nil, c.epoch
}

// Suspend removes an entry from scheduling while a shared query owns it.
func (c *Cache) Suspend(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := c.entries[key]; n != nil {
		c.unscheduleLocked(n)
	}
}

// TakePreloads promotes newly due entries, then selects the earliest expiry.
// Selected entries stay out of scheduling until refreshed or deleted.
func (c *Cache) TakePreloads(limit int) ([]*CacheEntry, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.takePreloadsLocked(limit)
}

// TakePreloadsWithNext also returns the next refresh under the same lock.
func (c *Cache) TakePreloadsWithNext(limit int) ([]*CacheEntry, uint64, time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, epoch := c.takePreloadsLocked(limit)
	next, scheduled := c.nextPreloadLocked()
	return entries, epoch, next, scheduled
}

func (c *Cache) takePreloadsLocked(limit int) ([]*CacheEntry, uint64) {
	now := time.Now()
	for c.due.Len() > 0 && !now.Before(c.due.nodes[0].refresh) {
		heap.Push(&c.ready, heap.Pop(&c.due))
	}
	var selected []*CacheEntry
	for len(selected) < limit && c.ready.Len() > 0 {
		n := heap.Pop(&c.ready).(*node)
		entry := n.entry
		entry.Answers, entry.Authority, entry.Additional = nil, nil, nil
		entry.RequestOPT = cloneOPT(n.entry.RequestOPT)
		selected = append(selected, &entry)
	}
	return selected, c.epoch
}

// NextPreload returns the next scheduled refresh, or an immediate time for ready entries.
func (c *Cache) NextPreload() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nextPreloadLocked()
}

func (c *Cache) nextPreloadLocked() (time.Time, bool) {
	if c.ready.Len() > 0 {
		return time.Time{}, true
	}
	if c.due.Len() > 0 {
		return c.due.nodes[0].refresh, true
	}
	return time.Time{}, false
}

// Commit prevents old work from overwriting or resurrecting deleted entries.
func (c *Cache) Commit(key string, previous *CacheEntry, epoch uint64, replacement *CacheEntry) bool {
	committed, _ := c.CommitWithSchedule(key, previous, epoch, replacement)
	return committed
}

// CommitWithSchedule reports whether the earliest scheduled refresh became earlier.
func (c *Cache) CommitWithSchedule(key string, previous *CacheEntry, epoch uint64, replacement *CacheEntry) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isCurrentLocked(key, previous, epoch) {
		return false, false
	}
	before, hadSchedule := c.nextPreloadLocked()
	current := c.entries[key]
	if replacement == nil || replacement.TTL == 0 {
		if current != nil && time.Now().Before(current.entry.ExpireTime) {
			c.unscheduleLocked(current)
			current.refresh = current.entry.ExpireTime
			heap.Push(&c.due, current)
		} else {
			c.removeLocked(key)
		}
	} else {
		c.setLocked(key, replacement)
	}
	next, scheduled := c.nextPreloadLocked()
	return true, scheduled && (!hadSchedule || next.Before(before))
}

// IsCurrent checks whether a snapshot still permits a commit.
func (c *Cache) IsCurrent(key string, previous *CacheEntry, epoch uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.isCurrentLocked(key, previous, epoch)
}

func (c *Cache) isCurrentLocked(key string, previous *CacheEntry, epoch uint64) bool {
	if epoch != c.epoch {
		return false
	}
	current := c.entries[key]
	if previous == nil {
		if current != nil {
			return false
		}
	} else if current == nil || current.entry.version != previous.version {
		return false
	}
	return true
}

func (c *Cache) Get(key string) (*CacheEntry, bool) {
	c.mu.Lock()
	hit, ok := c.getLocked(c.entries[key])
	c.mu.Unlock()
	if !ok {
		return nil, false
	}
	return hit.Copy(), true
}

func (c *Cache) GetForRoute(key, route string) (*CacheEntry, bool) {
	hit, ok := c.GetForRouteSnapshot(key, route)
	if !ok {
		return nil, false
	}
	return hit.Copy(), true
}

// GetForRouteSnapshot records a hit and captures its immutable data.
func (c *Cache) GetForRouteSnapshot(key, route string) (Hit, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.entries[key]
	if n == nil || n.entry.Route != route {
		return Hit{}, false
	}
	return c.getLocked(n)
}

func (c *Cache) getLocked(n *node) (Hit, bool) {
	now := time.Now()
	if n == nil || !now.Before(n.entry.ExpireTime) {
		return Hit{}, false
	}
	if n.entry.HitCount < math.MaxInt {
		n.entry.HitCount++
	}
	c.sequence++
	n.touched = c.sequence
	heap.Fix(&c.eviction, n.index[0])
	return Hit{entry: n.entry, now: now}, true
}

// Copy returns independent records with TTLs aged to the time of the hit.
func (h Hit) Copy() *CacheEntry {
	result := h.entry
	result.Answers, result.Authority = cloneRecords(h.entry.Answers), cloneRecords(h.entry.Authority)
	result.Additional = cloneRecords(h.entry.Additional)
	result.RequestOPT = cloneOPT(h.entry.RequestOPT)
	elapsed := uint32(0)
	if h.now.After(result.CreatedAt) {
		elapsed = uint32(h.now.Sub(result.CreatedAt) / time.Second)
	}
	for _, records := range [][]dns.RR{result.Answers, result.Authority, result.Additional} {
		for _, rr := range records {
			if _, isOPT := rr.(*dns.OPT); isOPT {
				continue
			}
			if rr.Header().Ttl > elapsed {
				rr.Header().Ttl -= elapsed
			} else {
				rr.Header().Ttl = 0
			}
		}
	}
	return &result
}

func (c *Cache) Remove(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removeLocked(key)
}

func (c *Cache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make(map[string]*node)
	c.byQuery = make(map[queryTypeKey]map[string]struct{})
	c.eviction.nodes, c.due.nodes, c.ready.nodes = nil, nil, nil
	c.epoch++
}
func (c *Cache) Stop() { c.Clear() }
func (c *Cache) Size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// StatusEntries returns metadata without copying records or recording hits.
func (c *Cache) StatusEntries() []EntryStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	type profileGroup struct {
		query  string
		qtype  uint16
		dnssec bool
	}
	type statusEntry struct {
		entry EntryStatus
		key   string
	}
	entries := make([]statusEntry, 0, len(c.entries))
	variants := make(map[profileGroup][]int)
	for _, n := range c.entries {
		entry := EntryStatus{Domain: n.entry.Query, QueryType: n.entry.QueryType, HitCount: n.entry.HitCount}
		entry.Profile = "STD"
		if n.entry.RequestOPT != nil {
			entry.EDNS = true
			entry.DNSSEC = n.entry.RequestOPT.Do()
			entry.Profile = "EDNS"
			if entry.DNSSEC {
				entry.Profile += "+DO"
			}
			group := profileGroup{query: entry.Domain, qtype: entry.QueryType, dnssec: entry.DNSSEC}
			variants[group] = append(variants[group], len(entries))
		}
		entries = append(entries, statusEntry{entry: entry, key: n.key})
	}
	for _, indexes := range variants {
		if len(indexes) < 2 {
			continue
		}
		sort.Slice(indexes, func(i, j int) bool {
			return entries[indexes[i]].key < entries[indexes[j]].key
		})
		for ordinal, index := range indexes {
			entries[index].entry.Profile += "#" + strconv.Itoa(ordinal+1)
		}
	}
	result := make([]EntryStatus, len(entries))
	for i := range entries {
		result[i] = entries[i].entry
	}
	return result
}

func (c *Cache) GetAllEntries() []*CacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries := make([]*CacheEntry, 0, len(c.entries))
	for _, n := range c.entries {
		copyEntry := n.entry
		copyEntry.Answers, copyEntry.Authority = cloneRecords(n.entry.Answers), cloneRecords(n.entry.Authority)
		copyEntry.Additional = cloneRecords(n.entry.Additional)
		copyEntry.RequestOPT = cloneOPT(n.entry.RequestOPT)
		entries = append(entries, &copyEntry)
	}
	return entries
}

func (c *Cache) RemoveQuery(query string, queryType uint16) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	keys := c.byQuery[queryTypeKey{query: query, qtype: queryType}]
	if len(keys) == 0 {
		return false
	}
	for key := range keys {
		c.removeLocked(key)
	}
	return true
}

func cloneRecords(records []dns.RR) []dns.RR {
	cloned := make([]dns.RR, len(records))
	for i, rr := range records {
		cloned[i] = dns.Copy(rr)
	}
	return cloned
}

func cloneOPT(opt *dns.OPT) *dns.OPT {
	if opt == nil {
		return nil
	}
	return dns.Copy(opt).(*dns.OPT)
}
func (e *CacheEntry) preloadAt() time.Time {
	return e.ExpireTime.Add(-time.Duration(e.TTL) * time.Second / 5)
}
func (e *CacheEntry) NeedPreload() bool { return e.needPreloadAt(time.Now()) }

func (e *CacheEntry) needPreloadAt(now time.Time) bool {
	return !now.Before(e.preloadAt())
}
