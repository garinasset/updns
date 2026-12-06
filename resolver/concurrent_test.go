package resolver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/garinasset/updns/config"
	"github.com/miekg/dns"
)

func TestUpstreamGroupKeyPreservesOrderedEncoding(t *testing.T) {
	groups := [][]string{
		nil, {""}, {"a", "bc"}, {"ab", "c"}, {"a:b", "c"}, {"a", "b:c"},
		{"中国", strings.Repeat("x", 101)}, {"a", "a"},
	}
	seen := make(map[string]bool)
	for _, names := range groups {
		var want strings.Builder
		for _, name := range names {
			fmt.Fprintf(&want, "%d:%s", len(name), name)
		}
		got := UpstreamGroupKey(names)
		if got != want.String() || seen[got] {
			t.Fatalf("group %q: key=%q, want=%q, duplicate=%v", names, got, want.String(), seen[got])
		}
		seen[got] = true
	}
}

func TestConcurrentPausedUpstreamAllowsOneProbe(t *testing.T) {
	r := NewResolver(0)
	now := time.Unix(1000, 0)
	r.now = func() time.Time { return now }
	r.record(context.Background(), "up", unreachableErr())
	now = now.Add(unreachablePause)
	const count = 64
	start := make(chan struct{})
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if r.allow("up") {
				allowed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := allowed.Load(); got != 1 {
		t.Fatalf("allowed %d probes, want 1", got)
	}
}

func TestConcurrentHTTP429DoesNotCancelOtherUpstream(t *testing.T) {
	limited := make(chan struct{})
	doh := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		close(limited)
	}))
	defer doh.Close()
	udp := startDNSUpstream(t, "udp", "127.0.0.1:0", func(w dns.ResponseWriter, query *dns.Msg) {
		<-limited
		time.Sleep(20 * time.Millisecond)
		if err := w.WriteMsg(testAnswer(query)); err != nil {
			t.Errorf("write upstream response: %v", err)
		}
	})
	r := NewResolver(0)
	r.httpClient = doh.Client()
	for _, upstream := range []*config.UpstreamDNS{
		{Name: "limited", Protocol: "doh", Address: doh.URL, Timeout: 2},
		{Name: "udp", Protocol: "udp", Address: udp, Timeout: 2},
	} {
		if err := r.RegisterUpstream(upstream); err != nil {
			t.Fatal(err)
		}
	}
	response, winner, err := r.ResolveConcurrent(context.Background(), "www.example.", dns.TypeA, []string{"limited", "udp"}, nil)
	if err != nil || winner != "udp" || response == nil || len(response.Answer) != 1 {
		t.Fatalf("winner=%q response=%v error=%v", winner, response, err)
	}
}
