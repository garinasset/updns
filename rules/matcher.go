package rules

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"unicode"

	"github.com/garinasset/updns/config"
	"github.com/miekg/dns"
)

// Matcher handles domain matching logic similar to dnsmasq
type Matcher struct {
	mu          sync.RWMutex
	domainLists map[string]*domainIndex
	listCounts  map[string]int
	entryCount  int
}

type PreparedDomainList struct {
	index *domainIndex
	Count int
}

// NewMatcher creates a new domain matcher
func NewMatcher() *Matcher {
	return &Matcher{
		domainLists: make(map[string]*domainIndex),
		listCounts:  make(map[string]int),
	}
}

// LoadDomainList loads a domain list from file
func (m *Matcher) LoadDomainList(filename string) error {
	return m.LoadDomainListAs(filename, filename)
}

// LoadDomainListAs loads a file and registers its patterns under a configured name.
func (m *Matcher) LoadDomainListAs(name, filename string) error {
	absPath := config.DomainListPath(filename)

	file, err := os.Open(absPath)
	if err != nil {
		return fmt.Errorf("cannot open domain list file %s: %w", absPath, err)
	}
	defer file.Close()

	list, err := PrepareDomainList(file, false)
	if err != nil {
		return fmt.Errorf("error reading domain list %s: %w", absPath, err)
	}
	m.ReplaceDomainList(name, list)
	return nil
}

// PrepareDomainList builds a complete immutable index before publishing it.
func PrepareDomainList(r io.Reader, strict bool) (*PreparedDomainList, error) {
	list := &PreparedDomainList{index: new(domainIndex)}
	scanner := bufio.NewScanner(r)
	lineNumber := 0
	for scanner.Scan() {
		lineNumber++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strict && !validPattern(line) {
			return nil, fmt.Errorf("invalid domain pattern on line %d", lineNumber)
		}
		list.index.add(line)
		list.Count++
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if strict && list.Count == 0 {
		return nil, fmt.Errorf("domain list contains no patterns")
	}
	return list, nil
}

func validPattern(pattern string) bool {
	domain := strings.TrimPrefix(pattern, "*")
	if strings.HasPrefix(pattern, "*.") {
		domain = strings.TrimPrefix(domain, ".")
	}
	if domain == "" || domain == "." {
		return false
	}
	for _, c := range domain {
		if !(unicode.IsLetter(c) || unicode.IsDigit(c) || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	_, ok := dns.IsDomainName(dns.Fqdn(domain))
	return ok
}

func (m *Matcher) ReplaceDomainList(name string, list *PreparedDomainList) {
	m.mu.Lock()
	m.entryCount += list.Count - m.listCounts[name]
	m.domainLists[name] = list.index
	m.listCounts[name] = list.Count
	m.mu.Unlock()
}

// EntryCount includes duplicate patterns from all successfully loaded lists.
func (m *Matcher) EntryCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.entryCount
}

// ClearDomainList removes a domain list from memory
func (m *Matcher) ClearDomainList(filename string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entryCount -= m.listCounts[filename]
	delete(m.listCounts, filename)
	delete(m.domainLists, filename)
}

// ClearAllDomainLists removes all domain lists from memory
func (m *Matcher) ClearAllDomainLists() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.domainLists = make(map[string]*domainIndex)
	m.listCounts = make(map[string]int)
	m.entryCount = 0
}

// Match checks if a domain matches any pattern in a domain list.
// Examples:
//   - "example.com" matches "example.com" and its subdomains such as "www.example.com",
//     but not "superexample.com"
//   - "*example.com" matches any domain ending in "example.com", including
//     "example.com", "www.example.com" and "superexample.com"
func (m *Matcher) Match(domain, listName string) bool {
	domain = strings.TrimSuffix(strings.ToLower(strings.TrimSuffix(domain, ".")), ".")
	return m.matchNormalized(domain, listName)
}

func (m *Matcher) matchNormalized(domain, listName string) bool {
	m.mu.RLock()
	index, exists := m.domainLists[listName]
	m.mu.RUnlock()
	if !exists {
		return false
	}
	return index.match(domain)
}

// MatchMultipleListsOR checks if domain matches any of the given lists (OR logic)
func (m *Matcher) MatchMultipleListsOR(domain string, listNames []string) bool {
	domain = strings.TrimSuffix(strings.ToLower(strings.TrimSuffix(domain, ".")), ".")
	return m.MatchNormalizedListsOR(domain, listNames)
}

// MatchNormalizedListsOR matches a lowercase domain without its trailing DNS dot.
func (m *Matcher) MatchNormalizedListsOR(domain string, listNames []string) bool {
	m.mu.RLock()
	matched := false
	for _, listName := range listNames {
		if index := m.domainLists[listName]; index != nil && index.match(domain) {
			matched = true
			break
		}
	}
	m.mu.RUnlock()
	return matched
}

// MatchMultipleListsAND checks if domain matches all of the given lists (AND logic)
func (m *Matcher) MatchMultipleListsAND(domain string, listNames []string) bool {
	if len(listNames) == 0 {
		return true
	}
	for _, listName := range listNames {
		if !m.Match(domain, listName) {
			return false
		}
	}
	return true
}
