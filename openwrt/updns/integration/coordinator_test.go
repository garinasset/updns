package integration

import (
	"errors"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCheckPortAvailableReportsConflicts(t *testing.T) {
	t.Run("tcp", func(t *testing.T) {
		listener, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		if err := checkPortAvailable(listener.Addr().(*net.TCPAddr).Port); err == nil || !strings.Contains(err.Error(), "TCP port") {
			t.Fatalf("TCP conflict not reported: %v", err)
		}
	})
	t.Run("udp", func(t *testing.T) {
		listener, err := net.ListenPacket("udp", ":0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		if err := checkPortAvailable(listener.LocalAddr().(*net.UDPAddr).Port); err == nil || !strings.Contains(err.Error(), "UDP port") {
			t.Fatalf("UDP conflict not reported: %v", err)
		}
	})
}

type fakeStore struct {
	sections    []UCISection
	events      *[]string
	snapshotErr error
	pendingErr  error
}

func (s *fakeStore) Snapshot(needDHCP bool) (Snapshot, []UCISection, [32]byte, error) {
	if s.snapshotErr != nil {
		return Snapshot{}, nil, [32]byte{}, s.snapshotErr
	}
	snapshot, err := SnapshotUCI(s.sections, func(string) (string, error) {
		return "192.168.1.1", nil
	}, needDHCP)
	return snapshot, s.sections, [32]byte{}, err
}

func (s *fakeStore) CheckPending([]UCISection, []Mutation, Ownership, bool, int) error {
	return s.pendingErr
}

func TestCoordinatorPreservesOwnershipOnPendingConflict(t *testing.T) {
	var events []string
	c, store := newTestCoordinator(t, &events)
	owner := Ownership{DNSMasqID: "@dnsmasq[0]", Server: &ListOwner{Installed: "127.0.0.1#153"}}
	if err := WriteOwnership(c.statePath, owner); err != nil {
		t.Fatal(err)
	}
	store.pendingErr = errNoTakeover
	if err := c.apply(true, 53); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(events, []string{"stop", "start", "startup"}) {
		t.Fatalf("unexpected actions: %v", events)
	}
	got, err := ReadOwnership(c.statePath)
	if err != nil || !reflect.DeepEqual(got, owner) {
		t.Fatalf("ownership not preserved: %#v %v", got, err)
	}
}

func TestCoordinatorDoesNotTakeOverWhenUnavailable(t *testing.T) {
	var events []string
	c, store := newTestCoordinator(t, &events)
	owner := Ownership{DNSMasqID: "@dnsmasq[0]", Server: &ListOwner{Installed: "127.0.0.1#153"}}
	if err := WriteOwnership(c.statePath, owner); err != nil {
		t.Fatal(err)
	}
	store.snapshotErr = errNoTakeover
	if err := c.apply(false, 153); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(events, []string{"stop", "startup"}) {
		t.Fatalf("unexpected actions: %v", events)
	}
	got, err := ReadOwnership(c.statePath)
	if err != nil || !reflect.DeepEqual(got, owner) {
		t.Fatalf("ownership not preserved: %#v %v", got, err)
	}
	events = nil
	if err := c.apply(true, 53); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(events, []string{"stop", "start", "startup"}) {
		t.Fatalf("unexpected enabled actions: %v", events)
	}
}

func (s *fakeStore) Commit(changes []Mutation, _ [32]byte) error {
	if len(changes) == 0 {
		return nil
	}
	*s.events = append(*s.events, "commit")
	for _, change := range changes {
		for i := range s.sections {
			section := &s.sections[i]
			if section.Name != change.Section && !(change.Section == "@dnsmasq[0]" && section.Type == "dnsmasq") {
				continue
			}
			if change.After == nil {
				delete(section.Options, change.Option)
			} else {
				section.Options[change.Option] = *change.After
			}
		}
	}
	return nil
}

type fakeServices struct {
	events *[]string
	fail   string
}

func (s fakeServices) call(name string) error {
	*s.events = append(*s.events, name)
	if s.fail == name {
		return errors.New("injected failure")
	}
	return nil
}
func (s fakeServices) StopUpDNS() error         { return s.call("stop") }
func (s fakeServices) StartUpDNS(int) error     { return s.call("start") }
func (s fakeServices) RestartDNSMasq() error    { return s.call("dnsmasq") }
func (s fakeServices) IsEnabled() (bool, error) { return false, nil }
func (s fakeServices) SetEnabled(bool) error    { return s.call("startup") }

func newTestCoordinator(t *testing.T, events *[]string) (*coordinator, *fakeStore) {
	t.Helper()
	store := &fakeStore{events: events, sections: []UCISection{
		{Type: "dnsmasq", Options: map[string]Value{}},
		{Type: "dhcp", Name: "lan", Options: map[string]Value{
			"interface": {Kind: "option", Values: []string{"lan"}},
		}},
	}}
	dir := t.TempDir()
	return &coordinator{store: store, services: fakeServices{events: events},
		statePath: filepath.Join(dir, "state")}, store
}

func TestCoordinatorModeOrderAndCleanup(t *testing.T) {
	var events []string
	c, store := newTestCoordinator(t, &events)
	if err := c.apply(true, 53); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(events, []string{"stop", "commit", "dnsmasq", "start", "startup"}) {
		t.Fatalf("local startup order: %v", events)
	}
	events = nil
	if err := c.apply(true, 153); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(events, []string{"stop", "start", "commit", "dnsmasq", "startup"}) {
		t.Fatalf("upstream startup order: %v", events)
	}
	if _, ok := store.sections[0].Options["port"]; ok {
		t.Fatal("dnsmasq port was not removed")
	}
	if _, ok := store.sections[1].Options["dhcp_option"]; ok {
		t.Fatal("owned DHCP option was not removed")
	}
	events = nil
	if err := c.apply(false, 153); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.sections[0].Options["server"]; ok {
		t.Fatal("owned upstream was not removed")
	}
}

func TestCoordinatorRollsBackFailedStartup(t *testing.T) {
	var events []string
	c, store := newTestCoordinator(t, &events)
	c.services = fakeServices{events: &events, fail: "start"}
	err := c.apply(true, 53)
	if err == nil || !strings.Contains(err.Error(), "start updns") {
		t.Fatalf("startup failure not reported: %v", err)
	}
	if len(store.sections[0].Options) != 0 || len(store.sections[1].Options) != 1 {
		t.Fatalf("DHCP settings not rolled back: %#v", store.sections)
	}
	if !reflect.DeepEqual(events, []string{"stop", "commit", "dnsmasq", "start", "stop", "commit", "dnsmasq"}) {
		t.Fatalf("rollback order: %v", events)
	}
}
