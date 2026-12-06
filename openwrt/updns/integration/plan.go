// Package integration coordinates updns with OpenWrt's dnsmasq configuration.
package integration

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

type DNSMasq struct {
	ID          string
	Port        *string
	Servers     []string
	SkipServers bool
}

type DHCPNetwork struct {
	ID          string
	Enabled     bool
	IPv4        string
	Options     []string
	SkipOptions bool
}

type Snapshot struct {
	DNSMasq []DNSMasq
	DHCP    []DHCPNetwork
}

type Ownership struct {
	DNSMasqID string                `json:"dnsmasq_id,omitempty"`
	Server    *ListOwner            `json:"server,omitempty"`
	DHCP      map[string]*ListOwner `json:"dhcp,omitempty"`
}

type ListOwner struct {
	Installed string `json:"installed"`
}

func copyOptional(s *string) *string {
	if s == nil {
		return nil
	}
	v := *s
	return &v
}

func ClaimList(current []string, desired string) ([]string, *ListOwner) {
	if count(current, desired) != 0 {
		return slices.Clone(current), nil
	}
	return append(slices.Clone(current), desired), &ListOwner{Installed: desired}
}

func RestoreList(current []string, owner *ListOwner) []string {
	if owner == nil {
		return slices.Clone(current)
	}
	if count(current, owner.Installed) != 1 {
		return slices.Clone(current)
	}
	out := slices.Clone(current)
	i := slices.Index(out, owner.Installed)
	return slices.Delete(out, i, i+1)
}

func count(values []string, value string) int {
	n := 0
	for _, v := range values {
		if v == value {
			n++
		}
	}
	return n
}

// Plan is side-effect-free. The caller must validate section identities before
// applying the result.
func Plan(input Snapshot, previous Ownership, enabled bool, port int) (Snapshot, Ownership, error) {
	out := Snapshot{DNSMasq: slices.Clone(input.DNSMasq), DHCP: slices.Clone(input.DHCP)}
	for i := range out.DNSMasq {
		out.DNSMasq[i].Port = copyOptional(out.DNSMasq[i].Port)
		out.DNSMasq[i].Servers = slices.Clone(out.DNSMasq[i].Servers)
	}
	for i := range out.DHCP {
		out.DHCP[i].Options = slices.Clone(out.DHCP[i].Options)
	}
	fail := func(err error) (Snapshot, Ownership, error) { return Snapshot{}, Ownership{}, err }
	if !enabled && previous.DNSMasqID == "" &&
		previous.Server == nil && len(previous.DHCP) == 0 {
		return out, Ownership{}, nil
	}
	if len(out.DNSMasq) != 1 || out.DNSMasq[0].ID == "" {
		return fail(fmt.Errorf("exactly one identifiable dnsmasq instance is required"))
	}
	dnsmasq := &out.DNSMasq[0]
	if !dnsmasq.SkipServers && (previous.DNSMasqID == "" || previous.DNSMasqID == dnsmasq.ID) {
		dnsmasq.Servers = RestoreList(dnsmasq.Servers, previous.Server)
	}
	seen := make(map[string]bool)
	for i := range out.DHCP {
		network := &out.DHCP[i]
		if network.ID == "" || seen[network.ID] {
			return fail(fmt.Errorf("DHCP sections must have unique stable identities"))
		}
		seen[network.ID] = true
		if owner := previous.DHCP[network.ID]; owner != nil && !network.SkipOptions {
			network.Options = RestoreList(network.Options, owner)
		}
	}
	next := Ownership{}
	if !enabled {
		return out, next, nil
	}
	if port != 53 && port != 153 {
		if dnsmasq.Port != nil {
			currentPort, err := strconv.Atoi(*dnsmasq.Port)
			if err != nil {
				return fail(fmt.Errorf("invalid dnsmasq port: %w", err))
			}
			if currentPort != 53 {
				dnsmasq.Port = nil
			}
		}
		return out, next, nil
	}
	if port == 153 {
		if dnsmasq.SkipServers {
			if !slices.Contains(dnsmasq.Servers, "127.0.0.1#153") {
				return fail(fmt.Errorf("dnsmasq server is not a list"))
			}
			dnsmasq.Port = nil
			return out, next, nil
		}
		dnsmasq.Port = nil
		dnsmasq.Servers, next.Server = ClaimList(dnsmasq.Servers, "127.0.0.1#153")
		if next.Server != nil {
			next.DNSMasqID = dnsmasq.ID
		}
		return out, next, nil
	}
	zero := "0"
	dnsmasq.Port = &zero
	next.DHCP = make(map[string]*ListOwner)
	for i := range out.DHCP {
		network := &out.DHCP[i]
		if !network.Enabled {
			continue
		}
		ip, err := netip.ParseAddr(network.IPv4)
		if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsLoopback() {
			return fail(fmt.Errorf("DHCP %s has no unambiguous usable IPv4 address", network.ID))
		}
		desired := "6," + ip.String()
		for _, option := range network.Options {
			dns, tagged, ambiguous := classifyDHCPOption(option)
			if ambiguous || dns && (tagged || option != desired) {
				return fail(fmt.Errorf("DHCP %s has conflicting or ambiguous DNS option %q", network.ID, option))
			}
		}
		var owner *ListOwner
		network.Options, owner = ClaimList(network.Options, desired)
		if owner != nil {
			next.DHCP[network.ID] = owner
		}
	}
	if len(next.DHCP) != 0 {
		next.DNSMasqID = dnsmasq.ID
	} else {
		next.DHCP = nil
	}
	return out, next, nil
}

func classifyDHCPOption(option string) (dns, tagged, ambiguous bool) {
	fields := strings.Split(option, ",")
	i := 0
	for i < len(fields) && (strings.HasPrefix(fields[i], "tag:") || strings.HasPrefix(fields[i], "net:")) {
		tagged = true
		i++
	}
	if i == len(fields) || strings.TrimSpace(fields[i]) != fields[i] || fields[i] == "" {
		return false, tagged, true
	}
	key := strings.ToLower(fields[i])
	if strings.HasPrefix(key, "option:") {
		name := strings.TrimPrefix(key, "option:")
		switch name {
		case "dns-server", "domain-name-server":
			return true, tagged, false
		default:
			// Named options can be aliases; fail closed rather than guess.
			return false, tagged, true
		}
	}
	n, err := strconv.Atoi(key)
	if err != nil || n < 1 || n > 254 {
		return false, tagged, true
	}
	return n == 6, tagged, false
}
