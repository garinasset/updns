package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type UCITransaction struct {
	ConfigDir       string
	DeltaDir        string
	GlobalDeltaDir  string
	SessionDeltaDir string
	Program         string
	UBusProgram     string
	Package         string
}

func (u UCITransaction) packageName() string {
	if u.Package != "" {
		return u.Package
	}
	return "dhcp"
}

func (u UCITransaction) run(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	output, err := boundedCommand(ctx, u.Program, args...)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("uci timed out: %w", ctx.Err())
		}
		return nil, fmt.Errorf("uci: %w: %s", err, bytes.TrimSpace(output))
	}
	return output, nil
}

// Export reads a private copy under a unique package name so libuci cannot
// merge the real package's global staged changes into the snapshot.
func (u UCITransaction) Export() ([]UCISection, [32]byte, error) {
	path := filepath.Join(u.ConfigDir, u.packageName())
	before, err := os.ReadFile(path)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("read DHCP configuration: %w", err)
	}
	dir, err := os.MkdirTemp(u.DeltaDir, "snapshot-")
	if err != nil {
		return nil, [32]byte{}, err
	}
	configDir := filepath.Join(dir, "config")
	deltaDir := filepath.Join(dir, "delta")
	for _, path := range []string{configDir, deltaDir} {
		if err := os.Mkdir(path, 0700); err != nil {
			return nil, [32]byte{}, err
		}
	}
	alias := strings.ReplaceAll(filepath.Base(dir), "-", "_")
	if _, err := os.Stat(filepath.Join(u.GlobalDeltaDir, alias)); err == nil {
		return nil, [32]byte{}, errors.New("private UCI package name is already in use")
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, [32]byte{}, err
	}
	if err := os.WriteFile(filepath.Join(configDir, alias), before, 0600); err != nil {
		return nil, [32]byte{}, err
	}
	export := func(flag string) ([]UCISection, error) {
		output, err := u.run("-c", configDir, "-C", dir, "-t", deltaDir, flag, "export", alias)
		if err != nil {
			return nil, err
		}
		return ParseExport(string(output))
	}
	sections, err := export("-N")
	if err != nil {
		return nil, [32]byte{}, err
	}
	named, err := export("-n")
	if err != nil {
		return nil, [32]byte{}, err
	}
	if len(sections) != len(named) {
		return nil, [32]byte{}, errors.New("inconsistent UCI section identities")
	}
	for i := range sections {
		if sections[i].Type != named[i].Type || named[i].Name == "" {
			return nil, [32]byte{}, errors.New("invalid UCI section identity")
		}
		sections[i].RawName = named[i].Name
	}
	after, err := os.ReadFile(path)
	if err != nil {
		return nil, [32]byte{}, err
	}
	if !bytes.Equal(before, after) {
		return nil, [32]byte{}, errors.New("DHCP configuration changed while reading it")
	}
	return sections, sha256.Sum256(before), nil
}

type rpcPermissionError struct{ err error }

func (e *rpcPermissionError) Error() string { return e.err.Error() }
func (e *rpcPermissionError) Unwrap() error { return e.err }

func (u UCITransaction) rpc(object, method string, data any) ([]byte, error) {
	payload, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	program := u.UBusProgram
	if program == "" {
		program = "/bin/ubus"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	output, err := boundedCommand(ctx, program, "call", object, method, string(payload))
	if err != nil {
		// ubus includes the session credential in its error output.
		err = fmt.Errorf("ubus %s %s: %w", object, method, err)
		if object == "uci" && method == "commit" && bytes.Contains(output, []byte("(Permission denied)")) {
			return nil, &rpcPermissionError{err: err}
		}
		return nil, err
	}
	return output, nil
}

// Commit uses an isolated rpcd session so unrelated global or LuCI staging
// remains pending instead of being merged into the committed configuration.
func (u UCITransaction) Commit(mutations []Mutation, expected [32]byte, check func(string) error) (err error) {
	if len(mutations) == 0 {
		return nil
	}
	for _, change := range mutations {
		if !validMutation(change) {
			return fmt.Errorf("invalid DHCP mutation %s.%s", change.Section, change.Option)
		}
	}
	if check != nil {
		if err := check(""); err != nil {
			return err
		}
	}
	paths, err := u.sessionDeltaPaths()
	if err != nil {
		return err
	}
	output, err := u.rpc("session", "create", map[string]any{"timeout": 60})
	if err != nil {
		return err
	}
	var session struct {
		ID string `json:"ubus_rpc_session"`
	}
	if err := json.Unmarshal(output, &session); err != nil || session.ID == "" {
		return errors.New("invalid rpcd session response")
	}
	defer func() {
		if _, cleanupErr := u.rpc("session", "destroy", map[string]string{"ubus_rpc_session": session.ID}); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("destroy UCI session: %w", cleanupErr))
		}
	}()
	_, err = u.rpc("session", "grant", map[string]any{
		"ubus_rpc_session": session.ID, "scope": "uci",
		"objects": [][]string{{u.packageName(), "read"}, {u.packageName(), "write"}},
	})
	if err != nil {
		return err
	}
	for _, change := range mutations {
		request := map[string]any{
			"ubus_rpc_session": session.ID, "config": u.packageName(), "section": change.Section,
		}
		method := "set"
		if change.After == nil {
			method = "delete"
			request["option"] = change.Option
		} else if change.After.Kind == "option" {
			request["values"] = map[string]any{change.Option: change.After.Values[0]}
		} else {
			request["values"] = map[string]any{change.Option: change.After.Values}
		}
		if _, err := u.rpc("uci", method, request); err != nil {
			return err
		}
	}
	afterPaths, err := u.sessionDeltaPaths()
	if err != nil {
		return err
	}
	var ownPath string
	for path := range afterPaths {
		if !paths[path] {
			if ownPath != "" {
				return errors.New("cannot identify private UCI staging")
			}
			ownPath = path
		}
	}
	if ownPath == "" {
		return errors.New("private UCI staging was not created")
	}
	request := map[string]string{"ubus_rpc_session": session.ID, "config": u.packageName()}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if check != nil {
			if err := check(ownPath); err != nil {
				return err
			}
		}
		current, err := os.ReadFile(filepath.Join(u.ConfigDir, u.packageName()))
		if err != nil {
			return err
		}
		if sha256.Sum256(current) != expected {
			return errors.New("DHCP configuration changed during integration")
		}
		_, err = u.rpc("uci", "commit", request)
		if err == nil {
			return nil
		}
		var permissionErr *rpcPermissionError
		if !errors.As(err, &permissionErr) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func validMutation(m Mutation) bool {
	if m.Section != "@dnsmasq[0]" && !uciName(m.Section) {
		return false
	}
	switch m.Option {
	case "port", "server", "dhcp_option":
	default:
		return false
	}
	for _, v := range []*Value{m.Before, m.After} {
		if v == nil {
			continue
		}
		if v.Kind == "option" && len(v.Values) == 1 && m.Option == "port" {
			continue
		}
		if v.Kind != "list" || len(v.Values) == 0 || m.Option == "port" {
			return false
		}
	}
	return true
}
