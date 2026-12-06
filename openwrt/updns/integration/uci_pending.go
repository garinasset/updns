package integration

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type pendingScope struct {
	sections map[string]UCISection
	targets  map[string]map[string]bool
	local    bool
	enabled  bool
}

func newPendingScope(sections []UCISection, changes []Mutation, previous Ownership, enabled bool, port int) pendingScope {
	scope := pendingScope{
		sections: make(map[string]UCISection), targets: make(map[string]map[string]bool),
		local: enabled && port == 53, enabled: enabled,
	}
	resolve := make(map[string]string)
	for _, section := range sections {
		raw := section.RawName
		if raw == "" {
			raw = section.Name
		}
		if raw == "" && section.Type == "dnsmasq" {
			raw = "@dnsmasq[0]"
		}
		scope.sections[raw] = section
		ref := section.Name
		if ref == "" && section.Type == "dnsmasq" {
			ref = "@dnsmasq[0]"
		}
		resolve[ref] = raw
	}
	add := func(section, option string) {
		raw := resolve[section]
		if raw == "" {
			raw = section
		}
		if scope.targets[raw] == nil {
			scope.targets[raw] = make(map[string]bool)
		}
		scope.targets[raw][option] = true
	}
	for _, change := range changes {
		add(change.Section, change.Option)
	}
	for _, section := range sections {
		if section.Type == "dnsmasq" {
			ref := section.Name
			if ref == "" {
				ref = "@dnsmasq[0]"
			}
			if enabled {
				add(ref, "port")
			}
			if enabled && port == 153 || previous.Server != nil && previous.DNSMasqID == ref {
				add(ref, "server")
			}
		}
		if section.Type == "dhcp" && previous.DHCP[section.Name] != nil {
			add(section.Name, "dhcp_option")
		}
	}
	return scope
}

func (u UCITransaction) sessionDeltaPaths() (map[string]bool, error) {
	paths := make(map[string]bool)
	if u.SessionDeltaDir == "" {
		return paths, nil
	}
	entries, err := os.ReadDir(u.SessionDeltaDir)
	if errors.Is(err, os.ErrNotExist) {
		return paths, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read UCI sessions: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "uci-") {
			continue
		}
		path := filepath.Join(u.SessionDeltaDir, entry.Name(), u.packageName())
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect pending DHCP changes: %w", err)
		}
		if !info.Mode().IsRegular() {
			return nil, errors.New("invalid pending DHCP changes file")
		}
		paths[path] = true
	}
	return paths, nil
}

func (u UCITransaction) CheckPending(scope pendingScope, exclude string) error {
	paths, err := u.sessionDeltaPaths()
	if err != nil {
		return err
	}
	paths[filepath.Join(u.GlobalDeltaDir, u.packageName())] = true
	for path := range paths {
		if path == exclude {
			continue
		}
		file, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read pending DHCP changes: %w", err)
		}
		conflict, scanErr := pendingConflict(file, u.packageName(), scope)
		closeErr := file.Close()
		if scanErr != nil || closeErr != nil {
			return errors.Join(scanErr, closeErr)
		}
		if conflict {
			return fmt.Errorf("%w: pending DHCP changes conflict with integration", errNoTakeover)
		}
	}
	return nil
}

func pendingConflict(file *os.File, pkg string, scope pendingScope) (bool, error) {
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 4096), 1024*1024)
	types := make(map[string]string)
	for name, section := range scope.sections {
		types[name] = section.Type
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		op := byte(0)
		if strings.ContainsRune("+-@^|~", rune(line[0])) {
			op, line = line[0], line[1:]
		}
		key, value, hasValue := strings.Cut(line, "=")
		parts := strings.Split(key, ".")
		if len(parts) < 2 || len(parts) > 3 || parts[0] != pkg || !uciName(parts[1]) ||
			len(parts) == 3 && !uciName(parts[2]) {
			return true, nil
		}
		section := parts[1]
		kind := types[section]
		if len(parts) == 2 {
			if (op == '+' || op == 0) && hasValue && len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'' {
				kind = value[1 : len(value)-1]
				types[section] = kind
			}
			if kind == "" || scope.targets[section] != nil || kind == "dnsmasq" && scope.enabled || kind == "dhcp" && scope.local {
				return true, nil
			}
			if op == '@' && hasValue && len(value) >= 2 && scope.targets[value[1:len(value)-1]] != nil {
				return true, nil
			}
			if scope.local {
				current := scope.sections[section]
				if _, ok := current.Options["dhcp_option"]; ok {
					return true, nil
				}
				if _, ok := current.Options["dhcp_option_force"]; ok {
					return true, nil
				}
			}
			continue
		}
		option := parts[2]
		if scope.targets[section][option] {
			return true, nil
		}
		if kind == "" {
			return true, nil
		}
		if kind == "dhcp" && option == "dhcpv4" && (scope.local || hasValue && value == "'relay'") {
			return true, nil
		}
		if scope.local {
			if option == "dhcp_option" || option == "dhcp_option_force" {
				return true, nil
			}
			if kind == "dhcp" && (option == "interface" || option == "ignore" || option == "networkid" || option == "instance") {
				return true, nil
			}
		}
	}
	return false, scanner.Err()
}
