package integration

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
)

func TestUCISnapshotSkipsIntegrationForMultiInstanceOrRelay(t *testing.T) {
	for _, text := range []string{
		"config dnsmasq\nconfig dnsmasq\n",
		"config dnsmasq\nconfig dhcp 'lan'\n option dhcpv4 'relay'\n",
	} {
		sections, err := ParseExport(text)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := SnapshotUCI(sections, nil, false); !errors.Is(err, errNoTakeover) {
			t.Fatalf("expected no-takeover result: %v", err)
		}
	}
}

func TestUCISnapshotOrdinaryConfiguration(t *testing.T) {
	sections, err := ParseExport(`package dhcp
config dnsmasq
	option port '0'
	list server '9.9.9.9'
config dhcp 'lan'
	option interface 'lan'
	option dhcpv4 'server'
	list dhcp_option '3,192.168.1.1'
config dhcp 'wan'
	option interface 'wan'
	option ignore '1'
`)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := SnapshotUCI(sections, func(iface string) (string, error) {
		if iface != "lan" {
			return "", fmt.Errorf("unexpected interface %q", iface)
		}
		return "192.168.1.1", nil
	}, true)
	if err != nil || len(snapshot.DNSMasq) != 1 || snapshot.DNSMasq[0].ID != "@dnsmasq[0]" ||
		*snapshot.DNSMasq[0].Port != "0" || !reflect.DeepEqual(snapshot.DNSMasq[0].Servers, []string{"9.9.9.9"}) ||
		len(snapshot.DHCP) != 2 || snapshot.DHCP[0].IPv4 != "192.168.1.1" || snapshot.DHCP[1].Enabled {
		t.Fatalf("snapshot: %#v %v", snapshot, err)
	}
	planned, _, err := Plan(snapshot, Ownership{}, true, 53)
	if err != nil || !reflect.DeepEqual(planned.DHCP[0].Options, []string{"3,192.168.1.1", "6,192.168.1.1"}) {
		t.Fatalf("plan: %#v %v", planned, err)
	}
}

func TestUCISnapshotRejectsUnsafeShapes(t *testing.T) {
	for _, text := range []string{
		"config dnsmasq\nconfig dhcp\n option interface 'lan'\n",
		"config dnsmasq\nconfig dhcp 'lan'\n option interface 'lan'\n option instance 'other'\n",
		"config dnsmasq\nconfig dhcp 'lan'\n option interface 'lan'\n option dhcpv4 'relay'\n",
		"config dnsmasq\n option port '0'\n option port '53'\n",
		"config dnsmasq; option port '0'\n",
	} {
		sections, err := ParseExport(text)
		if err == nil {
			_, err = SnapshotUCI(sections, func(string) (string, error) { return "192.168.1.1", nil }, true)
		}
		if err == nil {
			t.Fatalf("unsafe shape accepted: %s", text)
		}
	}
}

func TestCleanupSkipsEntriesChangedToScalar(t *testing.T) {
	sections, err := ParseExport("config dnsmasq\n option server '127.0.0.1#153'\nconfig dhcp 'lan'\n option dhcp_option '6,192.168.1.1'\n")
	if err != nil {
		t.Fatal(err)
	}
	before, err := SnapshotUCI(sections, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	owner := Ownership{DNSMasqID: "@dnsmasq[0]", Server: &ListOwner{Installed: "127.0.0.1#153"},
		DHCP: map[string]*ListOwner{"lan": {Installed: "6,192.168.1.1"}}}
	after, _, err := Plan(before, owner, false, 53)
	if err != nil {
		t.Fatal(err)
	}
	changes, err := Mutations(before, after)
	if err != nil || len(changes) != 0 {
		t.Fatalf("modified entries should be left untouched: %#v %v", changes, err)
	}
	upstream, claimed, err := Plan(before, Ownership{}, true, 153)
	if err != nil || claimed.Server != nil {
		t.Fatalf("existing scalar upstream should not be claimed: %#v %v", claimed, err)
	}
	changes, err = Mutations(before, upstream)
	if err != nil || len(changes) != 0 {
		t.Fatalf("existing scalar upstream should not be changed: %#v %v", changes, err)
	}
}

func TestUCISnapshotSkipsDisabledDHCPv4(t *testing.T) {
	sections, err := ParseExport("config dnsmasq\nconfig dhcp 'lan'\n option interface 'lan'\n option dhcpv4 'disabled'\n")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := SnapshotUCI(sections, func(string) (string, error) {
		t.Fatal("address must not be resolved for disabled DHCPv4")
		return "", nil
	}, true)
	if err != nil || len(snapshot.DHCP) != 1 || snapshot.DHCP[0].Enabled {
		t.Fatalf("snapshot: %#v %v", snapshot, err)
	}
}

func TestUCIExportEscapedQuote(t *testing.T) {
	sections, err := ParseExport("config dnsmasq\n list server 'host'\\''name'\n")
	if err != nil || sections[0].Options["server"].Values[0] != "host'name" {
		t.Fatalf("escaped value: %#v %v", sections, err)
	}
}

func TestUCISnapshotRejectsOtherDNSOptions(t *testing.T) {
	for _, text := range []string{
		"config dnsmasq\n list dhcp_option '6,9.9.9.9'\n",
		"config dnsmasq\nconfig dhcp 'lan'\n option interface 'lan'\n list dhcp_option_force '6,9.9.9.9'\n",
		"config dnsmasq\nconfig tag 'devices'\n option dhcp_option '6,9.9.9.9'\n",
	} {
		sections, err := ParseExport(text)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := SnapshotUCI(sections, func(string) (string, error) { return "192.168.1.1", nil }, true); err == nil {
			t.Fatalf("accepted DNS option outside managed scope: %s", text)
		}
	}
}

func TestUCISnapshotRejectsSharedNetworkID(t *testing.T) {
	sections, err := ParseExport(`config dnsmasq
config dhcp 'lan'
	option interface 'lan'
	option networkid 'shared'
config dhcp 'guest'
	option interface 'guest'
	option networkid 'shared'
`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SnapshotUCI(sections, func(string) (string, error) { return "192.168.1.1", nil }, true); err == nil {
		t.Fatal("accepted overlapping DHCP network tags")
	}
}
