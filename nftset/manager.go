package nftset

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os/exec"
	"strings"
)

// NFTSetManager handles operations with nftables sets.
type NFTSetManager struct {
	enabled bool
}

type nftSet struct {
	Family string   `json:"family"`
	Table  string   `json:"table"`
	Name   string   `json:"name"`
	Elem   []string `json:"elem,omitempty"`
}

// NewNFTSetManager creates a new nftset manager.
func NewNFTSetManager() *NFTSetManager {
	return &NFTSetManager{enabled: true}
}

func runNFT(operation, object string, set nftSet) ([]byte, error) {
	request := struct {
		NFTables []map[string]map[string]nftSet `json:"nftables"`
	}{
		NFTables: []map[string]map[string]nftSet{{operation: {object: set}}},
	}
	input, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("encode nftables request: %w", err)
	}

	cmd := exec.Command("nft", "-j", "-f", "-")
	cmd.Stdin = bytes.NewReader(input)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("nft %s %s: %w: %s", operation, object, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func setForReference(reference string) (nftSet, error) {
	family, table, name, err := parseSetReference(reference)
	if err != nil {
		return nftSet{}, err
	}
	return nftSet{Family: family, Table: table, Name: name}, nil
}

// AddIPToSet adds an IP address to an nftables set.
func (m *NFTSetManager) AddIPToSet(ip string, setName string) error {
	return m.AddIPsToSet([]string{ip}, setName)
}

// AddIPsToSet adds multiple IP addresses to an nftables set.
func (m *NFTSetManager) AddIPsToSet(ips []string, setName string) error {
	if !m.enabled || len(ips) == 0 {
		return nil
	}
	for _, ip := range ips {
		if net.ParseIP(ip) == nil {
			return fmt.Errorf("invalid IP address: %s", ip)
		}
	}

	set, err := setForReference(setName)
	if err != nil {
		return err
	}
	set.Elem = ips
	if _, err := runNFT("add", "element", set); err != nil {
		return fmt.Errorf("failed to add IPs to nftset %s: %w", setName, err)
	}
	return nil
}

// RemoveIPFromSet removes an IP address from an nftables set.
func (m *NFTSetManager) RemoveIPFromSet(ip string, setName string) error {
	if !m.enabled {
		return nil
	}
	if net.ParseIP(ip) == nil {
		return fmt.Errorf("invalid IP address: %s", ip)
	}
	set, err := setForReference(setName)
	if err != nil {
		return err
	}
	set.Elem = []string{ip}
	if _, err := runNFT("delete", "element", set); err != nil {
		return fmt.Errorf("failed to remove %s from nftset %s: %w", ip, setName, err)
	}
	return nil
}

// FlushSet removes all entries from an nftables set.
func (m *NFTSetManager) FlushSet(setName string) error {
	if !m.enabled {
		return nil
	}
	set, err := setForReference(setName)
	if err != nil {
		return err
	}
	if _, err := runNFT("flush", "set", set); err != nil {
		return fmt.Errorf("failed to flush nftset %s: %w", setName, err)
	}
	return nil
}

// GetSetContents returns the current IP addresses in an nftables set.
func (m *NFTSetManager) GetSetContents(setName string) ([]string, error) {
	if !m.enabled {
		return []string{}, nil
	}
	set, err := setForReference(setName)
	if err != nil {
		return nil, err
	}
	output, err := runNFT("list", "set", set)
	if err != nil {
		return nil, fmt.Errorf("failed to list nftset %s: %w", setName, err)
	}
	ips, err := parseSetElements(output, set)
	if err != nil {
		return nil, fmt.Errorf("failed to parse nftset %s: %w", setName, err)
	}
	return ips, nil
}

func parseSetReference(reference string) (family, table, name string, err error) {
	parts := strings.Split(reference, "/")
	switch len(parts) {
	case 1:
		if parts[0] == "" {
			return "", "", "", fmt.Errorf("nftables set name must not be empty")
		}
		return "inet", "fw4", parts[0], nil
	case 3:
		if parts[0] == "" || parts[1] == "" || parts[2] == "" {
			return "", "", "", fmt.Errorf("invalid nftables set reference %q; expected family/table/set", reference)
		}
		return parts[0], parts[1], parts[2], nil
	default:
		return "", "", "", fmt.Errorf("invalid nftables set reference %q; expected set or family/table/set", reference)
	}
}

func parseSetElements(output []byte, expected nftSet) ([]string, error) {
	var response struct {
		NFTables []struct {
			Set *struct {
				Family string          `json:"family"`
				Table  string          `json:"table"`
				Name   string          `json:"name"`
				Elem   json.RawMessage `json:"elem"`
			} `json:"set"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(output, &response); err != nil {
		return nil, err
	}
	if response.NFTables == nil {
		return nil, fmt.Errorf("missing nftables array")
	}
	for _, item := range response.NFTables {
		set := item.Set
		if set == nil || set.Family != expected.Family || set.Table != expected.Table || set.Name != expected.Name {
			continue
		}
		var ips []string
		if len(set.Elem) == 0 {
			return ips, nil
		}
		var elements []json.RawMessage
		if set.Elem[0] == '[' {
			if err := json.Unmarshal(set.Elem, &elements); err != nil {
				return nil, err
			}
		} else {
			elements = []json.RawMessage{set.Elem}
		}
		for _, element := range elements {
			var value string
			if err := json.Unmarshal(element, &value); err != nil {
				var wrapper struct {
					Elem struct {
						Val json.RawMessage `json:"val"`
					} `json:"elem"`
				}
				if err := json.Unmarshal(element, &wrapper); err != nil {
					return nil, fmt.Errorf("invalid nftables element: %w", err)
				}
				if len(wrapper.Elem.Val) == 0 || json.Unmarshal(wrapper.Elem.Val, &value) != nil {
					continue
				}
			}
			if ip := net.ParseIP(value); ip != nil {
				ips = append(ips, ip.String())
			}
		}
		return ips, nil
	}
	return nil, fmt.Errorf("requested set missing from nftables response")
}

// SetEnabled enables or disables nftset operations.
func (m *NFTSetManager) SetEnabled(enabled bool) {
	m.enabled = enabled
}

// IsEnabled returns whether nftset operations are enabled.
func (m *NFTSetManager) IsEnabled() bool {
	return m.enabled
}
