package integration

import (
	"errors"
	"fmt"
)

type dhcpStore interface {
	Snapshot(needDHCP bool) (Snapshot, []UCISection, [32]byte, error)
	CheckPending([]UCISection, []Mutation, Ownership, bool, int) error
	Commit([]Mutation, [32]byte) error
}

type services interface {
	StopUpDNS() error
	StartUpDNS(port int) error
	RestartDNSMasq() error
	IsEnabled() (bool, error)
	SetEnabled(bool) error
}

type coordinator struct {
	store     dhcpStore
	services  services
	statePath string
}

func (c *coordinator) apply(enabled bool, port int) error {
	previous, err := ReadOwnership(c.statePath)
	if err != nil {
		return err
	}
	managed := enabled
	hasOwnership := previous.DNSMasqID != "" || previous.Server != nil || len(previous.DHCP) > 0
	var changes []Mutation
	var hash [32]byte
	next := Ownership{}
	if managed || hasOwnership {
		before, sections, currentHash, err := c.store.Snapshot(enabled && port == 53)
		if errors.Is(err, errNoTakeover) {
			next = previous
		} else if err != nil {
			return err
		} else {
			hash = currentHash
			after, planned, err := Plan(before, previous, enabled, port)
			if err != nil {
				return err
			}
			next = planned
			changes, err = Mutations(before, after)
			if err != nil {
				return err
			}
			err = c.store.CheckPending(sections, changes, previous, enabled, port)
			if errors.Is(err, errNoTakeover) {
				next = previous
				changes = nil
			} else if err != nil {
				return err
			}
		}
	}
	wasEnabled, err := c.services.IsEnabled()
	if err != nil {
		return fmt.Errorf("read updns startup state: %w", err)
	}
	commitAttempted := false
	ownershipAttempted := false
	startupChanged := false
	rollback := func(cause error) error {
		stopErr := c.services.StopUpDNS()
		var recoverErr error
		if commitAttempted {
			_, sections, currentHash, err := c.store.Snapshot(false)
			if err == nil {
				var reverse []Mutation
				reverse, err = rollbackMutations(sections, changes)
				if err == nil {
					err = c.store.Commit(reverse, currentHash)
				}
				if err == nil {
					err = c.services.RestartDNSMasq()
				}
			}
			if err != nil {
				recoverErr = fmt.Errorf("restore DHCP configuration: %w", err)
			}
		}
		var ownershipErr error
		if ownershipAttempted {
			ownershipErr = WriteOwnership(c.statePath, previous)
		}
		var startupErr error
		if startupChanged {
			startupErr = c.services.SetEnabled(wasEnabled)
		}
		return errors.Join(cause, stopErr, recoverErr, ownershipErr, startupErr)
	}
	if err := c.services.StopUpDNS(); err != nil {
		return rollback(fmt.Errorf("stop updns: %w", err))
	}
	// In upstream mode, bring updns up before activating dnsmasq's upstream.
	if enabled && port == 153 {
		if err := c.services.StartUpDNS(port); err != nil {
			return rollback(fmt.Errorf("start updns: %w", err))
		}
	}
	if len(changes) > 0 {
		commitAttempted = true
		if err := c.store.Commit(changes, hash); err != nil {
			return rollback(fmt.Errorf("apply DHCP configuration: %w", err))
		}
		if err := c.services.RestartDNSMasq(); err != nil {
			return rollback(fmt.Errorf("restart dnsmasq: %w", err))
		}
	}
	if enabled && port != 153 {
		if err := c.services.StartUpDNS(port); err != nil {
			return rollback(fmt.Errorf("start updns: %w", err))
		}
	}
	startupChanged = true
	if err := c.services.SetEnabled(enabled); err != nil {
		return rollback(fmt.Errorf("set updns startup: %w", err))
	}
	ownershipAttempted = true
	if err := WriteOwnership(c.statePath, next); err != nil {
		return rollback(fmt.Errorf("save integration ownership: %w", err))
	}
	return nil
}
