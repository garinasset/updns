package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/garinasset/updns/cache"
	"github.com/garinasset/updns/logging"
	"github.com/garinasset/updns/resolver"
	"github.com/miekg/dns"
)

const controlSocketPath = "/var/run/updns.sock"

type controlRequest struct {
	Domain     string   `json:"domain"`
	Ping       bool     `json:"ping,omitempty"`
	Types      []uint16 `json:"types,omitempty"`
	Status     bool     `json:"status,omitempty"`
	All        bool     `json:"all,omitempty"`
	ListAction string   `json:"list_action,omitempty"`
	ListName   string   `json:"list_name,omitempty"`
}

type controlResponse struct {
	Results     []*QueryResult     `json:"results,omitempty"`
	Error       string             `json:"error,omitempty"`
	Ready       bool               `json:"ready,omitempty"`
	Status      *ServiceStatus     `json:"status,omitempty"`
	DomainLists []DomainListStatus `json:"domain_lists,omitempty"`
	ListStatus  *DomainListStatus  `json:"list_status,omitempty"`
}

// DomainListControl requests status or a single update from the running service.
func DomainListControl(action, name string) ([]DomainListStatus, error) {
	conn, err := net.DialTimeout("unix", controlSocketPath, 300*time.Millisecond)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(90 * time.Second)); err != nil {
		return nil, fmt.Errorf("set domain list deadline: %w", err)
	}
	if err := json.NewEncoder(conn).Encode(controlRequest{ListAction: action, ListName: name}); err != nil {
		return nil, fmt.Errorf("send domain list request: %w", err)
	}
	var response controlResponse
	if err := json.NewDecoder(conn).Decode(&response); err != nil {
		return nil, fmt.Errorf("read domain list response: %w", err)
	}
	if response.Error != "" {
		return nil, errors.New(response.Error)
	}
	if response.ListStatus != nil {
		return []DomainListStatus{*response.ListStatus}, nil
	}
	return response.DomainLists, nil
}

type ServiceStatus struct {
	Port          int                       `json:"port"`
	Sockets       *resolver.UpstreamSockets `json:"sockets,omitempty"`
	InFlight      *resolver.UpstreamQueries `json:"in_flight,omitempty"`
	CacheEnabled  bool                      `json:"cache_enabled"`
	CacheSize     int                       `json:"cache_size"`
	CacheTypes    []uint16                  `json:"cache_types"`
	CachePrefetch bool                      `json:"cache_prefetch"`
	Entries       int                       `json:"entries"`
	Ranking       []cache.EntryStatus       `json:"ranking"`
}

func RunningServiceStatus(all bool) (*ServiceStatus, error) {
	return readServiceStatus(controlSocketPath, all)
}

// RunningServiceStatusWithin bounds the wait for the control socket response.
func RunningServiceStatusWithin(all bool, timeout time.Duration) (*ServiceStatus, error) {
	return readServiceStatusWithin(controlSocketPath, all, timeout)
}

func readServiceStatus(path string, all bool) (*ServiceStatus, error) {
	return readServiceStatusWithin(path, all, 30*time.Second)
}

func readServiceStatusWithin(path string, all bool, timeout time.Duration) (*ServiceStatus, error) {
	conn, err := net.DialTimeout("unix", path, 300*time.Millisecond)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, fmt.Errorf("set status deadline: %w", err)
	}
	if err := json.NewEncoder(conn).Encode(controlRequest{Status: true, All: all}); err != nil {
		return nil, fmt.Errorf("send status request: %w", err)
	}
	var response controlResponse
	if err := json.NewDecoder(conn).Decode(&response); err != nil {
		return nil, fmt.Errorf("read status response: %w", err)
	}
	if response.Error != "" {
		return nil, errors.New(response.Error)
	}
	if response.Status == nil {
		return nil, errors.New("service returned no status")
	}
	return response.Status, nil
}

func (s *Server) status(all bool) *ServiceStatus {
	sockets := s.resolver.UpstreamSockets()
	inFlight := s.resolver.UpstreamQueries()
	status := &ServiceStatus{
		Port: s.cfg.Port, Sockets: &sockets, InFlight: &inFlight, CacheEnabled: s.cache != nil,
		CacheSize: s.cfg.CacheSize, CacheTypes: append([]uint16(nil), s.cfg.CacheRR...),
		CachePrefetch: s.cache != nil && s.cfg.CachePrefetch,
	}
	if s.cache == nil {
		return status
	}
	entries := s.cache.StatusEntries()
	status.Entries = len(entries)
	if !all && len(entries) > 10 {
		top := make([]cache.EntryStatus, 0, 10)
		for _, entry := range entries {
			if len(top) == 10 && compareCacheStatus(entry, top[9]) >= 0 {
				continue
			}
			i := 0
			for i < len(top) && compareCacheStatus(top[i], entry) <= 0 {
				i++
			}
			if len(top) < 10 {
				top = append(top, cache.EntryStatus{})
			}
			copy(top[i+1:], top[i:])
			top[i] = entry
		}
		entries = top
	} else {
		slices.SortFunc(entries, compareCacheStatus)
	}
	status.Ranking = entries
	return status
}

func compareCacheStatus(a, b cache.EntryStatus) int {
	if a.HitCount > b.HitCount {
		return -1
	}
	if a.HitCount < b.HitCount {
		return 1
	}
	if order := strings.Compare(a.Domain, b.Domain); order != 0 {
		return order
	}
	if order := strings.Compare(dns.Type(a.QueryType).String(), dns.Type(b.QueryType).String()); order != 0 {
		return order
	}
	if a.EDNS != b.EDNS {
		if !a.EDNS {
			return -1
		}
		return 1
	}
	if a.DNSSEC != b.DNSSEC {
		if !a.DNSSEC {
			return -1
		}
		return 1
	}
	return strings.Compare(a.Profile, b.Profile)
}

func listenControlSocket(path string) (net.Listener, error) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("refusing to replace non-socket path")
		}

		conn, dialErr := net.DialTimeout("unix", path, 100*time.Millisecond)
		if dialErr == nil {
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
				return nil, fmt.Errorf("check existing control socket: %w", err)
			}
			if err := json.NewEncoder(conn).Encode(controlRequest{Ping: true}); err != nil {
				return nil, fmt.Errorf("existing control socket is active but did not respond: %w", err)
			}
			var response controlResponse
			if err := json.NewDecoder(conn).Decode(&response); err != nil || !response.Ready {
				if err != nil {
					return nil, fmt.Errorf("existing control socket is active but did not respond: %w", err)
				}
				return nil, fmt.Errorf("existing control socket is active but did not become ready")
			}
			return nil, fmt.Errorf("control socket is already active")
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) && !os.IsNotExist(dialErr) {
			return nil, fmt.Errorf("check existing control socket: %w", dialErr)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove stale control socket: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("inspect control socket path: %w", err)
	}

	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		listener.Close()
		return nil, fmt.Errorf("secure control socket: %w", err)
	}
	return listener, nil
}

// QueryRunningService queries the running updns instance over its local control socket.
func QueryRunningService(domain string, queryTypes ...uint16) ([]*QueryResult, error) {
	return queryControlSocket(controlSocketPath, domain, queryTypes...)
}

func queryControlSocket(path, domain string, queryTypes ...uint16) ([]*QueryResult, error) {
	conn, err := net.DialTimeout("unix", path, 300*time.Millisecond)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return nil, fmt.Errorf("set query deadline: %w", err)
	}

	if err := json.NewEncoder(conn).Encode(controlRequest{Domain: domain, Types: queryTypes}); err != nil {
		return nil, fmt.Errorf("send query to updns service: %w", err)
	}

	var response controlResponse
	if err := json.NewDecoder(conn).Decode(&response); err != nil {
		return nil, fmt.Errorf("read query result from updns service: %w", err)
	}
	if len(response.Results) == 0 && response.Error != "" {
		return nil, errors.New(response.Error)
	}
	return response.Results, nil
}

// ControlSocketUnavailable reports whether the service is not listening yet.
func ControlSocketUnavailable(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}

func (s *Server) serveControl() {
	for {
		conn, err := s.controlListener.Accept()
		if err != nil {
			select {
			case <-s.stopChan:
				return
			default:
			}
			logging.Errorf("control socket accept failed: %v", err)
			return
		}
		go s.handleControlConnection(conn)
	}
}

func (s *Server) handleControlConnection(conn net.Conn) {
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(90 * time.Second)); err != nil {
		logging.Warnf("failed to set CLI query deadline: %v", err)
		return
	}

	var request controlRequest
	if err := json.NewDecoder(conn).Decode(&request); err != nil {
		writeControlResponse(conn, controlResponse{Error: fmt.Sprintf("invalid control request: %v", err)})
		return
	}
	if request.Ping {
		writeControlResponse(conn, controlResponse{Ready: true})
		return
	}
	if request.Status {
		writeControlResponse(conn, controlResponse{Status: s.status(request.All)})
		return
	}
	if request.ListAction != "" {
		switch request.ListAction {
		case "status":
			writeControlResponse(conn, controlResponse{DomainLists: s.domainListStatuses()})
		case "update":
			status, err := s.queueDomainListUpdate(request.ListName)
			response := controlResponse{ListStatus: &status}
			if err != nil {
				response.Error = err.Error()
			}
			writeControlResponse(conn, response)
		default:
			writeControlResponse(conn, controlResponse{Error: "unknown domain list action"})
		}
		return
	}
	request.Domain = strings.TrimSpace(request.Domain)
	if request.Domain == "" || len(request.Domain) > 253 {
		writeControlResponse(conn, controlResponse{Error: "domain must contain 1 to 253 characters"})
		return
	}

	results, err := s.QueryDomain(request.Domain, request.Types...)
	if s.logQuery {
		for _, result := range results {
			logging.Infof("%s", FormatQueryLog("CLI", result, "", ""))
		}
	}
	response := controlResponse{Results: results}
	if err != nil {
		response.Error = err.Error()
	}
	writeControlResponse(conn, response)
}

func writeControlResponse(conn net.Conn, response controlResponse) {
	if err := json.NewEncoder(conn).Encode(response); err != nil {
		logging.Warnf("failed to write CLI query response: %v", err)
	}
}

// QueryDomain defaults to A and AAAA and preserves per-type metadata.
func (s *Server) QueryDomain(domain string, queryTypes ...uint16) ([]*QueryResult, error) {
	if len(queryTypes) == 0 {
		queryTypes = []uint16{dns.TypeA, dns.TypeAAAA}
	}
	results := make([]*QueryResult, 0, len(queryTypes))
	var queryErrors []error
	for _, queryType := range queryTypes {
		result, err := s.Query(domain, queryType)
		if err != nil {
			failed := result
			if failed == nil {
				failed = s.queryMetadata(dns.Fqdn(domain), queryType)
			}
			failed.Rcode = dns.RcodeServerFailure
			failed.Error = failureReason(err)
			results = append(results, failed)
			queryErrors = append(queryErrors, fmt.Errorf("%s query failed: %w", dns.Type(queryType), err))
			continue
		}
		for _, record := range result.Records {
			result.AnswerRecords = append(result.AnswerRecords, record.String())
		}
		results = append(results, result)
	}
	if len(queryErrors) == len(results) {
		return results, errors.Join(queryErrors...)
	}
	return results, nil
}
