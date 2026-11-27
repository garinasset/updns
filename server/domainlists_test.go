package server

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/garinasset/updns/config"
	"github.com/miekg/dns"
)

func TestDomainListUpdateKeepsPreviousRulesOnFailure(t *testing.T) {
	content := "new.example\n"
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, content)
	}))
	defer endpoint.Close()

	path := filepath.Join(t.TempDir(), "list.txt")
	if err := os.WriteFile(path, []byte("old.example\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.DomainLists = []config.DomainList{{Name: "list", File: path, URL: endpoint.URL}}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if err := s.LoadDomainList("list", path); err != nil {
		t.Fatal(err)
	}
	if _, err := s.updateDomainList("list"); err != nil {
		t.Fatal(err)
	}
	if !s.matcher.Match("new.example", "list") || s.matcher.Match("old.example", "list") {
		t.Fatal("new rules were not activated")
	}

	content = "<html>error</html>\n"
	status, err := s.updateDomainList("list")
	if err == nil || status.Error == "" || status.LastAttempt == nil || status.LastSuccess == nil {
		t.Fatalf("failure status missing: %#v, %v", status, err)
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil || string(data) != "new.example\n" || !s.matcher.Match("new.example", "list") {
		t.Fatalf("failed update changed active list: %q, %v", data, readErr)
	}
}

func TestDomainListUpdateChangesDNSRoutingWithoutRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "list")
	if err := os.WriteFile(path, []byte("before.example\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.DomainLists = []config.DomainList{{Name: "list", File: path}}
	cfg.Rules = []config.Rule{
		{ID: "blocked", DomainLists: []string{"list"}, Action: "nxdomain"},
		{ID: "fallback", IgnoreDomainMatch: true, Action: "zeroip"},
	}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if err := s.LoadDomainList("list", path); err != nil {
		t.Fatal(err)
	}
	before, err := s.Query("after.example", dns.TypeA)
	if err != nil || before.Rcode != dns.RcodeSuccess {
		t.Fatalf("before update: %#v, %v", before, err)
	}
	if err := os.WriteFile(path, []byte("after.example\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.updateDomainList("list"); err != nil {
		t.Fatal(err)
	}
	after, err := s.Query("after.example", dns.TypeA)
	if err != nil || after.Rcode != dns.RcodeNameError {
		t.Fatalf("after update: %#v, %v", after, err)
	}
}

func TestRemoteUnchangedListDoesNotRewriteFile(t *testing.T) {
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "example.com\n")
	}))
	defer endpoint.Close()
	path := filepath.Join(t.TempDir(), "list")
	if err := os.WriteFile(path, []byte("example.com\n"), 0644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.DomainLists = []config.DomainList{{Name: "list", File: path, URL: endpoint.URL}}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if _, err := s.updateDomainList("list"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || !info.ModTime().Equal(oldTime) {
		t.Fatalf("unchanged file was rewritten: %v, %v", info, err)
	}
}

func TestQueuedDomainListUpdateReturnsBeforeDownload(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		fmt.Fprint(w, "example.com\n")
	}))
	defer endpoint.Close()
	path := filepath.Join(t.TempDir(), "list")
	cfg := config.DefaultConfig()
	cfg.DomainLists = []config.DomainList{{Name: "list", File: path, URL: endpoint.URL}}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	status, err := s.queueDomainListUpdate("list")
	if err != nil || !status.Updating {
		t.Fatalf("update was not queued: %#v, %v", status, err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("download did not start")
	}
	if _, err := s.queueDomainListUpdate("list"); err == nil {
		close(release)
		t.Fatal("concurrent update should be rejected")
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		status := s.domainListStatuses()[0]
		if !status.Updating {
			if status.LastSuccess == nil || status.Error != "" {
				t.Fatalf("unexpected status: %#v", status)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("download did not complete")
}

func TestStopCancelsQueuedDomainListUpdate(t *testing.T) {
	started := make(chan struct{})
	endpoint := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer endpoint.Close()
	cfg := config.DefaultConfig()
	cfg.DomainLists = []config.DomainList{{Name: "list", File: filepath.Join(t.TempDir(), "list"), URL: endpoint.URL}}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.queueDomainListUpdate("list"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		s.Stop()
		t.Fatal("download did not start")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop() }()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not cancel the download")
	}
}

func TestLocalDomainListReread(t *testing.T) {
	path := filepath.Join(t.TempDir(), "list.txt")
	if err := os.WriteFile(path, []byte("before.example\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.DomainLists = []config.DomainList{{Name: "local", File: path}}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if err := s.LoadDomainList("local", path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("after.example\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.updateDomainList("local"); err != nil {
		t.Fatal(err)
	}
	if !s.matcher.Match("after.example", "local") || s.matcher.Match("before.example", "local") {
		t.Fatal("re-read did not replace rules")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := s.updateDomainList("local"); err == nil || !s.matcher.Match("after.example", "local") {
		t.Fatal("failed re-read must retain previous rules")
	}
}

func TestMissingRemoteListDownloadsOnStartup(t *testing.T) {
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "example.com\n")
	}))
	defer endpoint.Close()
	path := filepath.Join(t.TempDir(), "missing.txt")
	cfg := config.DefaultConfig()
	cfg.DomainLists = []config.DomainList{{Name: "remote", File: path, URL: endpoint.URL}}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	s.startDomainListUpdates()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s.matcher.Match("example.com", "remote") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("missing remote list was not loaded")
}

func TestOverdueRemoteListUpdatesOnStartup(t *testing.T) {
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "new.example\n")
	}))
	defer endpoint.Close()
	path := filepath.Join(t.TempDir(), "list")
	if err := os.WriteFile(path, []byte("old.example\n"), 0644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.DomainLists = []config.DomainList{{Name: "list", File: path, URL: endpoint.URL, UpdateInterval: 24}}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if err := s.LoadDomainList("list", path); err != nil {
		t.Fatal(err)
	}
	s.startDomainListUpdates()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s.matcher.Match("new.example", "list") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("overdue list was not updated")
}

func TestDomainListControlQueuesUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "list")
	if err := os.WriteFile(path, []byte("example.com\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.DomainLists = []config.DomainList{{Name: "list", File: path}}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	go s.handleControlConnection(serverConn)
	if err := json.NewEncoder(clientConn).Encode(controlRequest{ListAction: "update", ListName: "list"}); err != nil {
		t.Fatal(err)
	}
	var response controlResponse
	if err := json.NewDecoder(clientConn).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.Error != "" || response.ListStatus == nil || !response.ListStatus.Updating {
		t.Fatalf("unexpected control response: %#v", response)
	}
}

func TestRemoteDomainListRejectsInvalidResponse(t *testing.T) {
	tests := []struct {
		name string
		body string
		code int
	}{
		{"empty", "# empty\n", http.StatusOK},
		{"html", "<html>error</html>", http.StatusOK},
		{"http error", "example.com", http.StatusBadGateway},
		{"oversized line", strings.Repeat("x", 70<<10), http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.code)
				fmt.Fprint(w, tt.body)
			}))
			defer endpoint.Close()
			path := filepath.Join(t.TempDir(), "list")
			cfg := config.DefaultConfig()
			cfg.DomainLists = []config.DomainList{{Name: "list", File: path, URL: endpoint.URL}}
			s, err := NewServer(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Stop()
			if _, err := s.updateDomainList("list"); err == nil {
				t.Fatal("expected invalid download to fail")
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("invalid download created file: %v", err)
			}
		})
	}
}
