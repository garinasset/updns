package integration

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestOwnershipRoundTripAndInvalidRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ownership.json")
	empty, err := ReadOwnership(path)
	if err != nil || !reflect.DeepEqual(empty, Ownership{}) {
		t.Fatalf("absent record: %#v %v", empty, err)
	}
	owner := Ownership{DNSMasqID: "@dnsmasq[0]", DHCP: map[string]*ListOwner{
		"lan": {Installed: "6,192.168.1.1"},
	}}
	if err := WriteOwnership(path, owner); err != nil {
		t.Fatal(err)
	}
	loaded, err := ReadOwnership(path)
	if err != nil || !reflect.DeepEqual(loaded, owner) {
		t.Fatalf("round trip: %#v %v", loaded, err)
	}
	for _, invalid := range []string{
		`{"dnsmasq_id":"@dnsmasq[0]","server":{"installed":"9.9.9.9"}}`,
		`{"dnsmasq_id":"@dnsmasq[0]","dhcp":{"lan":{"installed":"6,8.8.8.8,1.1.1.1"}}}`,
		`{"dnsmasq_id":"@dnsmasq[0]","port":{"original":"53","installed":"0"}}`,
		`{"dhcp":{"lan":{"installed":"6,192.168.1.1"}}}`,
	} {
		if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadOwnership(path); err == nil {
			t.Fatalf("accepted invalid record %s", invalid)
		}
	}
}
