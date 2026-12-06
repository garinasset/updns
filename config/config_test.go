package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/miekg/dns"
)

func TestCacheRRConfiguration(t *testing.T) {
	tests := []struct {
		name    string
		options string
		want    []uint16
		invalid bool
	}{
		{name: "default", want: []uint16{dns.TypeA, dns.TypeAAAA, dns.TypeCNAME, dns.TypeSRV, dns.TypeHTTPS, dns.TypeSVCB}},
		{name: "selected and deduplicated", options: "list cache_rr 'a'\nlist cache_rr 'TXT'\nlist cache_rr '1'\n", want: []uint16{dns.TypeA, dns.TypeTXT}},
		{name: "numeric types", options: "list cache_rr '65400'\nlist cache_rr 'TYPE65400'\nlist cache_rr 'ANY'\n", want: []uint16{65400, dns.TypeANY}},
		{name: "empty enabled", options: "option cache_rr ''\n", invalid: true},
		{name: "empty disabled", options: "option cache_enabled '0'\noption cache_rr ''\n", want: []uint16{}},
		{name: "invalid name", options: "list cache_rr 'BOGUS'\n", invalid: true},
		{name: "out of range", options: "list cache_rr 'TYPE65536'\n", invalid: true},
		{name: "pseudo type", options: "list cache_rr 'AXFR'\n", invalid: true},
		{name: "numeric pseudo type", options: "list cache_rr 'TYPE41'\n", invalid: true},
		{name: "mixed empty", options: "list cache_rr 'A'\nlist cache_rr ''\n", invalid: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "updns")
			content := "config updns 'general'\noption use_local_resolv '0'\n" + tt.options
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadFromUCI(path)
			if tt.invalid {
				if err == nil || !strings.Contains(err.Error(), "cache_rr") {
					t.Fatalf("expected cache_rr error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(cfg.CacheRR, tt.want) {
				t.Fatalf("cache_rr = %v, want %v", cfg.CacheRR, tt.want)
			}
			if err := SaveToUCI(cfg, path); err != nil {
				t.Fatal(err)
			}
			loaded, err := LoadFromUCI(path)
			if err != nil || !reflect.DeepEqual(loaded.CacheRR, tt.want) {
				t.Fatalf("round trip: config=%#v, error=%v", loaded, err)
			}
		})
	}
}

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()

	if cfg.Enabled {
		t.Error("Expected Enabled to be false by default")
	}

	if cfg.Port != 153 {
		t.Errorf("Expected Port 153, got %d", cfg.Port)
	}

	if !cfg.UseLocalResolv {
		t.Error("Expected UseLocalResolv to be true by default")
	}

	if !cfg.CacheEnabled {
		t.Error("Expected CacheEnabled to be true by default")
	}

	if cfg.CacheSize != 2048 {
		t.Errorf("Expected CacheSize 2048, got %d", cfg.CacheSize)
	}

	if !cfg.CachePrefetch {
		t.Error("Expected CachePrefetch to be true by default")
	}
	if cfg.QueryStrategy != StrategyConcurrent {
		t.Errorf("Expected concurrent query strategy, got %q", cfg.QueryStrategy)
	}

	if cfg.LogQuery {
		t.Error("Expected LogQuery to be false by default")
	}
	if len(cfg.UpstreamDNS) != 0 {
		t.Fatalf("configuration defaults must not include upstream DNS servers: %#v", cfg.UpstreamDNS)
	}
}

func TestRemoteDomainListConfiguration(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		wantErr bool
	}{
		{"valid", "option name 'remote'\noption file '/etc/updns/domainlists/sub/list.txt'\noption url 'https://example.com/list'\noption update_interval '0'\n", false},
		{"default interval", "option name 'remote'\noption file 'list.txt'\noption url 'https://example.com/list'\n", false},
		{"legacy fields ignored", "option name 'remote'\noption file '/etc/updns/domainlists/sub/list.txt'\noption source 'local'\noption directory '/old'\noption filename 'old.txt'\noption url 'https://example.com/list'\n", false},
		{"missing file", "option name 'remote'\noption url 'https://example.com/list'\n", true},
		{"legacy directory and filename", "option name 'remote'\noption directory '/etc/updns/domainlists'\noption filename 'list.txt'\noption url 'https://example.com/list'\n", true},
		{"invalid scheme", "option name 'remote'\noption file 'list.txt'\noption url 'file:///tmp/list'\n", true},
		{"negative interval", "option name 'remote'\noption file 'list.txt'\noption url 'https://example.com/list'\noption update_interval '-1'\n", true},
		{"duplicate path", "option name 'remote'\noption file 'list.txt'\noption url 'https://example.com/list'\nconfig domainlist\noption name 'local'\noption file '/etc/updns/domainlists/list.txt'\n", true},
		{"shared local paths", "option name 'first'\noption file 'list.txt'\nconfig domainlist\noption name 'second'\noption file '/etc/updns/domainlists/list.txt'\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config")
			if err := os.WriteFile(path, []byte("config domainlist\n"+tt.config), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadFromUCI(path)
			if (err != nil) != tt.wantErr {
				t.Fatalf("configuration error = %v", err)
			}
			if tt.name == "valid" && (cfg.DomainLists[0].File != "/etc/updns/domainlists/sub/list.txt" || cfg.DomainLists[0].UpdateInterval != 0) {
				t.Fatalf("unexpected remote configuration: %#v", cfg.DomainLists[0])
			}
			if tt.name == "default interval" && cfg.DomainLists[0].UpdateInterval != 24 {
				t.Fatalf("default interval = %d, want 24", cfg.DomainLists[0].UpdateInterval)
			}
			if tt.name == "legacy fields ignored" && cfg.DomainLists[0].File != "/etc/updns/domainlists/sub/list.txt" {
				t.Fatalf("legacy fields changed file: %#v", cfg.DomainLists[0])
			}
			if !tt.wantErr {
				if err := SaveToUCI(cfg, path); err != nil {
					t.Fatal(err)
				}
				loaded, err := LoadFromUCI(path)
				if err != nil {
					t.Fatalf("round trip: %v", err)
				}
				if !reflect.DeepEqual(loaded.DomainLists, cfg.DomainLists) {
					t.Fatalf("round trip lists: got %#v, want %#v", loaded.DomainLists, cfg.DomainLists)
				}
			}
		})
	}
}

func TestLoadMissingUCIReportsError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing-updns")
	cfg, err := LoadFromUCI(path)
	if !errors.Is(err, os.ErrNotExist) || cfg != nil {
		t.Fatalf("expected missing configuration error without fallback, got config=%#v error=%v", cfg, err)
	}
	if !strings.Contains(err.Error(), path) {
		t.Fatalf("configuration error must identify the missing path: %v", err)
	}
}

func TestSaveAndLoadUCI(t *testing.T) {
	cfg := &Config{
		Enabled:         true,
		Port:            1153,
		UseLocalResolv:  false,
		LocalResolvFile: "/custom/resolv.conf",
		QueryStrategy:   StrategyConcurrent,
		CacheEnabled:    false,
		CacheSize:       2048,
		CachePrefetch:   false,
		LogQuery:        true,
		LogLevel:        "debug",
	}

	// Test SaveToUCI
	tmpFile := filepath.Join(t.TempDir(), "updns")
	err := SaveToUCI(cfg, tmpFile)
	if err != nil {
		t.Fatalf("Failed to save config: %v", err)
	}
	savedConfig, err := os.ReadFile(tmpFile)
	if err != nil {
		t.Fatalf("Failed to read saved config: %v", err)
	}
	savedText := string(savedConfig)
	if strings.Contains(savedText, "active_preload") || !strings.Contains(savedText, `option cache_prefetch "0"`) {
		t.Fatal("saved UCI config must use cache_prefetch exclusively")
	}
	if strings.Contains(savedText, "option enable ") {
		t.Fatal("saved UCI config must not contain the obsolete service lifecycle option")
	}
	if !strings.Contains(savedText, `option enabled "1"`) {
		t.Fatal("saved UCI config must contain the service lifecycle option")
	}
	if strings.Index(savedText, `option enabled "1"`) > strings.Index(savedText, `option port "1153"`) {
		t.Fatal("enabled must be serialized before port")
	}

	// Test LoadFromUCI
	loadedCfg, err := LoadFromUCI(tmpFile)
	if err != nil {
		t.Fatalf("Failed to load config: %v", err)
	}
	if loadedCfg.CachePrefetch != cfg.CachePrefetch {
		t.Fatal("cache_prefetch did not round trip")
	}

	if loadedCfg.Port != cfg.Port {
		t.Errorf("Port mismatch: expected %d, got %d", cfg.Port, loadedCfg.Port)
	}
	if loadedCfg.QueryStrategy != cfg.QueryStrategy || strings.Contains(savedText, "concurrent_query") {
		t.Fatal("query strategy did not round trip or legacy option was serialized")
	}
	if loadedCfg.Enabled != cfg.Enabled {
		t.Errorf("Enabled mismatch: expected %v, got %v", cfg.Enabled, loadedCfg.Enabled)
	}

	if loadedCfg.UseLocalResolv != cfg.UseLocalResolv {
		t.Errorf("UseLocalResolv mismatch: expected %v, got %v", cfg.UseLocalResolv, loadedCfg.UseLocalResolv)
	}

	if loadedCfg.CacheEnabled != cfg.CacheEnabled {
		t.Errorf("CacheEnabled mismatch: expected %v, got %v", cfg.CacheEnabled, loadedCfg.CacheEnabled)
	}

	if loadedCfg.CacheSize != cfg.CacheSize {
		t.Errorf("CacheSize mismatch: expected %d, got %d", cfg.CacheSize, loadedCfg.CacheSize)
	}
}

func TestLoadOpenWrtUCISections(t *testing.T) {
	dir := t.TempDir()
	resolvFile := filepath.Join(dir, "resolv.conf")
	if err := os.WriteFile(resolvFile, []byte("nameserver 192.0.2.53\n"), 0600); err != nil {
		t.Fatal(err)
	}
	configFile := filepath.Join(dir, "updns")
	content := `config updns 'general'
	option enabled '1'
	option port '153'
	option use_local_resolv '1'
	option local_resolv_file '` + resolvFile + `'
	option cache_size '1024'

config upstream 'test_doh'
	option name 'test_doh'
	option address 'https://dns.example/dns-query'
	option protocol 'doh'
	option timeout '3'

config domainlist 'blocked'
	option name 'blocked'
	option file 'blocked.txt'

config rule 'blocked_rule'
	list domain_lists 'blocked'
	list upstreams 'test_doh'
	option action 'ipv4only'
	list ipv4_nftsets 'blocked_v4'
`
	if err := os.WriteFile(configFile, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFromUCI(configFile)
	if err != nil {
		t.Fatalf("LoadFromUCI failed: %v", err)
	}
	if !cfg.Enabled || cfg.Port != 153 || cfg.CacheSize != 1024 {
		t.Fatalf("unexpected general settings: enabled=%v port=%d cache_size=%d", cfg.Enabled, cfg.Port, cfg.CacheSize)
	}
	if !containsUpstream(cfg.UpstreamDNS, "192.0.2.53") {
		t.Fatal("local resolver was not imported")
	}
	if cfg.UpstreamDNS[0].Name != "local-resolv-1" {
		t.Fatalf("local resolver should precede configured defaults, got first upstream %q", cfg.UpstreamDNS[0].Name)
	}
	if !containsUpstream(cfg.UpstreamDNS, "https://dns.example/dns-query") {
		t.Fatal("configured upstream was not loaded")
	}
	wantUpstreams := []UpstreamDNS{
		{Name: "local-resolv-1", Address: "192.0.2.53", Protocol: "udp", Timeout: 5},
		{Name: "test_doh", Address: "https://dns.example/dns-query", Protocol: "doh", Timeout: 3},
	}
	if !reflect.DeepEqual(cfg.UpstreamDNS, wantUpstreams) {
		t.Fatalf("unexpected upstreams: got %#v, want %#v", cfg.UpstreamDNS, wantUpstreams)
	}
	if len(cfg.DomainLists) != 1 || cfg.DomainLists[0] != (DomainList{Name: "blocked", File: "blocked.txt"}) {
		t.Fatalf("unexpected domain lists: %#v", cfg.DomainLists)
	}
	if len(cfg.Rules) != 1 || cfg.Rules[0].Action != "ipv4only" || cfg.Rules[0].Upstreams[0] != "test_doh" || cfg.Rules[0].DomainLists[0] != "blocked" {
		t.Fatalf("unexpected rules: %#v", cfg.Rules)
	}
}

func TestLoadGeneralStateIgnoresUnrelatedInvalidOptions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "updns")
	content := "config updns 'general'\n option enabled '0'\n option port '53'\n option cache_size 'invalid'\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	enabled, port, err := LoadGeneralState(path)
	if err != nil || enabled || port != 53 {
		t.Fatalf("general state: %v %d %v", enabled, port, err)
	}
	if _, err := LoadFromUCI(path); err == nil {
		t.Fatal("expected invalid full configuration")
	}
	if err := os.WriteFile(path, []byte("config updns 'general'\n option port '0'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadGeneralState(path); err == nil {
		t.Fatal("accepted invalid port")
	}
}

func TestLoadUCIUsesOnlyConfiguredUpstreams(t *testing.T) {
	tests := []struct {
		name      string
		upstreams []UpstreamDNS
	}{
		{name: "all upstreams deleted"},
		{
			name: "default endpoint renamed",
			upstreams: []UpstreamDNS{
				{Name: "My-Google", Address: "https://dns.google/dns-query", Protocol: "doh", Timeout: 3},
			},
		},
		{
			name: "default endpoint modified and order preserved",
			upstreams: []UpstreamDNS{
				{Name: "custom", Address: "192.0.2.53", Protocol: "udp", Timeout: 2},
				{Name: "google_doh", Address: "https://dns.example/dns-query", Protocol: "doh", Timeout: 7},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.UseLocalResolv = false
			cfg.UpstreamDNS = tt.upstreams
			path := filepath.Join(t.TempDir(), "updns")
			if err := SaveToUCI(cfg, path); err != nil {
				t.Fatal(err)
			}
			loaded, err := LoadFromUCI(path)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(loaded.UpstreamDNS, tt.upstreams) {
				t.Fatalf("got upstreams %#v, want %#v", loaded.UpstreamDNS, tt.upstreams)
			}
		})
	}
}

func TestLoadPackagedUCIHasNoImplicitUpstreams(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "openwrt", "updns", "root", "etc", "config", "updns"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "updns")
	data = []byte(strings.Replace(string(data), "option use_local_resolv '1'", "option use_local_resolv '0'", 1))
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFromUCI(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []UpstreamDNS{
		{Name: "Tencent-UDP", Address: "119.29.29.29", Protocol: "udp", Timeout: 5},
		{Name: "Google-DoH", Address: "https://dns.google/dns-query", Protocol: "doh", Timeout: 5},
		{Name: "Cloudflare-DoH", Address: "https://one.one.one.one/dns-query", Protocol: "doh", Timeout: 5},
		{Name: "Tencent-DoH", Address: "https://doh.pub/dns-query", Protocol: "doh", Timeout: 5},
		{Name: "AdGuard-DoH", Address: "https://unfiltered.adguard-dns.com/dns-query", Protocol: "doh", Timeout: 5},
	}
	if !reflect.DeepEqual(cfg.UpstreamDNS, want) {
		t.Fatalf("got upstreams %#v, want %#v", cfg.UpstreamDNS, want)
	}
	if cfg.CacheSize != 2048 || cfg.QueryStrategy != StrategyConcurrent || !cfg.CachePrefetch {
		t.Fatalf("packaged defaults differ from product defaults: %#v", cfg)
	}
}

func TestCachePrefetchConfiguration(t *testing.T) {
	for _, tt := range []struct {
		name    string
		options string
		want    bool
		invalid bool
	}{
		{name: "default", want: true},
		{name: "enabled", options: "option cache_prefetch '1'\n", want: true},
		{name: "disabled", options: "option cache_prefetch '0'\n"},
		{name: "legacy ignored", options: "option active_preload '0'\n", want: true},
		{name: "new field wins", options: "option active_preload '1'\noption cache_prefetch '0'\n"},
		{name: "invalid", options: "option cache_prefetch 'invalid'\n", invalid: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "updns")
			if err := os.WriteFile(path, []byte("config updns 'general'\noption use_local_resolv '0'\n"+tt.options), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadFromUCI(path)
			if tt.invalid {
				if err == nil || cfg != nil || !strings.Contains(err.Error(), "invalid updns.general option: invalid boolean") {
					t.Fatalf("invalid cache_prefetch was not reported: config=%#v error=%v", cfg, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.CachePrefetch != tt.want {
				t.Fatalf("cache_prefetch=%t, want %t", cfg.CachePrefetch, tt.want)
			}
		})
	}
}

func TestLoadRulesPreservesUCIOrder(t *testing.T) {
	configFile := filepath.Join(t.TempDir(), "updns")
	content := `config updns 'general'
	option use_local_resolv '0'

config rule 'first'
	option name 'first'
	list domain_lists 'first.txt'

config rule 'second'
	option name 'second'
	list domain_lists 'second.txt'
`
	if err := os.WriteFile(configFile, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFromUCI(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Rules) != 2 || cfg.Rules[0].ID != "first" || cfg.Rules[1].ID != "second" {
		t.Fatalf("UCI rule order was not preserved: %#v", cfg.Rules)
	}
}

func TestLocalResolversPrecedeConfiguredUpstreams(t *testing.T) {
	dir := t.TempDir()
	resolvPath := filepath.Join(dir, "resolv.conf")
	if err := os.WriteFile(resolvPath, []byte("nameserver 192.0.2.53\nnameserver 192.0.2.54\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.LocalResolvFile = resolvPath
	cfg.UpstreamDNS = []UpstreamDNS{
		{Name: "second", Address: "192.0.2.55", Protocol: "udp", Timeout: 5},
		{Name: "first", Address: "192.0.2.56", Protocol: "udp", Timeout: 5},
	}
	path := filepath.Join(dir, "updns")
	if err := SaveToUCI(cfg, path); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadFromUCI(path)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, upstream := range loaded.UpstreamDNS {
		names = append(names, upstream.Name)
	}
	want := []string{"local-resolv-1", "local-resolv-2", "second", "first"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("got upstream order %v, want %v", names, want)
	}
}

func TestLoadLocalResolversAddsEveryNameserver(t *testing.T) {
	dir := t.TempDir()
	resolvFile := filepath.Join(dir, "resolv.conf")
	if err := os.WriteFile(resolvFile, []byte("# generated\nnameserver 192.0.2.53\nsearch example.test\nnameserver 2001:db8::53\n"), 0600); err != nil {
		t.Fatal(err)
	}
	configFile := filepath.Join(dir, "updns")
	content := "config updns 'general'\noption use_local_resolv '1'\noption local_resolv_file '" + resolvFile + "'\n"
	if err := os.WriteFile(configFile, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFromUCI(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.UpstreamDNS) != 2 {
		t.Fatalf("expected only the two local resolvers, got %#v", cfg.UpstreamDNS)
	}
	for _, expected := range []struct {
		name    string
		address string
	}{
		{name: "local-resolv-1", address: "192.0.2.53"},
		{name: "local-resolv-2", address: "2001:db8::53"},
	} {
		found := false
		for _, upstream := range cfg.UpstreamDNS {
			if upstream.Name == expected.name && upstream.Address == expected.address && upstream.Protocol == "udp" {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("local resolver %q (%s) was not added: %#v", expected.name, expected.address, cfg.UpstreamDNS)
		}
	}
}

func TestLoadRulesParsesDomainMatchFallback(t *testing.T) {
	configFile := filepath.Join(t.TempDir(), "updns")
	content := `config updns 'general'
option use_local_resolv '0'

config rule 'fallback'
	option name 'fallback'
	option domain_match '0'
	list upstreams 'google_doh'
`
	if err := os.WriteFile(configFile, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFromUCI(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Rules) != 1 || !cfg.Rules[0].IgnoreDomainMatch {
		t.Fatalf("ignore-domain-match rule was not loaded: %#v", cfg.Rules)
	}
}

func TestRuleECSConfiguration(t *testing.T) {
	for _, tt := range []struct {
		input, want string
		valid       bool
	}{
		{"", "", true},
		{"203.0.113.42/24", "203.0.113.0/24", true},
		{"2001:db8::1234/64", "2001:db8::/64", true},
		{"0.0.0.0/0", "0.0.0.0/0", true},
		{"192.0.2.1", "", false},
		{"192.0.2.1/33", "", false},
		{"192.0.2.1/01", "", false},
		{"192.0.2.1/+24", "", false},
		{"2001:db8::/129", "", false},
		{"2001:db8::/064", "", false},
		{"::192.000.2.1/96", "", false},
		{"::ffff:192.0.2.1/128", "", false},
	} {
		t.Run(tt.input, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "updns")
			content := "config updns 'general'\noption use_local_resolv '0'\nconfig rule 'test'\noption ecs '" + tt.input + "'\n"
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadFromUCI(path)
			if !tt.valid {
				if err == nil || !strings.Contains(err.Error(), "ECS") {
					t.Fatalf("invalid ECS error = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if cfg.Rules[0].ECS != nil {
				got = cfg.Rules[0].ECS.String()
			}
			if got != tt.want {
				t.Fatalf("ECS = %q, want %q", got, tt.want)
			}
			if err := SaveToUCI(cfg, path); err != nil {
				t.Fatal(err)
			}
			again, err := LoadFromUCI(path)
			if err != nil {
				t.Fatal(err)
			}
			if (again.Rules[0].ECS == nil) != (cfg.Rules[0].ECS == nil) || (again.Rules[0].ECS != nil && *again.Rules[0].ECS != *cfg.Rules[0].ECS) {
				t.Fatalf("ECS changed during round trip")
			}
		})
	}
}

func TestLoadRulesIgnoresLegacyIgnoreDomainMatch(t *testing.T) {
	configFile := filepath.Join(t.TempDir(), "updns")
	content := `config updns 'general'
option use_local_resolv '0'

config rule 'legacy'
	option ignore_domain_match '1'
`
	if err := os.WriteFile(configFile, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFromUCI(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Rules) != 1 || cfg.Rules[0].IgnoreDomainMatch {
		t.Fatalf("legacy ignore_domain_match must not affect the rule: %#v", cfg.Rules)
	}
}

func TestLoadUCIRejectsMultipleIgnoreDomainMatchFallbacks(t *testing.T) {
	configFile := filepath.Join(t.TempDir(), "updns")
	content := `config updns 'general'
option use_local_resolv '0'

config rule 'fallback1'
option domain_match '0'

config rule 'fallback2'
option domain_match '0'
`
	if err := os.WriteFile(configFile, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFromUCI(configFile); err == nil {
		t.Fatal("expected multiple fallback rules to be rejected")
	}
}

func TestLoadUCIRejectsDuplicateDomainListNames(t *testing.T) {
	configFile := filepath.Join(t.TempDir(), "updns")
	content := `config updns 'general'
option use_local_resolv '0'

config domainlist 'first'
option name 'same'
option file 'first.txt'

config domainlist 'second'
option name 'same'
option file 'second.txt'
`
	if err := os.WriteFile(configFile, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFromUCI(configFile); err == nil {
		t.Fatal("expected duplicate domain-list names to be rejected")
	}
}

func TestSaveToUCIIncludesUpstreamName(t *testing.T) {
	configFile := filepath.Join(t.TempDir(), "updns")
	cfg := DefaultConfig()
	cfg.UpstreamDNS = []UpstreamDNS{
		{Name: "google_doh", Address: "https://dns.google/dns-query", Protocol: "doh", Timeout: 5},
	}
	if err := SaveToUCI(cfg, configFile); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `option name "google_doh"`) {
		t.Fatalf("saved UCI config is missing the upstream name: %s", data)
	}
	if strings.Contains(string(data), "priority") {
		t.Fatalf("saved UCI config must not serialize rule priorities: %s", data)
	}
}

func TestSaveToUCISerializesDomainListNamesAndFallback(t *testing.T) {
	configFile := filepath.Join(t.TempDir(), "updns")
	cfg := DefaultConfig()
	cfg.DomainLists = []DomainList{{Name: "custom-name", File: "/etc/updns/domainlists/list.txt"}}
	cfg.Rules = []Rule{{ID: "fallback", IgnoreDomainMatch: true, Upstreams: []string{"google_doh"}}}
	if err := SaveToUCI(cfg, configFile); err != nil {
		t.Fatal(err)
	}

	loaded, err := LoadFromUCI(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.DomainLists) != 1 || loaded.DomainLists[0] != cfg.DomainLists[0] {
		t.Fatalf("domain-list identity was not serialized: %#v", loaded.DomainLists)
	}
	if len(loaded.Rules) != 1 || !loaded.Rules[0].IgnoreDomainMatch {
		t.Fatalf("fallback rule was not serialized: %#v", loaded.Rules)
	}
}

func TestSaveToUCISerializesUpstreamIPOptionAndPositiveFallback(t *testing.T) {
	configFile := filepath.Join(t.TempDir(), "updns")
	cfg := DefaultConfig()
	cfg.Rules = []Rule{{
		ID:                "fallback",
		IgnoreDomainMatch: true,
		AddUpstreamIPs:    true,
		IPv4NFTSets:       []string{"inet/fw4/example"},
		Upstreams:         []string{"google_doh"},
	}}
	if err := SaveToUCI(cfg, configFile); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "ignore_domain_match") ||
		!strings.Contains(string(data), `option domain_match "0"`) ||
		!strings.Contains(string(data), `option add_upstream_ips "1"`) {
		t.Fatalf("fallback or upstream-IP options were not serialized with positive names: %s", data)
	}
	loaded, err := LoadFromUCI(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Rules) != 1 || !loaded.Rules[0].IgnoreDomainMatch || !loaded.Rules[0].AddUpstreamIPs {
		t.Fatalf("new options did not round-trip: %#v", loaded.Rules)
	}
}

func TestLoadUCIRejectsMalformedBoolean(t *testing.T) {
	configFile := filepath.Join(t.TempDir(), "updns")
	if err := os.WriteFile(configFile, []byte("config updns 'general'\noption use_local_resolv 'sometimes'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFromUCI(configFile); err == nil {
		t.Fatal("expected invalid boolean to fail")
	}
}
