package integration

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestBoundedCommandTerminatesDescendants(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "late")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := boundedCommand(ctx, "/bin/sh", "-c", `(sleep 1; echo late > "$1") & wait`, "test", marker)
	if err == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("expected command timeout, got %v", err)
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("command descendant survived timeout: %v", err)
	}
}

func TestUCITransactionRealIsolatedCommit(t *testing.T) {
	if os.Getenv("UPDNS_TEST_UBUS_FIXTURE") != "1" {
		t.Skip("real rpcd fixture not enabled")
	}
	file, err := os.CreateTemp("/etc/config", "updns_test_")
	if err != nil {
		t.Fatal(err)
	}
	path := file.Name()
	pkg := filepath.Base(path)
	t.Cleanup(func() {
		os.Remove(path)
		os.Remove(filepath.Join("/tmp/.uci", pkg))
	})
	if _, err := file.WriteString("config dnsmasq\n option port '0'\n list server '9.9.9.9'\nconfig dhcp 'lan'\n option interface 'lan'\n"); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	tx := UCITransaction{ConfigDir: "/etc/config", DeltaDir: t.TempDir(), GlobalDeltaDir: "/tmp/.uci",
		SessionDeltaDir: "/var/run/rpcd", Program: "/sbin/uci", Package: pkg}
	if _, err := tx.run("set", pkg+".lan.leasetime=4h"); err != nil {
		t.Fatal(err)
	}
	globalPath := filepath.Join("/tmp/.uci", pkg)
	globalBefore, err := os.ReadFile(globalPath)
	if err != nil {
		t.Fatal(err)
	}
	output, err := tx.rpc("session", "create", map[string]any{"timeout": 60})
	if err != nil {
		t.Fatal(err)
	}
	var session struct {
		ID string `json:"ubus_rpc_session"`
	}
	if err := json.Unmarshal(output, &session); err != nil || session.ID == "" {
		t.Fatal("invalid fixture session")
	}
	t.Cleanup(func() {
		if _, err := tx.rpc("session", "destroy", map[string]string{"ubus_rpc_session": session.ID}); err != nil {
			t.Error(err)
		}
	})
	if _, err := tx.rpc("session", "grant", map[string]any{"ubus_rpc_session": session.ID, "scope": "uci",
		"objects": [][]string{{pkg, "read"}, {pkg, "write"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.rpc("uci", "set", map[string]any{"ubus_rpc_session": session.ID, "config": pkg,
		"section": "lan", "values": map[string]string{"start": "100"}}); err != nil {
		t.Fatal(err)
	}
	sessionPaths, err := tx.sessionDeltaPaths()
	if err != nil || len(sessionPaths) != 1 {
		t.Fatalf("fixture session staging: %v", err)
	}
	var sessionPath string
	for path := range sessionPaths {
		sessionPath = path
	}
	sessionBefore, err := os.ReadFile(sessionPath)
	if err != nil {
		t.Fatal(err)
	}
	sections, hash, err := tx.Export()
	if err != nil {
		t.Fatal(err)
	}
	before, err := SnapshotUCI(sections, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	after, _, err := Plan(before, Ownership{}, true, 153)
	if err != nil {
		t.Fatal(err)
	}
	changes, err := Mutations(before, after)
	if err != nil {
		t.Fatal(err)
	}
	scope := newPendingScope(sections, changes, Ownership{}, true, 153)
	check := func(exclude string) error { return tx.CheckPending(scope, exclude) }
	if _, err := tx.run("set", pkg+".@dnsmasq[0].port=53"); err != nil {
		t.Fatal(err)
	}
	if err := check(""); !errors.Is(err, errNoTakeover) {
		t.Fatalf("real staged port conflict not detected: %v", err)
	}
	if _, err := tx.run("revert", pkg+".@dnsmasq[0].port"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(changes, hash, check); err != nil {
		t.Fatal(err)
	}
	globalAfter, err := os.ReadFile(globalPath)
	if err != nil || string(globalAfter) != string(globalBefore) {
		t.Fatalf("global pending changes were modified: %v", err)
	}
	sessionAfter, err := os.ReadFile(sessionPath)
	if err != nil || string(sessionAfter) != string(sessionBefore) {
		t.Fatalf("session pending changes were modified: %v", err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	committed, err := ParseExport(string(content))
	if err != nil {
		t.Fatal(err)
	}
	actual, err := SnapshotUCI(committed, nil, false)
	if err != nil || actual.DNSMasq[0].Port != nil || len(actual.DNSMasq[0].Servers) != 2 {
		t.Fatalf("managed changes not committed: %#v %v", actual, err)
	}
	if _, ok := committed[1].Options["leasetime"]; ok {
		t.Fatal("global pending change was committed")
	}
	if _, ok := committed[1].Options["start"]; ok {
		t.Fatal("session pending change was committed")
	}
}

func TestPendingDHCPConflicts(t *testing.T) {
	sections := []UCISection{
		{Type: "dnsmasq", RawName: "cfg01411c", Options: map[string]Value{}},
		{Type: "dhcp", Name: "lan", RawName: "lan", Options: map[string]Value{}},
		{Type: "host", Name: "device", RawName: "device", Options: map[string]Value{}},
	}
	for _, tc := range []struct {
		name     string
		delta    string
		port     int
		conflict bool
	}{
		{"unrelated dnsmasq option", "dhcp.cfg01411c.domainneeded='1'\n", 53, false},
		{"unrelated DHCP option", "dhcp.lan.leasetime='4h'\n", 53, false},
		{"new unrelated host", "+dhcp.cfg123456='host'\ndhcp.cfg123456.name='client'\n", 53, false},
		{"dnsmasq port", "dhcp.cfg01411c.port='0'\n", 53, true},
		{"DNS upstream", "|dhcp.cfg01411c.server='1.1.1.1'\n", 153, true},
		{"DHCP interface dependency", "dhcp.lan.interface='guest'\n", 53, true},
		{"DHCP option", "|dhcp.lan.dhcp_option='3,192.168.1.1'\n", 53, true},
		{"DHCP relay", "dhcp.lan.dhcpv4='relay'\n", 153, true},
		{"DHCP section deleted", "-dhcp.lan\n", 53, true},
		{"malformed delta", "unparseable\n", 53, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "dhcp"), []byte(tc.delta), 0600); err != nil {
				t.Fatal(err)
			}
			tx := UCITransaction{GlobalDeltaDir: dir}
			scope := newPendingScope(sections, nil, Ownership{}, true, tc.port)
			err := tx.CheckPending(scope, "")
			if errors.Is(err, errNoTakeover) != tc.conflict || err != nil && !errors.Is(err, errNoTakeover) {
				t.Fatalf("conflict=%v: %v", tc.conflict, err)
			}
		})
	}
}

func TestPendingSessionChanges(t *testing.T) {
	root := t.TempDir()
	session := filepath.Join(root, "uci-session")
	if err := os.Mkdir(session, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(session, "dhcp")
	if err := os.WriteFile(path, []byte("dhcp.cfg01411c.port='0'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	tx := UCITransaction{GlobalDeltaDir: t.TempDir(), SessionDeltaDir: root}
	scope := newPendingScope([]UCISection{{Type: "dnsmasq", RawName: "cfg01411c"}}, nil, Ownership{}, true, 53)
	if err := tx.CheckPending(scope, ""); !errors.Is(err, errNoTakeover) {
		t.Fatalf("session conflict not detected: %v", err)
	}
	if err := tx.CheckPending(scope, path); err != nil {
		t.Fatalf("private session was not excluded: %v", err)
	}
}

func TestUCITransactionRealExport(t *testing.T) {
	program, err := exec.LookPath("uci")
	if err != nil {
		t.Skip("uci CLI not available")
	}
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	deltaDir := filepath.Join(root, "delta")
	for _, path := range []string{configDir, deltaDir} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	config := "config dnsmasq\n\toption port '0'\n\tlist server '9.9.9.9'\n\n" +
		"config dhcp 'lan'\n\tlist dhcp_option '3,192.168.1.1'\n"
	if err := os.WriteFile(filepath.Join(configDir, "dhcp"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	tx := UCITransaction{ConfigDir: configDir, DeltaDir: deltaDir, GlobalDeltaDir: "/tmp/.uci", Program: program}
	sections, _, err := tx.Export()
	if err != nil {
		t.Fatal(err)
	}
	actual, err := SnapshotUCI(sections, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if actual.DNSMasq[0].Port == nil || *actual.DNSMasq[0].Port != "0" ||
		sections[0].RawName == "" || len(actual.DNSMasq[0].Servers) != 1 ||
		actual.DHCP[0].Options[0] != "3,192.168.1.1" {
		t.Fatalf("unexpected exported configuration: %#v", actual)
	}
}
