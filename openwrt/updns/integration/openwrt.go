package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/garinasset/updns/config"
	"github.com/garinasset/updns/server"
	"golang.org/x/sys/unix"
)

const (
	ownershipPath = "/etc/updns/integration.json"
	lockPath      = "/var/lock/updns-integration.lock"
)

// CheckStart prevents a direct start from racing a dnsmasq still configured
// to use port 53. Reload coordinates the required dnsmasq change first.
func CheckStart(configPath string) (err error) {
	enabled, port, err := config.LoadGeneralState(configPath)
	if err != nil || !enabled || port != 53 {
		return err
	}
	store := &openWrtStore{}
	defer func() {
		if cleanupErr := store.close(); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove private UCI staging: %w", cleanupErr))
		}
	}()
	snapshot, sections, _, err := store.Snapshot(false)
	if errors.Is(err, errNoTakeover) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(snapshot.DNSMasq) != 1 || snapshot.DNSMasq[0].Port == nil || *snapshot.DNSMasq[0].Port != "0" {
		previous, err := ReadOwnership(ownershipPath)
		if err != nil {
			return err
		}
		if err := store.CheckPending(sections, nil, previous, true, 53); errors.Is(err, errNoTakeover) {
			return nil
		} else if err != nil {
			return err
		}
		return errors.New("dnsmasq DNS must be disabled before starting updns on port 53; apply the configuration with reload")
	}
	return nil
}

func command(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	output, err := boundedCommand(ctx, name, args...)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%s timed out: %w", name, ctx.Err())
		}
		return nil, fmt.Errorf("%s: %w: %s", name, err, output)
	}
	return output, nil
}

func boundedCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	if errors.Is(err, exec.ErrWaitDelay) {
		if killErr := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); killErr != nil && !errors.Is(killErr, syscall.ESRCH) {
			return output, errors.Join(err, fmt.Errorf("terminate command process group: %w", killErr))
		}
	}
	return output, err
}

type openWrtStore struct {
	delta        string
	pendingCheck func(string) error
}

func (s *openWrtStore) close() error {
	if s.delta == "" {
		return nil
	}
	err := os.RemoveAll(s.delta)
	s.delta = ""
	return err
}

func (s *openWrtStore) transaction() UCITransaction {
	return UCITransaction{ConfigDir: "/etc/config", DeltaDir: s.delta,
		GlobalDeltaDir: "/tmp/.uci", SessionDeltaDir: "/var/run/rpcd", Program: "/sbin/uci"}
}

func (s *openWrtStore) Snapshot(needDHCP bool) (Snapshot, []UCISection, [32]byte, error) {
	if err := s.close(); err != nil {
		return Snapshot{}, nil, [32]byte{}, err
	}
	var err error
	s.delta, err = os.MkdirTemp("/tmp", "updns-uci-")
	if err != nil {
		return Snapshot{}, nil, [32]byte{}, err
	}
	sections, hash, err := s.transaction().Export()
	if err != nil {
		return Snapshot{}, nil, [32]byte{}, err
	}
	snapshot, err := SnapshotUCI(sections, interfaceIPv4, needDHCP)
	return snapshot, sections, hash, err
}

func (s *openWrtStore) Commit(changes []Mutation, hash [32]byte) error {
	if s.delta == "" {
		return errors.New("missing private UCI staging directory")
	}
	return s.transaction().Commit(changes, hash, s.pendingCheck)
}

func (s *openWrtStore) CheckPending(sections []UCISection, changes []Mutation, previous Ownership, enabled bool, port int) error {
	scope := newPendingScope(sections, changes, previous, enabled, port)
	s.pendingCheck = func(exclude string) error {
		return s.transaction().CheckPending(scope, exclude)
	}
	return s.pendingCheck("")
}

func interfaceIPv4(name string) (string, error) {
	output, err := command("/bin/ubus", "call", "network.interface."+name, "status")
	if err != nil {
		return "", err
	}
	var status struct {
		Up        bool   `json:"up"`
		Proto     string `json:"proto"`
		Addresses []struct {
			Address string `json:"address"`
		} `json:"ipv4-address"`
	}
	if err := json.Unmarshal(output, &status); err != nil {
		return "", fmt.Errorf("decode interface status: %w", err)
	}
	if !status.Up {
		return "", errors.New("network interface is not up")
	}
	if status.Proto != "static" {
		return "", errors.New("dnsmasq DHCP requires a static network interface")
	}
	var result string
	for _, entry := range status.Addresses {
		address, err := netip.ParseAddr(entry.Address)
		if err != nil || !address.Is4() || !address.IsGlobalUnicast() || address.IsLoopback() {
			continue
		}
		if result != "" && result != address.String() {
			return "", errors.New("network interface has multiple IPv4 addresses")
		}
		result = address.String()
	}
	if result == "" {
		return "", errors.New("network interface has no usable IPv4 address")
	}
	return result, nil
}

type openWrtServices struct{}

func (openWrtServices) StopUpDNS() error {
	if _, err := command("/etc/init.d/updns", "stop"); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, err := server.RunningServiceStatusWithin(false, time.Second)
		if err != nil && server.ControlSocketUnavailable(err) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("updns did not stop")
}

func (openWrtServices) StartUpDNS(port int) error {
	if err := checkPortAvailable(port); err != nil {
		return err
	}
	if _, err := command("/etc/init.d/updns", "start"); err != nil {
		return err
	}
	deadline := time.Now().Add(8 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		status, err := server.RunningServiceStatusWithin(false, time.Second)
		if err == nil && status.Port == port {
			return nil
		}
		if err != nil {
			last = err
		} else {
			last = fmt.Errorf("updns is listening on %d instead of %d", status.Port, port)
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("updns did not become ready: %w", last)
}

func checkPortAvailable(port int) error {
	address := fmt.Sprintf(":%d", port)
	udp, err := net.ListenPacket("udp", address)
	if err != nil {
		return fmt.Errorf("cannot bind UDP port %d: %w", port, err)
	}
	defer udp.Close()
	tcp, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("cannot bind TCP port %d: %w", port, err)
	}
	return tcp.Close()
}

func (openWrtServices) RestartDNSMasq() error {
	if _, err := command("/etc/init.d/dnsmasq", "restart"); err != nil {
		return err
	}
	deadline := time.Now().Add(8 * time.Second)
	var last error
	var lastPID int
	var stableSince time.Time
	for time.Now().Before(deadline) {
		pid, err := servicePID("dnsmasq")
		if err == nil && pid != 0 {
			if pid != lastPID {
				lastPID, stableSince = pid, time.Now()
			} else if time.Since(stableSince) >= time.Second {
				return nil
			}
		} else {
			lastPID = 0
		}
		if err != nil {
			last = err
		}
		time.Sleep(200 * time.Millisecond)
	}
	if last != nil {
		return fmt.Errorf("dnsmasq did not become ready: %w", last)
	}
	return errors.New("dnsmasq did not become ready")
}

func servicePID(name string) (int, error) {
	query, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		return 0, err
	}
	output, err := command("/bin/ubus", "call", "service", "list", string(query))
	if err != nil {
		return 0, err
	}
	var data map[string]struct {
		Instances map[string]struct {
			Running bool `json:"running"`
			PID     int  `json:"pid"`
		} `json:"instances"`
	}
	if err := json.Unmarshal(output, &data); err != nil {
		return 0, fmt.Errorf("decode %s service status: %w", name, err)
	}
	instances := data[name].Instances
	if len(instances) == 0 {
		return 0, nil
	}
	if len(instances) != 1 {
		return 0, fmt.Errorf("%s has multiple service instances", name)
	}
	for _, instance := range instances {
		if !instance.Running || instance.PID <= 0 {
			return 0, nil
		}
		return instance.PID, nil
	}
	return 0, nil
}

func (openWrtServices) IsEnabled() (bool, error) {
	info, err := os.Lstat("/etc/rc.d/S80updns")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode()&os.ModeSymlink != 0, nil
}

func (openWrtServices) SetEnabled(enabled bool) error {
	action := "disable"
	if enabled {
		action = "enable"
	}
	_, err := command("/etc/init.d/updns", action)
	return err
}

// Apply coordinates a single OpenWrt configuration change under a local lock.
func Apply(configPath string, upgrade bool) (err error) {
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	deadline := time.Now().Add(20 * time.Second)
	for {
		err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) || time.Now().After(deadline) {
			return fmt.Errorf("acquire integration lock: %w", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	if err := os.MkdirAll(filepath.Dir(ownershipPath), 0700); err != nil {
		return err
	}
	enabled, port, err := config.LoadGeneralState(configPath)
	if err != nil {
		return err
	}
	store := &openWrtStore{}
	defer func() {
		if cleanupErr := store.close(); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove private UCI staging: %w", cleanupErr))
		}
	}()
	c := coordinator{store: store, services: openWrtServices{}, statePath: ownershipPath}
	if upgrade {
		if err := c.apply(false, port); err != nil {
			return fmt.Errorf("clean previous integration during upgrade: %w", err)
		}
		if !enabled {
			return nil
		}
	}
	if err := c.apply(enabled, port); err != nil {
		return err
	}
	if enabled {
		pid, err := servicePID("updns")
		if err != nil {
			return err
		}
		if pid == 0 {
			return errors.New("updns stopped after integration")
		}
	}
	return nil
}
