package integration

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
)

// ReadOwnership reads only entries that updns has actually added.
func ReadOwnership(path string) (Ownership, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return Ownership{}, nil
	}
	if err != nil {
		return Ownership{}, err
	}
	defer f.Close()
	var owner Ownership
	dec := json.NewDecoder(io.LimitReader(f, 65537))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&owner); err != nil {
		return Ownership{}, fmt.Errorf("read integration ownership: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return Ownership{}, errors.New("invalid trailing integration ownership data")
	}
	if err := validateOwnership(owner); err != nil {
		return Ownership{}, err
	}
	return owner, nil
}

func validateOwnership(owner Ownership) error {
	if owner.DNSMasqID != "" && owner.DNSMasqID != "@dnsmasq[0]" && !uciName(owner.DNSMasqID) {
		return errors.New("invalid owned dnsmasq section")
	}
	if owner.Server != nil && owner.Server.Installed != "127.0.0.1#153" {
		return errors.New("invalid owned dnsmasq upstream")
	}
	if (owner.Server != nil || len(owner.DHCP) > 0) && owner.DNSMasqID == "" {
		return errors.New("missing owned dnsmasq identity")
	}
	for section, entry := range owner.DHCP {
		if !uciName(section) || entry == nil || !strings.HasPrefix(entry.Installed, "6,") {
			return errors.New("invalid owned DHCP option")
		}
		ip, err := netip.ParseAddr(strings.TrimPrefix(entry.Installed, "6,"))
		if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsLoopback() {
			return errors.New("invalid owned DHCP DNS address")
		}
	}
	return nil
}

// WriteOwnership atomically replaces the ownership record.
func WriteOwnership(path string, owner Ownership) error {
	if err := validateOwnership(owner); err != nil {
		return err
	}
	return writeJSON(path, owner)
}

func writeJSON(path string, value any) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".updns-ownership-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if err := json.NewEncoder(f).Encode(value); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
