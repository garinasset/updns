package integration

import (
	"bufio"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

var errNoTakeover = errors.New("dnsmasq integration unavailable")

type UCISection struct {
	Type    string
	Name    string
	RawName string
	Options map[string]Value
}

type Value struct {
	Kind   string
	Values []string
}

// ParseExport accepts the canonical output of "uci export"; unsupported
// constructs are rejected rather than being interpreted approximately.
func ParseExport(text string) ([]UCISection, error) {
	scanner := bufio.NewScanner(strings.NewReader(text))
	scanner.Buffer(make([]byte, 4096), 1024*1024)
	var sections []UCISection
	line := 0
	for scanner.Scan() {
		line++
		fields, err := uciWords(scanner.Text())
		if err != nil {
			return nil, fmt.Errorf("UCI line %d: %w", line, err)
		}
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "package":
			if len(fields) != 2 || len(sections) != 0 {
				return nil, fmt.Errorf("UCI line %d: malformed package", line)
			}
		case "config":
			if len(fields) < 2 || len(fields) > 3 || !uciName(fields[1]) {
				return nil, fmt.Errorf("UCI line %d: malformed section", line)
			}
			section := UCISection{Type: fields[1], Options: make(map[string]Value)}
			if len(fields) == 3 {
				if !uciName(fields[2]) {
					return nil, fmt.Errorf("UCI line %d: invalid section name", line)
				}
				section.Name = fields[2]
			}
			sections = append(sections, section)
		case "option", "list":
			if len(fields) != 3 || len(sections) == 0 || !uciName(fields[1]) {
				return nil, fmt.Errorf("UCI line %d: malformed option", line)
			}
			options := sections[len(sections)-1].Options
			value, exists := options[fields[1]]
			if fields[0] == "option" {
				if exists {
					return nil, fmt.Errorf("UCI line %d: duplicate option", line)
				}
				options[fields[1]] = Value{Kind: "option", Values: []string{fields[2]}}
			} else {
				if exists && value.Kind != "list" {
					return nil, fmt.Errorf("UCI line %d: mixed option and list", line)
				}
				value.Kind = "list"
				value.Values = append(value.Values, fields[2])
				options[fields[1]] = value
			}
		default:
			return nil, fmt.Errorf("UCI line %d: unsupported directive %q", line, fields[0])
		}
	}
	return sections, scanner.Err()
}

func uciName(value string) bool {
	if value == "" {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

func uciWords(line string) ([]string, error) {
	var words []string
	var word strings.Builder
	var quote rune
	started, escaped := false, false
	for _, c := range line {
		if escaped {
			word.WriteRune(c)
			escaped = false
			continue
		}
		if c == '\\' && quote != '\'' {
			escaped, started = true, true
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			} else {
				word.WriteRune(c)
			}
			continue
		}
		switch {
		case c == '\'' || c == '"':
			quote, started = c, true
		case c == '#' && !started:
			return words, nil
		case unicode.IsSpace(c):
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
		case c == ';':
			return nil, fmt.Errorf("combined commands are unsupported")
		default:
			started = true
			word.WriteRune(c)
		}
	}
	if quote != 0 || escaped {
		return nil, fmt.Errorf("unfinished quote or escape")
	}
	if started {
		words = append(words, word.String())
	}
	return words, nil
}

func scalar(section UCISection, name string) (string, bool, error) {
	v, ok := section.Options[name]
	if !ok {
		return "", false, nil
	}
	if v.Kind != "option" || len(v.Values) != 1 {
		return "", false, fmt.Errorf("%s.%s must be an option", section.Name, name)
	}
	return v.Values[0], true, nil
}

func list(section UCISection, name string) ([]string, error) {
	v, ok := section.Options[name]
	if !ok {
		return nil, nil
	}
	if v.Kind != "list" {
		return nil, fmt.Errorf("%s.%s must be a list", section.Name, name)
	}
	return append([]string(nil), v.Values...), nil
}

// SnapshotUCI handles a single dnsmasq and named DHCP sections. The address
// callback must return one verified router IPv4 address for an interface.
func SnapshotUCI(sections []UCISection, address func(string) (string, error), needDHCP bool) (Snapshot, error) {
	var result Snapshot
	seen := map[string]bool{}
	networkIDs := map[string]string{}
	var instances int
	for _, section := range sections {
		if section.Type == "dnsmasq" {
			instances++
		}
		if section.Type == "dhcp" {
			mode, _, err := scalar(section, "dhcpv4")
			if err != nil {
				return Snapshot{}, err
			}
			if mode == "relay" {
				return Snapshot{}, fmt.Errorf("%w: DHCP relay is configured", errNoTakeover)
			}
		}
	}
	if instances != 1 {
		return Snapshot{}, fmt.Errorf("%w: expected one dnsmasq instance", errNoTakeover)
	}
	for _, section := range sections {
		if needDHCP {
			for _, name := range []string{"dhcp_option", "dhcp_option_force"} {
				if section.Type == "dhcp" && name == "dhcp_option" {
					continue
				}
				option, ok := section.Options[name]
				if !ok {
					continue
				}
				for _, value := range option.Values {
					for _, entry := range strings.Fields(value) {
						dns, _, ambiguous := classifyDHCPOption(entry)
						if dns || ambiguous {
							return Snapshot{}, fmt.Errorf("section %s has a conflicting or ambiguous %s %q", section.Name, name, entry)
						}
					}
				}
			}
		}
		if section.Name != "" {
			if seen[section.Name] {
				return Snapshot{}, fmt.Errorf("duplicate section %s", section.Name)
			}
			seen[section.Name] = true
		}
		switch section.Type {
		case "dnsmasq":
			id := section.Name
			if id == "" {
				id = "@dnsmasq[0]"
			}
			port, present, err := scalar(section, "port")
			if err != nil {
				return Snapshot{}, err
			}
			var portValue *string
			if present {
				if _, err := strconv.Atoi(port); err != nil {
					return Snapshot{}, fmt.Errorf("invalid dnsmasq port")
				}
				portValue = &port
			}
			servers, serverErr := list(section, "server")
			if serverErr != nil {
				value := section.Options["server"]
				if value.Kind != "option" || len(value.Values) != 1 {
					return Snapshot{}, serverErr
				}
				servers = strings.Fields(value.Values[0])
			}
			result.DNSMasq = append(result.DNSMasq, DNSMasq{ID: id, Port: portValue, Servers: servers, SkipServers: serverErr != nil})
		case "dhcp":
			if section.Name == "" {
				if !needDHCP {
					continue
				}
				return Snapshot{}, fmt.Errorf("anonymous DHCP sections are not supported")
			}
			options, err := list(section, "dhcp_option")
			if err != nil && needDHCP {
				return Snapshot{}, err
			}
			if !needDHCP {
				result.DHCP = append(result.DHCP, DHCPNetwork{ID: section.Name, Options: options, SkipOptions: err != nil})
				continue
			}
			if _, exists := section.Options["instance"]; exists {
				return Snapshot{}, fmt.Errorf("DHCP %s uses unsupported instance", section.Name)
			}
			ignore, _, err := scalar(section, "ignore")
			if err != nil || ignore != "" && ignore != "0" && ignore != "1" {
				return Snapshot{}, fmt.Errorf("DHCP %s has invalid ignore", section.Name)
			}
			dhcpv4, _, err := scalar(section, "dhcpv4")
			if err != nil || dhcpv4 != "" && dhcpv4 != "server" && dhcpv4 != "disabled" {
				return Snapshot{}, fmt.Errorf("DHCP %s uses unsupported dhcpv4 mode", section.Name)
			}
			network := DHCPNetwork{ID: section.Name, Enabled: ignore != "1" && dhcpv4 != "disabled", Options: options}
			if network.Enabled && needDHCP {
				iface, exists, err := scalar(section, "interface")
				if err != nil || !exists || !uciName(iface) {
					return Snapshot{}, fmt.Errorf("DHCP %s has no unambiguous interface", section.Name)
				}
				networkID, exists, err := scalar(section, "networkid")
				if err != nil {
					return Snapshot{}, err
				}
				if !exists || networkID == "" {
					networkID = iface
				}
				if other := networkIDs[networkID]; other != "" {
					return Snapshot{}, fmt.Errorf("DHCP %s and %s share network ID %s", other, section.Name, networkID)
				}
				networkIDs[networkID] = section.Name
				network.IPv4, err = address(iface)
				if err != nil {
					return Snapshot{}, fmt.Errorf("DHCP %s interface %s: %w", section.Name, iface, err)
				}
			}
			result.DHCP = append(result.DHCP, network)
		}
	}
	return result, nil
}
