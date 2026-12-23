package nftset

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseSetElements(t *testing.T) {
	expected := nftSet{Family: "inet", Table: "fw4", Name: "example"}
	tests := []struct {
		name    string
		output  string
		want    []string
		wantErr bool
	}{
		{
			name: "addresses and timed elements",
			output: `{"nftables":[{"metainfo":{}},{"set":{"family":"inet","table":"fw4","name":"example",` +
				`"elem":["192.0.2.1",{"elem":{"val":"2001:0db8::1","expires":5000}},` +
				`{"prefix":{"addr":"198.51.100.0","len":24}}]}}]}`,
			want: []string{"192.0.2.1", "2001:db8::1"},
		},
		{name: "empty set", output: `{"nftables":[{"set":{"family":"inet","table":"fw4","name":"example"}}]}`},
		{name: "single element", output: `{"nftables":[{"set":{"family":"inet","table":"fw4","name":"example","elem":"192.0.2.1"}}]}`, want: []string{"192.0.2.1"}},
		{name: "invalid json", output: `{`, wantErr: true},
		{name: "missing array", output: `{}`, wantErr: true},
		{name: "missing set", output: `{"nftables":[{"set":{"family":"inet","table":"fw4","name":"other"}}]}`, wantErr: true},
		{name: "invalid element", output: `{"nftables":[{"set":{"family":"inet","table":"fw4","name":"example","elem":[42]}}]}`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseSetElements([]byte(tt.output), expected)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseSetElements() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("parseSetElements() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseSetReference(t *testing.T) {
	tests := []struct {
		input              string
		family, table, set string
		wantErr            bool
	}{
		{input: "blocked_v4", family: "inet", table: "fw4", set: "blocked_v4"},
		{input: "ip/filter/blocked_v4", family: "ip", table: "filter", set: "blocked_v4"},
		{input: "inet/fw4/", wantErr: true},
		{input: "inet/fw4/a/extra", wantErr: true},
		{input: "", wantErr: true},
	}
	for _, tt := range tests {
		family, table, name, err := parseSetReference(tt.input)
		if (err != nil) != tt.wantErr {
			t.Errorf("parseSetReference(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
		} else if err == nil && (family != tt.family || table != tt.table || name != tt.set) {
			t.Errorf("parseSetReference(%q) = %s/%s/%s, want %s/%s/%s",
				tt.input, family, table, name, tt.family, tt.table, tt.set)
		}
	}
}

func TestNFTJSONCommands(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$NFT_ARGS\"\ncat > \"$NFT_INPUT\"\ncat \"$NFT_OUTPUT\"\n"
	if err := os.WriteFile(filepath.Join(dir, "nft"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NFT_ARGS", filepath.Join(dir, "args"))
	t.Setenv("NFT_INPUT", filepath.Join(dir, "input"))
	t.Setenv("NFT_OUTPUT", filepath.Join(dir, "output"))
	if err := os.WriteFile(filepath.Join(dir, "output"), []byte(
		`{"nftables":[{"set":{"family":"inet","table":"fw4","name":"test","elem":["192.0.2.1"]}}]}`), 0600); err != nil {
		t.Fatal(err)
	}

	manager := NewNFTSetManager()
	tests := []struct {
		name, operation, object, reference string
		ips                                []string
		call                               func() error
	}{
		{"add", "add", "element", "inet/fw4/test", []string{"192.0.2.1", "192.0.2.2"}, func() error {
			return manager.AddIPsToSet([]string{"192.0.2.1", "192.0.2.2"}, "inet/fw4/test")
		}},
		{"delete", "delete", "element", "inet/fw4/test", []string{"192.0.2.1"}, func() error {
			return manager.RemoveIPFromSet("192.0.2.1", "test")
		}},
		{"flush", "flush", "set", "inet/fw4/test", nil, func() error { return manager.FlushSet("test") }},
		{"list", "list", "set", "inet/fw4/test", nil, func() error {
			got, err := manager.GetSetContents("test")
			if err == nil && !reflect.DeepEqual(got, []string{"192.0.2.1"}) {
				t.Fatalf("GetSetContents() = %v", got)
			}
			return err
		}},
		{"escaped name", "flush", "set", "inet/fw4/a\"; flush ruleset", nil, func() error {
			return manager.FlushSet("inet/fw4/a\"; flush ruleset")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.call(); err != nil {
				t.Fatal(err)
			}
			args, err := os.ReadFile(filepath.Join(dir, "args"))
			if err != nil || string(args) != "-j\n-f\n-\n" {
				t.Fatalf("nft args = %q, err = %v", args, err)
			}
			input, err := os.ReadFile(filepath.Join(dir, "input"))
			if err != nil {
				t.Fatal(err)
			}
			var request struct {
				NFTables []map[string]map[string]nftSet `json:"nftables"`
			}
			if err := json.Unmarshal(input, &request); err != nil {
				t.Fatal(err)
			}
			set, err := setForReference(tt.reference)
			if err != nil {
				t.Fatal(err)
			}
			set.Elem = tt.ips
			want := []map[string]map[string]nftSet{{tt.operation: {tt.object: set}}}
			if !reflect.DeepEqual(request.NFTables, want) {
				t.Fatalf("request = %s, want %#v", input, want)
			}
		})
	}
}

func TestNFTCommandFailure(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nft"), []byte("#!/bin/sh\necho 'permission denied' >&2\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	err := NewNFTSetManager().FlushSet("test")
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("FlushSet() error = %v", err)
	}
}

func TestNFTIntegration(t *testing.T) {
	if os.Getenv("UPDNS_TEST_NFT_NAMESPACE") != "1" {
		t.Skip("requires an isolated Linux network namespace")
	}
	self, err := os.Readlink("/proc/self/ns/net")
	if err != nil {
		t.Fatal(err)
	}
	parent := os.Getenv("NFT_TEST_PARENT_NETNS")
	if parent == "" || self == parent {
		t.Fatal("refusing to alter non-isolated network namespace")
	}
	if loader := os.Getenv("NFT_TEST_LOADER"); loader != "" {
		dir := t.TempDir()
		wrapper := "#!/bin/sh\nexec \"$NFT_TEST_LOADER\" --library-path \"$NFT_TEST_LIBS\" \"$NFT_TEST_BIN\" \"$@\"\n"
		if err := os.WriteFile(filepath.Join(dir, "nft"), []byte(wrapper), 0755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	}

	table := fmt.Sprintf("updns_test_%d", os.Getpid())
	setup := fmt.Sprintf(`{"nftables":[{"add":{"table":{"family":"inet","name":%q}}},`+
		`{"add":{"set":{"family":"inet","table":%q,"name":"v4","type":"ipv4_addr","flags":["timeout"]}}},`+
		`{"add":{"set":{"family":"inet","table":%q,"name":"v6","type":"ipv6_addr"}}}]}`, table, table, table)
	cmd := exec.Command("nft", "-j", "-f", "-")
	cmd.Stdin = strings.NewReader(setup)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create test sets: %v: %s", err, output)
	}
	t.Cleanup(func() {
		input := fmt.Sprintf(`{"nftables":[{"delete":{"table":{"family":"inet","name":%q}}}]}`, table)
		cmd := exec.Command("nft", "-j", "-f", "-")
		cmd.Stdin = bytes.NewBufferString(input)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("delete test table: %v: %s", err, output)
		}
	})

	manager := NewNFTSetManager()
	v4, v6 := "inet/"+table+"/v4", "inet/"+table+"/v6"
	if err := manager.AddIPsToSet([]string{"192.0.2.1", "198.51.100.2"}, v4); err != nil {
		t.Fatal(err)
	}
	if err := manager.AddIPToSet("2001:db8::1", v6); err != nil {
		t.Fatal(err)
	}
	ips, err := manager.GetSetContents(v4)
	if err != nil || len(ips) != 2 {
		t.Fatalf("IPv4 contents = %v, error = %v", ips, err)
	}
	if err := manager.RemoveIPFromSet("192.0.2.1", v4); err != nil {
		t.Fatal(err)
	}
	ips, err = manager.GetSetContents(v4)
	if err != nil || !reflect.DeepEqual(ips, []string{"198.51.100.2"}) {
		t.Fatalf("IPv4 contents after delete = %v, error = %v", ips, err)
	}
	ips, err = manager.GetSetContents(v6)
	if err != nil || !reflect.DeepEqual(ips, []string{"2001:db8::1"}) {
		t.Fatalf("IPv6 contents = %v, error = %v", ips, err)
	}
	if err := manager.FlushSet(v6); err != nil {
		t.Fatal(err)
	}
	ips, err = manager.GetSetContents(v6)
	if err != nil || len(ips) != 0 {
		t.Fatalf("IPv6 contents after flush = %v, error = %v", ips, err)
	}
}
