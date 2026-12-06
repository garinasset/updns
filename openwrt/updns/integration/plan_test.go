package integration

import (
	"reflect"
	"testing"
)

func TestModeTransitions(t *testing.T) {
	initialPort := "1053"
	snapshot := Snapshot{
		DNSMasq: []DNSMasq{{ID: "dns", Port: &initialPort, Servers: []string{"9.9.9.9"}}},
		DHCP:    []DHCPNetwork{{ID: "lan", Enabled: true, IPv4: "192.168.1.1"}},
	}
	local, owner, err := Plan(snapshot, Ownership{}, true, 53)
	if err != nil {
		t.Fatal(err)
	}
	if local.DNSMasq[0].Port == nil || *local.DNSMasq[0].Port != "0" ||
		!reflect.DeepEqual(local.DHCP[0].Options, []string{"6,192.168.1.1"}) ||
		owner.DHCP["lan"] == nil {
		t.Fatalf("local: %#v %#v", local, owner)
	}
	upstream, owner, err := Plan(local, owner, true, 153)
	if err != nil {
		t.Fatal(err)
	}
	if upstream.DNSMasq[0].Port != nil || len(upstream.DHCP[0].Options) != 0 ||
		!reflect.DeepEqual(upstream.DNSMasq[0].Servers, []string{"9.9.9.9", "127.0.0.1#153"}) ||
		owner.Server == nil {
		t.Fatalf("upstream: %#v %#v", upstream, owner)
	}
	custom, owner, err := Plan(upstream, owner, true, 1053)
	if err != nil {
		t.Fatal(err)
	}
	if custom.DNSMasq[0].Port != nil || !reflect.DeepEqual(custom.DNSMasq[0].Servers, []string{"9.9.9.9"}) ||
		owner.Server != nil {
		t.Fatalf("custom: %#v %#v", custom, owner)
	}
}

func TestDisablePreservesPortAndPreexistingEntries(t *testing.T) {
	port := "0"
	snapshot := Snapshot{
		DNSMasq: []DNSMasq{{ID: "dns", Port: &port, Servers: []string{"127.0.0.1#153"}}},
		DHCP:    []DHCPNetwork{{ID: "lan", Enabled: true, IPv4: "192.168.1.1", Options: []string{"6,192.168.1.1"}}},
	}
	local, owner, err := Plan(snapshot, Ownership{}, true, 53)
	if err != nil {
		t.Fatal(err)
	}
	disabled, owner, err := Plan(local, owner, false, 53)
	if err != nil {
		t.Fatal(err)
	}
	if disabled.DNSMasq[0].Port == nil || *disabled.DNSMasq[0].Port != "0" ||
		!reflect.DeepEqual(disabled.DNSMasq[0].Servers, snapshot.DNSMasq[0].Servers) ||
		!reflect.DeepEqual(disabled.DHCP[0].Options, snapshot.DHCP[0].Options) ||
		owner.Server != nil || len(owner.DHCP) != 0 {
		t.Fatalf("disabled: %#v %#v", disabled, owner)
	}
	upstream, owner, err := Plan(snapshot, Ownership{}, true, 153)
	if err != nil || owner.Server != nil || len(upstream.DNSMasq[0].Servers) != 1 {
		t.Fatalf("preexisting upstream: %#v %#v %v", upstream, owner, err)
	}
}

func TestExternalChangesAndConflictingOptions(t *testing.T) {
	snapshot := Snapshot{
		DNSMasq: []DNSMasq{{ID: "dns"}},
		DHCP:    []DHCPNetwork{{ID: "lan", Enabled: true, IPv4: "192.168.1.1"}},
	}
	local, owner, err := Plan(snapshot, Ownership{}, true, 53)
	if err != nil {
		t.Fatal(err)
	}
	local.DHCP[0].Options = []string{"6,192.168.1.2"}
	disabled, _, err := Plan(local, owner, false, 53)
	if err != nil || !reflect.DeepEqual(disabled.DHCP[0].Options, []string{"6,192.168.1.2"}) {
		t.Fatalf("external change was not preserved: %#v %v", disabled, err)
	}
	snapshot.DHCP[0].Options = []string{"6,192.168.1.2"}
	if _, _, err := Plan(snapshot, Ownership{}, true, 53); err == nil {
		t.Fatal("conflicting option was not rejected")
	}
}

func TestCleanupSkipsAmbiguousOrMissingOwnedEntries(t *testing.T) {
	snapshot := Snapshot{
		DNSMasq: []DNSMasq{{ID: "dns", Servers: []string{"127.0.0.1#153", "127.0.0.1#153"}}},
	}
	owner := Ownership{
		DNSMasqID: "dns",
		Server:    &ListOwner{Installed: "127.0.0.1#153"},
		DHCP:      map[string]*ListOwner{"removed": {Installed: "6,192.168.1.1"}},
	}
	got, next, err := Plan(snapshot, owner, false, 153)
	if err != nil || len(got.DNSMasq[0].Servers) != 2 || next.Server != nil || len(next.DHCP) != 0 {
		t.Fatalf("cleanup: %#v %#v %v", got, next, err)
	}
}

func TestCustomPortRestoresDNSMasqDefault(t *testing.T) {
	for _, tc := range []struct {
		name string
		port *string
		want *string
	}{
		{name: "absent"},
		{name: "default", port: strptr("53"), want: strptr("53")},
		{name: "zero", port: strptr("0")},
		{name: "other", port: strptr("1053")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := Snapshot{DNSMasq: []DNSMasq{{ID: "dns", Port: tc.port}}}
			got, _, err := Plan(snapshot, Ownership{}, true, 8053)
			if err != nil || !reflect.DeepEqual(got.DNSMasq[0].Port, tc.want) {
				t.Fatalf("port: %v, want %v; error: %v", got.DNSMasq[0].Port, tc.want, err)
			}
		})
	}
}

func strptr(value string) *string { return &value }
