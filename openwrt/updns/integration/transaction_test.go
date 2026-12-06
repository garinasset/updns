package integration

import (
	"reflect"
	"strings"
	"testing"
)

func TestMutationsOnlyIncludeChangedManagedOptions(t *testing.T) {
	port := "0"
	before := Snapshot{
		DNSMasq: []DNSMasq{{ID: "@dnsmasq[0]", Port: &port, Servers: []string{"9.9.9.9"}}},
		DHCP:    []DHCPNetwork{{ID: "lan", Options: []string{"3,192.168.1.1"}}},
	}
	after := Snapshot{
		DNSMasq: []DNSMasq{{ID: "@dnsmasq[0]", Servers: []string{"9.9.9.9", "127.0.0.1#153"}}},
		DHCP:    []DHCPNetwork{{ID: "lan", Options: []string{"3,192.168.1.1"}}},
	}
	got, err := Mutations(before, after)
	if err != nil {
		t.Fatal(err)
	}
	want := []Mutation{
		{Section: "@dnsmasq[0]", Option: "port", Before: &Value{Kind: "option", Values: []string{"0"}}},
		{Section: "@dnsmasq[0]", Option: "server", Before: &Value{Kind: "list", Values: []string{"9.9.9.9"}}, After: &Value{Kind: "list", Values: []string{"9.9.9.9", "127.0.0.1#153"}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	after.DHCP[0].ID = "other"
	if _, err := Mutations(before, after); err == nil {
		t.Fatal("accepted changed section identity")
	}
}

func TestRollbackDoesNotOverwriteExternalChange(t *testing.T) {
	before := &Value{Kind: "list", Values: []string{"9.9.9.9"}}
	after := &Value{Kind: "list", Values: []string{"9.9.9.9", "127.0.0.1#153"}}
	change := Mutation{Section: "@dnsmasq[0]", Option: "server", Before: before, After: after}
	sections := []UCISection{{Type: "dnsmasq", Options: map[string]Value{"server": *after}}}
	reverse, err := rollbackMutations(sections, []Mutation{change})
	if err != nil || len(reverse) != 1 {
		t.Fatalf("expected rollback: %#v %v", reverse, err)
	}
	sections[0].Options["server"] = Value{Kind: "list", Values: []string{"8.8.8.8", "127.0.0.1#153"}}
	if _, err := rollbackMutations(sections, []Mutation{change}); err == nil || !strings.Contains(err.Error(), "externally") {
		t.Fatalf("external change was not rejected: %v", err)
	}
	sections[0].Options["server"] = *before
	reverse, err = rollbackMutations(sections, []Mutation{change})
	if err != nil || len(reverse) != 0 {
		t.Fatalf("already rolled back: %#v %v", reverse, err)
	}
}
