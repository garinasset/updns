package rules

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestMatchExact(t *testing.T) {
	m := NewMatcher()

	tests := []struct {
		domain   string
		pattern  string
		expected bool
	}{
		{"example.com", "example.com", true},
		{"www.example.com", "example.com", true}, // suffix match
		{"example.com", "www.example.com", false},
		{"notexample.com", "example.com", false},
	}

	for _, tt := range tests {
		result := matchIndexed(m, tt.domain, tt.pattern)
		if result != tt.expected {
			t.Errorf("matchPattern(%q, %q) = %v, want %v", tt.domain, tt.pattern, result, tt.expected)
		}
	}
}

func TestPrepareRemoteDomainListPatterns(t *testing.T) {
	list, err := PrepareDomainList(strings.NewReader("# comment\n*.example.com\n*example.net\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	m := NewMatcher()
	m.ReplaceDomainList("list", list)
	if !m.Match("www.example.com", "list") || !m.Match("superexample.net", "list") {
		t.Fatal("supported wildcard patterns did not match")
	}
	if _, err := PrepareDomainList(strings.NewReader("example.com\n<html>\n"), true); err == nil {
		t.Fatal("invalid content should reject the entire list")
	}
}

func TestEntryCountTracksLoadedListReplacement(t *testing.T) {
	m := NewMatcher()
	first, err := PrepareDomainList(strings.NewReader("# comment\na.example\na.example\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	second, err := PrepareDomainList(strings.NewReader("b.example\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	m.ReplaceDomainList("one", first)
	m.ReplaceDomainList("two", second)
	if got := m.EntryCount(); got != 3 {
		t.Fatalf("entry count = %d, want 3 including duplicates", got)
	}
	m.ReplaceDomainList("one", second)
	m.ClearDomainList("two")
	if got := m.EntryCount(); got != 1 {
		t.Fatalf("entry count after replacement and removal = %d, want 1", got)
	}
	m.ClearAllDomainLists()
	if got := m.EntryCount(); got != 0 {
		t.Fatalf("entry count after clear = %d, want 0", got)
	}
}

func TestConcurrentReplaceDomainList(t *testing.T) {
	m := NewMatcher()
	a, err := PrepareDomainList(strings.NewReader("a.example\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	b, err := PrepareDomainList(strings.NewReader("b.example\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	m.ReplaceDomainList("list", a)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			m.Match("a.example", "list")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			m.ReplaceDomainList("list", b)
			m.ReplaceDomainList("list", a)
		}
	}()
	wg.Wait()
}

func TestMatchWildcard(t *testing.T) {
	m := NewMatcher()

	tests := []struct {
		domain   string
		pattern  string
		expected bool
	}{
		{"example.com", "*example.com", true},
		{"www.example.com", "*example.com", true},
		{"superexample.com", "*example.com", true},
		{"example.org", "*example.com", false},
		{"superexample.com", "example.com", false},
		{"www.example.com", "example.com", true},
	}

	for _, tt := range tests {
		result := matchIndexed(m, tt.domain, tt.pattern)
		if result != tt.expected {
			t.Errorf("matchPattern(%q, %q) = %v, want %v", tt.domain, tt.pattern, result, tt.expected)
		}
	}
}

func TestMatchCaseInsensitive(t *testing.T) {
	m := NewMatcher()

	tests := []struct {
		domain   string
		pattern  string
		expected bool
	}{
		{"EXAMPLE.COM", "example.com", true},
		{"Example.Com", "EXAMPLE.COM", true},
		{"WwW.EXAMPLE.COM", "example.com", true},
	}

	for _, tt := range tests {
		result := matchIndexed(m, tt.domain, tt.pattern)
		if result != tt.expected {
			t.Errorf("matchPattern(%q, %q) = %v, want %v", tt.domain, tt.pattern, result, tt.expected)
		}
	}
}

func TestMatchMultipleListsOR(t *testing.T) {
	m := NewMatcher()

	// Create test patterns directly
	m.domainLists["list1"] = testIndex("example.com")
	m.domainLists["list2"] = testIndex("test.com")

	if !m.MatchMultipleListsOR("example.com", []string{"list1", "list2"}) {
		t.Error("Expected to match in list1")
	}

	if !m.MatchMultipleListsOR("test.com", []string{"list1", "list2"}) {
		t.Error("Expected to match in list2")
	}

	if m.MatchMultipleListsOR("notfound.com", []string{"list1", "list2"}) {
		t.Error("Expected not to match")
	}
}

func TestMatchMultipleListsORNormalization(t *testing.T) {
	m := NewMatcher()
	m.domainLists["one"] = testIndex("example.com")
	for _, domain := range []string{"EXAMPLE.COM", "WWW.Example.Com.", "example.com..", "missing.example"} {
		lists := []string{"missing-list", "one"}
		want := m.Match(domain, lists[0]) || m.Match(domain, lists[1])
		if got := m.MatchMultipleListsOR(domain, lists); got != want {
			t.Errorf("%q: got %v, want %v", domain, got, want)
		}
	}
}

func BenchmarkMatchNormalizedListsOR(b *testing.B) {
	for _, count := range []int{1, 8, 32} {
		for _, position := range []string{"first", "last", "miss"} {
			b.Run(fmt.Sprintf("%d-lists/%s", count, position), func(b *testing.B) {
				m := NewMatcher()
				matching, missing := testIndex("matched.example"), testIndex("other.example")
				lists := make([]string, count)
				for i := range lists {
					lists[i] = fmt.Sprintf("list-%d", i)
					m.domainLists[lists[i]] = missing
				}
				switch position {
				case "first":
					m.domainLists[lists[0]] = matching
				case "last":
					m.domainLists[lists[len(lists)-1]] = matching
				}
				b.ReportAllocs()
				for b.Loop() {
					m.MatchNormalizedListsOR("matched.example", lists)
				}
			})
		}
	}
}

func TestMatchMultipleListsAND(t *testing.T) {
	m := NewMatcher()

	m.domainLists["list1"] = testIndex("example.com")
	m.domainLists["list2"] = testIndex("example.com")

	if !m.MatchMultipleListsAND("example.com", []string{"list1", "list2"}) {
		t.Error("Expected to match in both lists")
	}

	m.domainLists["list2"] = testIndex("test.com")
	if m.MatchMultipleListsAND("example.com", []string{"list1", "list2"}) {
		t.Error("Expected not to match in both lists")
	}
}

func testIndex(patterns ...string) *domainIndex {
	index := new(domainIndex)
	for _, pattern := range patterns {
		index.add(pattern)
	}
	return index
}

func matchIndexed(m *Matcher, domain, pattern string) bool {
	m.domainLists["test"] = testIndex(pattern)
	return m.Match(domain, "test")
}

func linearMatch(domain, pattern string) bool {
	domain = strings.ToLower(strings.TrimSuffix(domain, "."))
	pattern = strings.ToLower(strings.TrimSuffix(pattern, "."))
	if strings.HasPrefix(pattern, "*") {
		return strings.HasSuffix(domain, pattern[1:])
	}
	return domain == pattern || strings.HasSuffix(domain, "."+pattern)
}

func TestLoadDomainListAsUsesConfiguredName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "domains.txt")
	if err := os.WriteFile(path, []byte("example.com\n"), 0600); err != nil {
		t.Fatal(err)
	}

	matcher := NewMatcher()
	if err := matcher.LoadDomainListAs("custom-name", path); err != nil {
		t.Fatal(err)
	}
	if !matcher.Match("www.example.com", "custom-name") {
		t.Fatal("configured name did not resolve to the loaded domain-list file")
	}
	if matcher.Match("www.example.com", path) {
		t.Fatal("domain list should be registered by its custom name, not file path")
	}
}
