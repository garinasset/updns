package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/garinasset/updns/config"
	"github.com/garinasset/updns/logging"
	"github.com/garinasset/updns/rules"
)

const maxDomainListBytes = 32 << 20
const domainListRetryInterval = 5 * time.Minute

type DomainListStatus struct {
	Name        string     `json:"name"`
	LastAttempt *time.Time `json:"last_attempt,omitempty"`
	LastSuccess *time.Time `json:"last_success,omitempty"`
	Error       string     `json:"error,omitempty"`
	Updating    bool       `json:"updating,omitempty"`
}

func (s *Server) domainListStatuses() []DomainListStatus {
	s.listStatusMu.RLock()
	defer s.listStatusMu.RUnlock()
	statuses := make([]DomainListStatus, 0, len(s.cfg.DomainLists))
	for _, list := range s.cfg.DomainLists {
		status := s.listStatuses[list.Name]
		status.Name = list.Name
		statuses = append(statuses, status)
	}
	return statuses
}

func (s *Server) updateDomainList(name string) (DomainListStatus, error) {
	s.listUpdateMu.Lock()
	defer s.listUpdateMu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return DomainListStatus{}, err
	}
	var list *config.DomainList
	for i := range s.cfg.DomainLists {
		if s.cfg.DomainLists[i].Name == name {
			list = &s.cfg.DomainLists[i]
			break
		}
	}
	if list == nil {
		return DomainListStatus{}, fmt.Errorf("domain list %q not found in running configuration", name)
	}

	attempt := time.Now()
	s.listStatusMu.Lock()
	status := s.listStatuses[list.Name]
	status.Name = list.Name
	status.Updating = true
	s.listStatuses[list.Name] = status
	s.listStatusMu.Unlock()
	var err error
	if list.URL == "" {
		err = s.LoadDomainList(list.Name, list.File)
	} else {
		err = s.downloadDomainList(s.ctx, *list)
	}
	s.listStatusMu.Lock()
	status = s.listStatuses[list.Name]
	status.Name = list.Name
	status.LastAttempt = &attempt
	status.Updating = false
	if err != nil {
		status.Error = err.Error()
	} else {
		status.Error = ""
		success := time.Now()
		status.LastSuccess = &success
	}
	s.listStatuses[list.Name] = status
	s.listStatusMu.Unlock()
	if err != nil {
		logging.Warnf("domain list %s update failed: %v", list.Name, err)
	} else {
		logging.Infof("domain list %s updated", list.Name)
	}
	return status, err
}

func (s *Server) queueDomainListUpdate(name string) (DomainListStatus, error) {
	s.listStartMu.Lock()
	defer s.listStartMu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return DomainListStatus{}, err
	}
	found := false
	for _, list := range s.cfg.DomainLists {
		if list.Name == name {
			found = true
			break
		}
	}
	if !found {
		return DomainListStatus{}, fmt.Errorf("domain list %q not found in running configuration", name)
	}
	s.listStatusMu.Lock()
	status := s.listStatuses[name]
	if status.Updating {
		s.listStatusMu.Unlock()
		return DomainListStatus{}, fmt.Errorf("domain list %q is already updating", name)
	}
	status.Name = name
	status.Updating = true
	s.listStatuses[name] = status
	s.listStatusMu.Unlock()
	s.listUpdateWG.Add(1)
	go func() {
		defer s.listUpdateWG.Done()
		_, _ = s.updateDomainList(name)
	}()
	return status, nil
}

func (s *Server) downloadDomainList(ctx context.Context, list config.DomainList) error {
	path := config.DomainListPath(list.File)
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("destination %s is not a regular file", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect destination: %w", err)
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, list.URL, nil)
	if err != nil {
		return fmt.Errorf("create download request: %w", err)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return fmt.Errorf("download domain list: %w", urlErr.Err)
		}
		return fmt.Errorf("download domain list: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("download returned HTTP %d", response.StatusCode)
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), ".updns-list-*")
	if err != nil {
		return fmt.Errorf("create temporary domain list: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	defer tmp.Close()
	size, err := io.Copy(tmp, io.LimitReader(response.Body, maxDomainListBytes+1))
	if err != nil {
		return fmt.Errorf("download domain list: %w", err)
	}
	if size > maxDomainListBytes {
		return fmt.Errorf("domain list exceeds %d bytes", maxDomainListBytes)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind downloaded domain list: %w", err)
	}
	prepared, err := rules.PrepareDomainList(tmp, true)
	if err != nil {
		return fmt.Errorf("validate downloaded domain list: %w", err)
	}
	unchanged, err := sameDomainList(path, tmp)
	if err != nil {
		return fmt.Errorf("compare domain list: %w", err)
	}
	if unchanged {
		if err := ctx.Err(); err != nil {
			return err
		}
		return s.replaceDomainList(list.Name, prepared)
	}
	if err := tmp.Chmod(0644); err != nil {
		return fmt.Errorf("set domain list permissions: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync domain list: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close domain list: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace domain list: %w", err)
	}
	return s.replaceDomainList(list.Name, prepared)
}

func (s *Server) replaceDomainList(name string, prepared *rules.PreparedDomainList) error {
	s.queryMu.Lock()
	defer s.queryMu.Unlock()
	s.matcher.ReplaceDomainList(name, prepared)
	return s.bindings.revalidate(s)
}

func sameDomainList(path string, downloaded *os.File) (bool, error) {
	existing, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer existing.Close()
	existingInfo, err := existing.Stat()
	if err != nil {
		return false, err
	}
	downloadInfo, err := downloaded.Stat()
	if err != nil {
		return false, err
	}
	if existingInfo.Size() != downloadInfo.Size() {
		return false, nil
	}
	if _, err := downloaded.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	first, second := sha256.New(), sha256.New()
	if _, err := io.Copy(first, existing); err != nil {
		return false, err
	}
	if _, err := io.Copy(second, downloaded); err != nil {
		return false, err
	}
	return string(first.Sum(nil)) == string(second.Sum(nil)), nil
}

func (s *Server) startDomainListUpdates() {
	var remote []config.DomainList
	for _, list := range s.cfg.DomainLists {
		if list.URL != "" {
			remote = append(remote, list)
		}
	}
	if len(remote) == 0 {
		return
	}
	s.listStartMu.Lock()
	defer s.listStartMu.Unlock()
	if s.ctx.Err() != nil {
		return
	}
	s.listUpdateWG.Add(1)
	go func() {
		defer s.listUpdateWG.Done()
		s.domainListUpdateLoop(remote)
	}()
}

func (s *Server) domainListUpdateLoop(lists []config.DomainList) {
	next := make(map[string]time.Time, len(lists))
	for _, list := range lists {
		info, err := os.Stat(config.DomainListPath(list.File))
		switch {
		case errors.Is(err, os.ErrNotExist):
			next[list.Name] = time.Now()
		case err != nil:
			logging.Warnf("cannot inspect domain list %s: %v", list.Name, err)
			next[list.Name] = time.Now()
		case list.UpdateInterval > 0:
			next[list.Name] = info.ModTime().Add(time.Duration(list.UpdateInterval) * time.Hour)
		}
	}
	for {
		var wait time.Duration = time.Hour
		now := time.Now()
		for _, list := range lists {
			due, ok := next[list.Name]
			if !ok {
				continue
			}
			s.listStatusMu.RLock()
			lastSuccess := s.listStatuses[list.Name].LastSuccess
			s.listStatusMu.RUnlock()
			if lastSuccess != nil && list.UpdateInterval == 0 {
				delete(next, list.Name)
				continue
			}
			if lastSuccess != nil && list.UpdateInterval > 0 {
				afterSuccess := lastSuccess.Add(time.Duration(list.UpdateInterval) * time.Hour)
				if afterSuccess.After(due) {
					due = afterSuccess
					next[list.Name] = due
				}
			}
			if !due.After(now) {
				_, err := s.updateDomainList(list.Name)
				if err != nil && s.ctx.Err() == nil {
					next[list.Name] = time.Now().Add(domainListRetryInterval)
				} else if list.UpdateInterval > 0 {
					next[list.Name] = time.Now().Add(time.Duration(list.UpdateInterval) * time.Hour)
				} else {
					delete(next, list.Name)
				}
				now = time.Now()
				due, ok = next[list.Name]
			}
			if ok && due.Sub(now) < wait {
				wait = due.Sub(now)
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
