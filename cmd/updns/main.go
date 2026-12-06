package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/syslog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/garinasset/updns/config"
	"github.com/garinasset/updns/logging"
	"github.com/garinasset/updns/openwrt/updns/integration"
	"github.com/garinasset/updns/resolver"
	"github.com/garinasset/updns/server"
	"github.com/miekg/dns"
	"github.com/rivo/uniseg"
	"golang.org/x/sys/unix"
)

var (
	configFile  = flag.String("c", "/etc/config/updns", "Config file path")
	action      = flag.String("action", "", "Action: start, stop, restart, reload, query, domain-list-status, domain-list-update")
	domain      = flag.String("domain", "", "Domain to query (for query action)")
	listName    = flag.String("list", "", "Domain list name")
	verbose     = flag.Bool("verbose", false, "Verbose output")
	useSyslog   = flag.Bool("syslog", false, "Write logs to syslog with per-level priorities")
	showVersion bool
	Version     = "dev"
)

func main() {
	flag.BoolVar(&showVersion, "v", false, "Show version")
	flag.BoolVar(&showVersion, "version", false, "Show version")
	flag.Usage = func() { printHelp(os.Stdout) }
	flag.Parse()
	if showVersion {
		if flag.NArg() != 0 || *action != "" {
			fatalf("version cannot be combined with a query or action")
		}
		fmt.Printf("updns %s\n", Version)
		return
	}

	switch *action {
	case "start":
		startService()
	case "stop":
		stopService()
	case "restart":
		stopService()
		startService()
	case "reload":
		reloadService()
	case "clear":
		clearState()
	case "integration-start-check":
		if flag.NArg() != 0 {
			fatalf("unexpected arguments for integration start check")
		}
		if err := integration.CheckStart(*configFile); err != nil {
			fatalf("updns start check failed: %v", err)
		}
	case "integration-apply", "integration-upgrade":
		if flag.NArg() != 0 {
			fatalf("unexpected arguments for integration action")
		}
		if err := integration.Apply(*configFile, *action == "integration-upgrade"); err != nil {
			fatalf("OpenWrt integration failed: %v", err)
		}
	case "query":
		if *domain == "" {
			fatalf("domain is required for query action")
		}
		if flag.NArg() != 0 {
			fatalf("unexpected arguments for query action")
		}
		if !queryDomain(*domain) {
			os.Exit(1)
		}
	case "status":
		if flag.NArg() != 0 {
			fatalf("unexpected arguments for status action")
		}
		statusService()
	case "domain-list-status", "domain-list-update":
		if flag.NArg() != 0 || (*action == "domain-list-update" && strings.TrimSpace(*listName) == "") {
			fatalf("domain-list-update requires -list and no positional arguments")
		}
		listAction := "status"
		if *action == "domain-list-update" {
			listAction = "update"
		}
		statuses, err := server.DomainListControl(listAction, *listName)
		if err != nil {
			fatalf("domain list %s failed: %v", listAction, err)
		}
		if statuses == nil {
			statuses = []server.DomainListStatus{}
		}
		if err := json.NewEncoder(os.Stdout).Encode(statuses); err != nil {
			fatalf("write domain list status: %v", err)
		}
	case "":
		if flag.NArg() == 0 {
			printHelp(os.Stdout)
			return
		}
		if flag.Arg(0) == "status" {
			if flag.NArg() != 1 {
				fatalf("usage: updns status")
			}
			statusService()
			return
		}
		if flag.NArg() > 2 {
			fatalf("usage: updns <domain> [type]")
		}
		var queryTypes []uint16
		if flag.NArg() == 2 {
			queryType, err := parseQueryType(flag.Arg(1))
			if err != nil {
				fatalf("%v", err)
			}
			queryTypes = append(queryTypes, queryType)
		}
		if !queryDomain(flag.Arg(0), queryTypes...) {
			os.Exit(1)
		}
	default:
		fatalf("unknown action %q", *action)
	}
}

func printHelp(out io.Writer) {
	fmt.Fprint(out, `Usage:
  updns status
  updns <domain> [type]
  updns -action domain-list-status
  updns -action domain-list-update -list <name>
  updns [options]

Options:
  -h, --help
        Show help
  -v, --version
        Show version

Examples:
  updns example.com
  updns example.com HTTPS
  updns example.com AAAA
`)
}

func parseQueryType(value string) (uint16, error) {
	name := strings.ToUpper(value)
	queryType, ok := dns.StringToType[name]
	if !ok && strings.HasPrefix(name, "TYPE") {
		number, err := strconv.ParseUint(strings.TrimPrefix(name, "TYPE"), 10, 16)
		if err == nil {
			queryType, ok = uint16(number), true
		}
	}
	if !ok {
		return 0, fmt.Errorf("unknown DNS query type %q", value)
	}
	switch queryType {
	case dns.TypeNone, dns.TypeOPT, dns.TypeTKEY, dns.TypeTSIG, dns.TypeIXFR, dns.TypeAXFR, dns.TypeMAILB, dns.TypeMAILA, dns.TypeReserved:
		return 0, fmt.Errorf("DNS query type %s is not supported", dns.Type(queryType))
	}
	return queryType, nil
}

func startService() {
	cfg, err := loadConfig()
	if err != nil {
		fatalf("Failed to load config: %v", err)
	}

	srv, err := server.NewServer(cfg)
	if err != nil {
		fatalf("Failed to create server: %v", err)
	}
	signalCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	// Register upstreams
	registerUpstreams(cfg, srv.RegisterUpstream, func(upstream *config.UpstreamDNS, err error) {
		logging.Warnf("failed to register upstream %s: %v", upstream.Name, err)
	})

	logStartupUpstreams(cfg)

	// Load domain lists
	for _, list := range cfg.DomainLists {
		if err := srv.LoadDomainList(list.Name, list.File); err != nil {
			logging.Warnf("failed to load domain list %s (%s): %v", list.Name, list.File, err)
		}
	}

	// Start server
	if err := srv.Start(); err != nil {
		fatalf("Failed to start server: %v", err)
	}
	defer func() {
		if err := srv.Stop(); err != nil {
			logging.Errorf("Failed to stop updns service cleanly: %v", err)
		}
	}()

	logging.Infof("updns service started")
	<-signalCtx.Done()
	logging.Infof("stopping updns service")
}

// registerUpstreams passes each upstream by its own address; the register
// callback keeps the pointer, so it must not alias a shared loop variable.
func registerUpstreams(cfg *config.Config, register func(*config.UpstreamDNS) error, onError func(*config.UpstreamDNS, error)) {
	for i := range cfg.UpstreamDNS {
		upstream := &cfg.UpstreamDNS[i]
		if err := register(upstream); err != nil {
			onError(upstream, err)
		}
	}
}

func logStartupUpstreams(cfg *config.Config) {
	registered := make(map[string]bool, len(cfg.UpstreamDNS))
	names := make([]string, 0, len(cfg.UpstreamDNS))
	localCount := 0
	for _, upstream := range cfg.UpstreamDNS {
		registered[upstream.Name] = true
		names = append(names, fmt.Sprintf("%s=%s(%s)", upstream.Name, upstream.Address, upstream.Protocol))
		if strings.HasPrefix(upstream.Name, "local-resolv-") {
			localCount++
		}
	}
	logging.Infof("Registered %d upstreams: %s", len(names), strings.Join(names, ", "))

	if cfg.UseLocalResolv && localCount == 0 {
		logging.Warnf("local resolver file %s is enabled but missing or has no nameserver; rules referencing local-resolv-N fail until it appears (it is re-read every few seconds)", cfg.LocalResolvFile)
	}
	for _, rule := range cfg.Rules {
		for _, name := range rule.Upstreams {
			if !registered[name] {
				logging.Warnf("rule %q references unknown upstream %q", rule.ID, name)
			}
		}
	}
}

func stopService() {
	// In a real implementation, this would kill the running process
	fmt.Println("Stop service")
}

func reloadService() {
	// In a real implementation, this would reload config and restart
	fmt.Println("Reload service and clear cache")
}

func clearState() {
	cfg, err := loadConfig()
	if err != nil {
		fatalf("Failed to load config: %v", err)
	}
	srv, err := server.NewServer(cfg)
	if err != nil {
		fatalf("Failed to create server: %v", err)
	}
	defer srv.Stop()
	if err := srv.ClearNFTSets(); err != nil {
		fatalf("Failed to clear nftsets: %v", err)
	}
}

func statusService() {
	if isInteractiveStatus(os.Stdin, os.Stdout) {
		if err := interactiveStatus(os.Stdin, os.Stdout); err != nil {
			fatalf("status display failed: %v", err)
		}
		return
	}
	status, err := server.RunningServiceStatus(true)
	if err != nil {
		writeUnavailableStatusOutput(os.Stdout, err)
		os.Exit(1)
	}
	writeStatusOutput(os.Stdout, status)
}

func writeUnavailableStatusOutput(out io.Writer, err error) {
	out = &layoutWriter{Writer: out, width: adaptiveBoxWidth(out)}
	fmt.Fprintln(out)
	writeBoxTop(out)
	writeSection(out, "SERVICE")
	writeField(out, "Status", "Unavailable")
	writeField(out, "Error", err.Error())
	writeSection(out, "CACHE")
	writeField(out, "Status", "Unavailable")
	writeSection(out, "CACHE HIT RANKING")
	fmt.Fprintf(out, "%sUnavailable\n", boxPrefix)
	fmt.Fprintln(out, "│")
	writeBoxBottom(out)
	fmt.Fprintln(out)
}

func writeStatusOutput(out io.Writer, status *server.ServiceStatus) {
	out = &layoutWriter{Writer: out, width: adaptiveBoxWidth(out)}
	fmt.Fprintln(out)
	writeBoxTop(out)
	writeSection(out, "SERVICE")
	writeField(out, "Status", "Running")
	writeField(out, "Listen", fmt.Sprintf(":%d UDP / TCP", status.Port))
	writeField(out, "Sockets", formatProtocolCounts(status.Sockets))
	writeField(out, "In-Flight", formatProtocolCounts(status.InFlight))
	writeSection(out, "CACHE")
	writeField(out, "Status", enabledText(status.CacheEnabled))
	writeField(out, "Entries", fmt.Sprintf("%d / %d", status.Entries, status.CacheSize))
	types := make([]string, 0, len(status.CacheTypes))
	for _, queryType := range status.CacheTypes {
		types = append(types, dns.Type(queryType).String())
	}

	if len(types) == 0 {
		types = append(types, "(none)")
	}
	writeField(out, "Record Types", strings.Join(types, ", "))
	writeField(out, "Prefetch", enabledText(status.CachePrefetch))
	writeSection(out, "CACHE HIT RANKING")
	if len(status.Ranking) == 0 {
		fmt.Fprintf(out, "%s(none)\n", boxPrefix)
	} else {
		profileWidth := statusProfileWidth(status.Ranking)
		gap := strings.Repeat(" ", rankingColumnGap)
		fmt.Fprintf(out, "%s%-24s %-10s%s%-*s%s%s\n", boxPrefix, "DOMAIN", "TYPE", gap, profileWidth, "PROFILE", gap, "HIT COUNT")
		for _, entry := range status.Ranking {
			domain := cleanText(entry.Domain)
			queryType := dns.Type(entry.QueryType).String()
			profile := cacheProfileLabel(entry)
			if uniseg.StringWidth(domain) > 24 {
				fmt.Fprintf(out, "%s%s\n%s%-24s %-10s%s%-*s%s%d\n", boxPrefix, domain, boxPrefix, "", queryType, gap, profileWidth, profile, gap, entry.HitCount)
			} else {
				fmt.Fprintf(out, "%s%s%s %-10s%s%-*s%s%d\n", boxPrefix, domain, strings.Repeat(" ", 24-uniseg.StringWidth(domain)), queryType, gap, profileWidth, profile, gap, entry.HitCount)
			}
		}
	}
	fmt.Fprintf(out, "│\n%sShowing %d of %d entries\n", boxPrefix, len(status.Ranking), status.Entries)
	fmt.Fprintln(out, "│")
	writeBoxBottom(out)
	fmt.Fprintln(out)
}

func formatProtocolCounts(s *resolver.ProtocolCounts) string {
	if s == nil {
		return "Unavailable"
	}
	return fmt.Sprintf("UDP %d / TCP %d / DoT %d / DoH %d", s.UDP, s.TCP, s.DoT, s.DoH)
}

func enabledText(enabled bool) string {
	if enabled {
		return "Enabled"
	}
	return "Disabled"
}

// queryDomain prints the query report and reports whether any lookup succeeded.
func queryDomain(domain string, queryTypes ...uint16) bool {
	if _, ok := dns.IsDomainName(dns.Fqdn(domain)); !ok || strings.TrimSpace(domain) != domain || domain == "" {
		fatalf("invalid domain %q", domain)
	}
	results, err := server.QueryRunningService(domain, queryTypes...)
	if err != nil {
		if !server.ControlSocketUnavailable(err) {
			results = []*server.QueryResult{serviceFailure(domain, err)}
			writeQueryOutput(os.Stdout, results)
			return false
		}

		cfg, configErr := loadConfig()
		if configErr != nil {
			fatalf("Failed to load config: %v", configErr)
		}
		cfg.CacheEnabled = false

		srv, serverErr := server.NewServer(cfg)
		if serverErr != nil {
			fatalf("Failed to create standalone resolver: %v", serverErr)
		}
		defer srv.Stop()

		registerUpstreams(cfg, srv.RegisterUpstream, func(upstream *config.UpstreamDNS, err error) {
			fatalf("Failed to register upstream %s: %v", upstream.Name, err)
		})
		for _, list := range cfg.DomainLists {
			if err := srv.LoadDomainList(list.Name, list.File); err != nil {
				fatalf("Failed to load domain list %s (%s): %v", list.Name, list.File, err)
			}
		}

		results, err = srv.QueryDomain(domain, queryTypes...)
		logStandaloneQueries(cfg.LogQuery && logLevelIncludesInfo(cfg.LogLevel), domain, results, err)
	}

	if len(results) == 0 {
		fatalf("No DNS results returned for %s", domain)
	}

	writeQueryOutput(os.Stdout, results)
	for _, result := range results {
		if result.Error == "" {
			return true
		}
	}
	return false
}

// serviceFailure describes a failure to talk to the running service.
func serviceFailure(domain string, err error) *server.QueryResult {
	reason := "Service query failed"
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		reason = "Service closed the connection"
	case errors.Is(err, os.ErrDeadlineExceeded):
		reason = "Service query timeout"
	}
	return &server.QueryResult{
		Domain:    dns.Fqdn(domain),
		QueryType: "Service",
		Action:    "ipv4+ipv6",
		Rcode:     dns.RcodeServerFailure,
		Error:     reason,
	}
}

func logStandaloneQueries(enabled bool, domain string, results []*server.QueryResult, queryErr error) {
	if !enabled {
		return
	}

	writer, err := syslog.New(syslog.LOG_INFO|syslog.LOG_DAEMON, "updns-cli")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: cannot write standalone query to system log: %v\n", err)
		return
	}
	defer writer.Close()

	if len(results) == 0 && queryErr != nil {
		if err := writer.Info(fmt.Sprintf("CLI standalone query %s A/AAAA failed: %v", domain, queryErr)); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: cannot write standalone query to system log: %v\n", err)
		}
		return
	}

	for _, result := range results {
		if err := writer.Info(server.FormatQueryLog("CLI", result, "", "")); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: cannot write standalone query to system log: %v\n", err)
			return
		}
	}
}

func logLevelIncludesInfo(level string) bool {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug", "info":
		return true
	default:
		return false
	}
}

func loadConfig() (*config.Config, error) {
	cfg, err := config.LoadFromUCI(*configFile)
	if err != nil {
		return nil, err
	}
	if *verbose {
		cfg.LogLevel = "debug"
	}
	if err := logging.SetLevel(cfg.LogLevel); err != nil {
		return nil, err
	}
	if *useSyslog {
		if err := logging.UseSyslog("updns"); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: cannot use syslog, falling back to stderr: %v\n", err)
		}
	}
	return cfg, nil
}

func fatalf(format string, args ...any) {
	logging.Errorf(format, args...)
	os.Exit(1)
}

const (
	queryFieldWidth = 12
	boxMinWidth     = 48
	boxPrefix       = "│  "
	boxTitle        = "updns"
)

func terminalWidth(out io.Writer) int {
	if w, ok := out.(*layoutWriter); ok {
		return w.width
	}
	if f, ok := out.(*os.File); ok {
		if ws, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ); err == nil && ws.Col > 0 {
			return int(ws.Col)
		}
	}
	if cols, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil && cols > 0 {
		return cols
	}
	return boxMinWidth
}

func adaptiveBoxWidth(out io.Writer) int {
	return terminalWidth(out)
}

func writeBoxTop(out io.Writer) {
	boxWidth := terminalWidth(out)
	head := "╭─ " + boxTitle + " "
	if boxWidth < len([]rune(head))+1 {
		fmt.Fprintln(out, strings.Repeat("─", boxWidth))
		return
	}
	fmt.Fprintf(out, "%s%s╮\n", head, strings.Repeat("─", boxWidth-len([]rune(head))-1))
}

func writeBoxBottom(out io.Writer) {
	boxWidth := terminalWidth(out)
	if boxWidth < 2 {
		fmt.Fprintln(out, "─")
		return
	}
	fmt.Fprintf(out, "╰%s╯\n", strings.Repeat("─", boxWidth-2))
}

func writeQueryOutput(out io.Writer, results []*server.QueryResult) {
	domain := results[0].Domain
	out = &layoutWriter{Writer: out, width: adaptiveBoxWidth(out)}

	fmt.Fprintln(out)
	writeBoxTop(out)

	writeSection(out, "DOMAIN")
	writeField(out, "Domain", domain)
	queryTypes := make([]string, 0, len(results))
	for _, result := range results {
		queryTypes = append(queryTypes, result.QueryType)
	}
	writeField(out, "Query Type", strings.Join(queryTypes, " / "))
	writeField(out, "Query Path", queryPath(results))

	writeSection(out, "DNS RESOLUTION")
	writeField(out, "Matched Rule", matchedRule(results))
	writeField(out, "Upstream", upstreamByType(results))
	writeField(out, "Action", displayAction(results[0].Action))
	writeField(out, "Response", responseCode(results))

	ipv4Sets, ipv4Membership := nftMembership(results, true)
	ipv6Sets, ipv6Membership := nftMembership(results, false)
	if len(ipv4Sets) > 0 || len(ipv6Sets) > 0 {
		writeSection(out, "NFT SETS")
		writeNFTField(out, "IPv4", ipv4Sets, ipv4Membership, addressFamilyState(results, "A"), "resolved IPv4")
		writeNFTField(out, "IPv6", ipv6Sets, ipv6Membership, addressFamilyState(results, "AAAA"), "resolved IPv6")
	}

	var failures []*server.QueryResult
	for _, result := range results {
		if result.Error != "" {
			failures = append(failures, result)
		}
	}
	if len(failures) > 0 {
		writeSection(out, "ERRORS")
		for _, result := range failures {
			writeField(out, result.QueryType, result.Error)
		}
	}

	writeSection(out, "ANSWERS")
	answers := make([]string, 0)
	seenAnswers := make(map[string]bool)
	for _, result := range results {
		resultAnswers := result.Answers
		if len(results) == 1 && result.QueryType != "Service" {
			resultAnswers = result.AnswerRecords
		}
		for _, answer := range resultAnswers {
			if answer == "" || seenAnswers[answer] {
				continue
			}
			seenAnswers[answer] = true
			answers = append(answers, answer)
		}
	}
	if len(answers) == 0 {
		fmt.Fprintf(out, "%s(none)\n", boxPrefix)
	} else {
		for _, answer := range answers {
			fmt.Fprintf(out, "%s• %s\n", boxPrefix, cleanText(answer))
		}
	}
	fmt.Fprintln(out, "│")
	writeBoxBottom(out)
	fmt.Fprintln(out)
}

func writeSection(out io.Writer, title string) {
	fmt.Fprintf(out, "│\n%s%s\n%s%s\n", boxPrefix, title, boxPrefix, strings.Repeat("─", max(0, terminalWidth(out)-6)))
}

func writeField(out io.Writer, label, value string) {
	label = cleanText(label)
	fmt.Fprintf(out, "%s%s%s : %s\n", boxPrefix, label, strings.Repeat(" ", max(0, queryFieldWidth-uniseg.StringWidth(label))), cleanText(value))
}

func writeNFTField(out io.Writer, label string, sets []string, membership map[string]bool, hasAnswers *bool, addressFamily string) {
	value := "(none)"
	if len(sets) > 0 {
		value = strings.Join(sets, ", ")
	}
	writeField(out, label, value)
	if hasAnswers == nil {
		fmt.Fprintf(out, "│                 — %s query unavailable\n", addressFamily)
		return
	}
	if !*hasAnswers {
		family := strings.TrimPrefix(addressFamily, "resolved ")
		fmt.Fprintf(out, "│                 — No %s answer\n", family)
		return
	}
	for _, setName := range sets {
		detail := ""
		contains, doesNotContain := "Contains", "Does not contain"
		if len(sets) > 1 {
			detail = cleanText(setName) + " "
			contains, doesNotContain = "contains", "does not contain"
		}
		if membership[setName] {
			fmt.Fprintf(out, "│                 ✓ %s%s %s\n", detail, contains, addressFamily)
		} else {
			fmt.Fprintf(out, "│                 ✗ %s%s %s\n", detail, doesNotContain, addressFamily)
		}
	}
}

func addressFamilyState(results []*server.QueryResult, queryType string) *bool {
	for _, result := range results {
		if result.QueryType != queryType {
			continue
		}
		if result.Error != "" {
			return nil
		}
		hasAnswers := len(result.Answers) > 0
		return &hasAnswers
	}
	return nil
}

func queryPath(results []*server.QueryResult) string {
	paths := make([]string, 0, len(results))
	for _, result := range results {
		path := result.Path()
		paths = append(paths, result.QueryType+"="+path)
	}

	if len(paths) == 0 {
		return "Unavailable"
	}
	first := strings.SplitN(paths[0], "=", 2)[1]
	for _, path := range paths[1:] {
		if strings.SplitN(path, "=", 2)[1] != first {
			return strings.Join(paths, " / ")
		}
	}
	return first
}

func upstreamByType(results []*server.QueryResult) string {
	values := make([]string, 0, len(results))
	for _, result := range results {
		name := result.UsedUpstream
		if name == "" {
			name = "(none)"
		}
		values = append(values, result.QueryType+"="+name)
	}
	if len(values) == 0 {
		return "(none)"
	}
	return strings.Join(values, " / ")
}

func matchedRule(results []*server.QueryResult) string {
	value := joinedUnique(results, func(result *server.QueryResult) string { return result.MatchedRule })
	if value == "" {
		return "(default)"
	}
	return value
}

func displayAction(action string) string {
	switch strings.ToLower(action) {
	case "ipv4+ipv6":
		return "IPv4 + IPv6"
	case "ipv4only":
		return "IPv4 only"
	case "ipv6only":
		return "IPv6 only"
	case "nxdomain":
		return "NXDOMAIN"
	case "zeroip":
		return "Zero-IP Blocking"
	default:
		if action == "" {
			return "(default)"
		}
		return action
	}
}

func responseCode(results []*server.QueryResult) string {
	codes := make([]string, 0, len(results))
	for _, result := range results {
		name := dns.RcodeToString[result.Rcode]
		if name == "" {
			name = fmt.Sprintf("RCODE %d", result.Rcode)
		}
		if result.Error != "" {
			name = "ERROR"
		}
		codes = append(codes, result.QueryType+"="+name)
	}
	if len(codes) == 0 {
		return "Unavailable"
	}
	first := strings.SplitN(codes[0], "=", 2)[1]
	for _, code := range codes[1:] {
		if strings.SplitN(code, "=", 2)[1] != first {
			return strings.Join(codes, " / ")
		}
	}
	return first
}

func nftMembership(results []*server.QueryResult, ipv4 bool) ([]string, map[string]bool) {
	sets := make([]string, 0)
	membership := make(map[string]bool)
	for _, result := range results {
		resultSets, resultMembership := result.IPv6NFTSets, result.IPv6InSets
		if ipv4 {
			resultSets, resultMembership = result.IPv4NFTSets, result.IPv4InSets
		}
		for _, setName := range resultSets {
			if _, exists := membership[setName]; !exists {
				sets = append(sets, setName)
			}
			membership[setName] = membership[setName] || resultMembership[setName]
		}
	}
	return sets, membership
}

func joinedUnique(results []*server.QueryResult, value func(*server.QueryResult) string) string {
	seen := make(map[string]bool)
	values := make([]string, 0)
	for _, result := range results {
		for _, item := range strings.Split(value(result), ", ") {
			item = strings.TrimSpace(item)
			if item == "" || seen[item] {
				continue
			}
			seen[item] = true
			values = append(values, item)
		}
	}
	return strings.Join(values, ", ")
}
