package integration

import (
	"fmt"
	"reflect"
	"slices"
)

// Mutation contains the values needed to reverse an in-progress transaction.
type Mutation struct {
	Section string `json:"section"`
	Option  string `json:"option"`
	Before  *Value `json:"before,omitempty"`
	After   *Value `json:"after,omitempty"`
}

func optionValue(value *string) *Value {
	if value == nil {
		return nil
	}
	return &Value{Kind: "option", Values: []string{*value}}
}

func listValue(values []string) *Value {
	if len(values) == 0 {
		return nil
	}
	return &Value{Kind: "list", Values: slices.Clone(values)}
}

func Mutations(before, after Snapshot) ([]Mutation, error) {
	if len(before.DNSMasq) != len(after.DNSMasq) || len(before.DHCP) != len(after.DHCP) {
		return nil, fmt.Errorf("configuration sections changed during planning")
	}
	var result []Mutation
	add := func(section, option string, old, next *Value) {
		if !reflect.DeepEqual(old, next) {
			result = append(result, Mutation{Section: section, Option: option, Before: old, After: next})
		}
	}
	for i, old := range before.DNSMasq {
		next := after.DNSMasq[i]
		if old.ID != next.ID {
			return nil, fmt.Errorf("dnsmasq identity changed during planning")
		}
		add(old.ID, "port", optionValue(old.Port), optionValue(next.Port))
		add(old.ID, "server", listValue(old.Servers), listValue(next.Servers))
	}
	for i, old := range before.DHCP {
		next := after.DHCP[i]
		if old.ID != next.ID {
			return nil, fmt.Errorf("DHCP identity changed during planning")
		}
		add(old.ID, "dhcp_option", listValue(old.Options), listValue(next.Options))
	}
	return result, nil
}

func sectionOption(sections []UCISection, section, option string) (*Value, error) {
	var found *UCISection
	for i := range sections {
		current := &sections[i]
		if current.Name == section || section == "@dnsmasq[0]" && current.Type == "dnsmasq" && current.Name == "" {
			if found != nil {
				return nil, fmt.Errorf("ambiguous section %s", section)
			}
			found = current
		}
	}
	if found == nil {
		return nil, fmt.Errorf("section %s no longer exists", section)
	}
	value, ok := found.Options[option]
	if !ok {
		return nil, nil
	}
	return &value, nil
}

// rollbackMutations leaves a changed option untouched if it no longer has
// exactly either the pre-transaction or the installed value.
func rollbackMutations(sections []UCISection, changes []Mutation) ([]Mutation, error) {
	var reverse []Mutation
	for _, change := range changes {
		current, err := sectionOption(sections, change.Section, change.Option)
		if err != nil {
			return nil, err
		}
		switch {
		case reflect.DeepEqual(current, change.Before):
		case reflect.DeepEqual(current, change.After):
			reverse = append(reverse, Mutation{
				Section: change.Section, Option: change.Option,
				Before: change.After, After: change.Before,
			})
		default:
			return nil, fmt.Errorf("%s.%s changed externally during integration", change.Section, change.Option)
		}
	}
	return reverse, nil
}
