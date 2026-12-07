# Turnout DNS Guide

[简体中文](./GUIDE.md) | **English**

[← Back to README](../README.en.md) · [Project repository](https://github.com/garinasset/updns)

This guide is for users and maintainers of Turnout DNS (application name: `updns`). It covers product capabilities, configuration, technical details, builds, and the relationship between LuCI controls and backend configuration.

## Overview

`updns` is a local DNS server for `OpenWrt`. Compared with `dnsmasq`, it provides more flexible DNS routing and seamless integration with `NFT sets`. In addition, it supports `DoT`and`DoH`, along with features such as **proactive prefetching**, **ad blocking**, and **DNS auditing**.

On your OpenWrt network, updns can run as a standalone local DNS server or as the upstream DNS server of dnsmasq.

### Main Capabilities

- **Forwarding:** Dynamic Scheduling, Strict Order, and Concurrent Query.
- **Protocols:** UDP, TCP, [![DoT](<https://img.shields.io/badge/DoT-DNS%20over%20TLS-4285F4>)](https://datatracker.ietf.org/doc/html/rfc7858), and [![DoH](<https://img.shields.io/badge/DoH-DNS%20over%20HTTPS-4285F4>)](https://datatracker.ietf.org/doc/html/rfc8484).
- **Cache:** Capacity limits and active prefetch, refreshing records before their TTL expires.
- **Logging:** Query logs and system logs.
- **Rules:** Domain matching, ad blocking (Zero-IP or NXDOMAIN), DNS routing, nftables set integration, and address-family filtering.
- **Ecosystem:** Deep [![OpenWrt](https://img.shields.io/badge/OpenWrt-00B5E2?logo=openwrt&logoColor=white)](https://openwrt.org/) integration: UCI configuration, RPC/ubus interfaces, local `resolv.conf.auto` import, nftables, and the [![LuCI](<https://img.shields.io/badge/LuCI-Web%20UI-00B5E2?logo=openwrt&logoColor=white>)](https://github.com/openwrt/luci) web interface.
- **DNS auditing:** `updns <domain>` traces resolution, including the matched rule, cache/upstream path, nftables sets, and answers.

## Configuration and Technical Details

### OpenWrt Uses UCI Configuration

- Main configuration: `/etc/config/updns`
- Domain lists: `/etc/updns/domainlists/`, one domain per line
- Default port: `153`, listening on both UDP and TCP

The packaged configuration includes five upstreams: Tencent-UDP, Google-DoH, Cloudflare-DoH, Tencent-DoH, and AdGuard-DoH.

- “Default upstreams” means only the entries supplied in the packaged configuration for quick setup. They can be edited or deleted; deleting all of them does not automatically restore them.

### Settings and Operation

The LuCI **Settings and Operation** tab configures the operating mode and related settings.

#### 1. Enable

The **Enable** switch starts or stops updns and corresponds to `general.enabled`.

- OpenWrt init/procd manages the service. `general.enabled` defaults to `0`. Saving and applying configuration triggers the init script to reload, starting or stopping the process according to this field.
- On a fresh install, `general.enabled=0`: the process does not start, and boot autostart is disabled. Enabling the service in LuCI and saving/applying enables boot autostart and starts the service; disabling and saving/applying stops it and disables boot autostart. Upgrades preserve the existing configuration and apply its enabled state.
- The following init commands provide manual service control:

  ```sh
  /etc/init.d/updns enable
  /etc/init.d/updns disable
  /etc/init.d/updns start
  /etc/init.d/updns stop
  /etc/init.d/updns restart
  /etc/init.d/updns reload
  /etc/init.d/updns status
  ```

  - `enable` only enables boot autostart. It neither starts the process immediately nor changes `general.enabled`.
  - `disable` only disables boot autostart. It neither stops the process immediately nor changes `general.enabled`.
  - `start` starts the process only when `general.enabled=1`; it does not start another instance if one is already running.
  - `restart` performs `stop` (stopping the process and clearing nftables sets), then `start`. The restarted process builds a new cache.
  - `reload` applies the configuration according to `general.enabled`:
    - `1`: Apply the mode based on the port, coordinate dnsmasq, start updns, and enable boot autostart.
    - `0`: Stop updns, safely clean up recorded integration entries, and disable boot autostart.
  - `stop` stops the process without changing `general.enabled` or boot autostart. The in-process cache disappears on exit, and the OS reclaims process memory. The sets referenced by the current configuration are then cleared.
  - Saving and applying in LuCI triggers `reload`.
    - The service and ucitrack use the same configuration reload command, allowing procd to coalesce triggers for a single change instead of restarting twice. ucitrack also applies enable changes while the service is stopped.

#### 2. Operation Mode and Port

### Operation Mode

When enabled and applied:

- **Local DNS Server**: updns listens on 53; dnsmasq's `port` is set to `0`, and DHCPv4 option 6 announces the router IPv4 address on applicable networks. Configure IPv6 RA/DHCPv6 DNS announcements separately.
- **dnsmasq Upstream**: updns listens on 153; dnsmasq uses its default port 53 and resolves requests using `127.0.0.1#153` and other configured upstreams.
- **Custom Port**: updns cleans up recorded entries that can still be identified safely. A dnsmasq `port` other than the default 53 is removed and dnsmasq is restarted.

updns records only upstream and option 6 entries it added; identical user-provided entries remain under user management. Disabling or switching modes cleans safely identifiable recorded entries and skips entries that were changed or cannot be identified safely. Disabling leaves dnsmasq on its current port. Direct `stop` is temporary and preserves managed configuration. An upgrade first cleans recorded entries and reapplies the current mode if enabled.

Automatic integration requires one identifiable dnsmasq instance. Local mode additionally requires named DHCP sections on static interfaces with one unambiguous IPv4 address. With multiple dnsmasq instances, DHCP relay, or pending DHCP changes that conflict with integration or its dependencies, updns applies only its own configuration. Unrelated pending changes are preserved and integration proceeds. Port conflicts, conflicting option 6 settings, and unsupported configuration are reported in `logread -e updns`. LuCI uses its native save-and-apply flow; check the background service status after applying configuration. DNS may be briefly interrupted during changes.

When applying the service fails, updns attempts to restore its dnsmasq/DHCP changes and boot enablement, while the applied updns configuration remains in place. After an interruption or power loss, check configuration and service status and restore them manually if necessary.

When using **dnsmasq Upstream** mode, we recommend configuring the following dnsmasq options yourself as needed:

- Set `cachesize='0'` to disable the dnsmasq cache and avoid duplicate caching with updns.
- Set `noresolv='1'` to prevent dnsmasq from using resolver-file upstreams, reducing queries that bypass updns. Other upstreams, domain-specific rules, or local answers may still handle requests without updns.
- To record full client IPv4 or IPv6 addresses in updns logs, consider setting `addsubnet='32,128'` according to your privacy needs. This setting supplies information for updns logging; it does not mean updns forwards client ECS upstream. Sending ECS upstream depends on whether the user configures custom ECS in the rule.

#### 3. Use Local Resolv File

The **Use Local Resolv File** switch corresponds to `use_local_resolv` and is enabled by default.

- When enabled, nameservers from the selected file (default `/tmp/resolv.conf.d/resolv.conf.auto`) are imported as UDP upstreams at the top of the list, in file order. Duplicate addresses and identical addresses already configured as custom upstreams are skipped. The running service periodically checks the file and updates imported upstreams. A missing file imports nothing; read errors are explicitly reported.

#### 4. Upstream DNS Selection Strategy

The **Upstream DNS Selection Strategy** selector corresponds to `query_strategy`. It controls how the current candidate group is queried: either the matching rule's upstreams or the complete upstream list when no rule matches.

- Only `0`, `1`, and `2` are accepted. The default is `2` (Concurrent Query).

  0. **Dynamic Scheduling (0):** A new ordered upstream group initially queries all members concurrently without preference. The first valid final response wins, recording that winner's own request duration `t`. Later queries normally use only that upstream. At `min(2t, its configured timeout)`, the original request remains in flight and the others are added concurrently; the first valid completion wins. Transport failure or an invalid response from the preferred upstream triggers the others immediately. Only a racing win updates the preference and `t`; an ordinary single-upstream success does not. Added requests measure their duration from their own start, excluding the earlier wait; the original upstream retains its head start. There is no fixed query count, periodic reevaluation, or independent background probing. While the preferred upstream remains healthy, faster alternatives are not proactively discovered; minimum latency is not guaranteed.
  1. **Strict Order (1):** Try upstreams in reference order until a valid final response is obtained.
  2. **Concurrent Query (2):** Query the selected upstreams concurrently. The first valid final response wins and cancels the other in-flight requests.
- All three strategies apply to UDP/TCP/DoT/DoH. Dynamic Scheduling adds racing requests based on response latency. Upstream changes and clearing the cache reset preferences and latency baselines.
- DNS responses preserve the client's `RD` and set `RA` when at least one upstream is configured. `RA` indicates recursive forwarding is offered, not that an upstream is healthy or every rule has an available upstream; failures still return `SERVFAIL`.
- Upstream queries always use EDNS(0), a 1232-byte payload and DO=1; this does not mean updns performs DNSSEC validation. Client ECS, COOKIE and private EDNS options are stripped; rule-configured ECS remains in effect. Client COOKIE protection is not implemented. Other standard options are forwarded and isolated by effective option; upstream responses with options other than ECS are not cached to avoid reusing transaction metadata. Upstream OPT records are not cached. Ordinary queries and EDNS queries without other effective options share records; query class and CD are isolated and preserved on prefetch. Responses omit OPT for non-EDNS clients and otherwise construct a local OPT; DNSSEC records follow the client's DO bit. UDP is limited to 512 bytes without EDNS, or the smaller of the client's advertised size (at least 512) and 1232 with EDNS. TCP is not subject to that limit. Ordinary DNS query classes are supported; reserved class 0, NONE and ANY return NOTIMP. Modified records cannot retain their original signatures and DNSSEC validation may consequently fail.
- For `RD=0`, blocking rules and local hosts/DHCP answers take precedence. Otherwise, the matching route is forwarded with `RD=0`, without reading or writing the ordinary cache, waiting for a recursive query, or completing CNAME chains. Concurrent non-recursive queries with the same domain, type, class, CD bit, route, upstream configuration, and effective EDNS options share the in-flight upstream request; the result is not retained afterward. Valid referrals, including Authority and Additional records, are returned according to client capabilities, with the same UDP limits described above for TCP retry. Upstreams may return `REFUSED` or incomplete results. Referral, additional and incomplete-answer addresses are not added to nftsets; terminal addresses and service hints in complete positive answers still follow the rule. Non-recursive answers do not update CNAME/HTTPS/SVCB dynamic bindings. Dynamic Scheduling keeps separate preferences for `RD=0` and `RD=1`.
- Valid cache entries return directly without upstream queries. Expired refreshes and active prefetch first use the entry's original winning upstream, without `2t` hedging. Only if that upstream is unavailable, reaches its configured timeout, or returns an invalid response are other members of the current group tried using the selected strategy. Success updates the entry's path. Rule or service-binding changes revalidate routing rather than retaining an obsolete path. Without a matching rule or fallback rule, the candidate group is the entire current upstream list, including enabled, successfully imported local resolvers. Local resolvers come first only in list order; queries still follow the selected strategy, with no guarantee that local resolvers win first. Valid HTTPS/SVCB target bindings route through their bound rules.
- The following validation and caching rules apply to all strategies for `RD=1`. For `RD=0`, a matching, untruncated upstream response is valid without being a final answer:

  - **Response validity:** A response must set the response flag and match the request ID, opcode, question name (case-insensitively), type, and class. RCODE does not determine validity: valid `NOERROR`, `NXDOMAIN`, `FORMERR`, `SERVFAIL`, `REFUSED`, `NOTIMP`, and other responses can win. Error-code responses must also contain the matching original Question. An omitted Question cannot win; failure diagnostics retain the actual RCODE and question count.
  - **CNAME handling:** A `NOERROR` response must include the queried record type or a complete CNAME chain and its terminal result. Incomplete chains are completed on the same upstream, retaining the rule, timeout budget, and cancellation signal, without rematching rules. The maximum is 16 hops, with cross-response loop detection. NS-only referrals without SOA are not terminal results. `NXDOMAIN` must not contain a terminal record of the queried type.
  - **Cache eligibility:** Assessed after a response wins, independently of winning and client delivery. Positive records use their TTL. NODATA/NXDOMAIN require a valid SOA covering the terminal name for negative caching. Responses without SOA or otherwise ineligible for caching still return normally, but are not stored. Error-code responses are not cached, and their addresses are not added to nftables sets.
  - **Concurrent cancellation:** Once a valid final response wins, other requests are canceled: UDP/TCP/DoT close in-flight connections; DoH cancels the HTTP request. Requests already sent to a remote server cannot be recalled.
  - **Truncation:** UDP `TC=1` triggers TCP retry at the same upstream address and port, sharing the timeout budget. Failed or still-truncated retries cannot win. Truncated TCP, DoT, and DoH responses are not directly accepted either.
  - **Failure handling:** If no upstream produces a valid final response, all query types (including HTTPS, SVCB, and PTR) return locally generated `SERVFAIL`. Failures are not cached, so subsequent queries retry the upstreams. All types follow the selected query strategy and each upstream's configured timeout, without a separate overall timeout. Failures use per-rule rate-limited warn logs; network-not-ready failures use debug logs. Valid winning DNS responses do not enter failure handling.

### Upstream DNS

The LuCI **Upstream DNS** tab configures available servers using UCI `upstream` sections.

- The packaged configuration includes Tencent-UDP, Google-DoH, Cloudflare-DoH, Tencent-DoH, and AdGuard-DoH.
  - These are editable quick-setup entries, not implicit servers. Deleting all entries does not restore them.
- Default ports are `53` for UDP/TCP, `853` for DoT, and `443` for HTTPS/DoH. Use `host:port` for custom DNS ports (IPv6 example: `[2001:db8::1]:5353`). DoH requires a full URL, such as `https://dns.example:8443/dns-query`.

### Domain Lists

The LuCI **Domain Lists** tab corresponds to UCI `domainlist` sections. Each entry has a unique name and file path; rules reference the list by name.

- Drag using the row's sorting control, then save or save/apply to persist the order. Domain-list order does not change rule references or matching priority; rule order determines priority.
- Select or upload local files. After changing a file on the router, use **Re-read** to apply it; write to a temporary file and atomically replace the original to avoid reading incomplete content.
- **Resource URL** lists require an HTTP/HTTPS URL, directory, and file name. The directory picker supports `/etc/updns/domainlists` and existing subdirectories. The interval is in hours, defaults to 24, and 0 disables periodic updates. A missing file is downloaded at startup; failures are retried every five minutes. **Update Now** triggers an individual update.
- Configuration stores the full path in `file`; URL lists additionally use `url` and `update_interval`. The old `source`, `directory`, and `filename` fields are no longer used; manually combine the directory and file name into `file` before upgrading.
- Download hostnames use the system DNS resolver; ensure the hostname can be resolved before the list has been downloaded.
- Updates do not restart the service. URL downloads are validated before the file and in-memory index are replaced; re-reading a local file also builds a new index first. Failures retain the active rules. URL files are limited to 32 MiB, must contain domain patterns one per line, and cannot be empty. Unchanged content is not rewritten.
- A URL list cannot share its path with another list. LuCI asks for confirmation before using an existing unreferenced destination file. Configuration changes still need save/apply; update buttons operate on the running configuration.
- Status shows the latest attempt and result, including the previous successful time on failure. Status is kept in process memory and resets on restart.
- Use `updns -action domain-list-status` to view JSON status, or `updns -action domain-list-update -list 'list name'` to queue a single update.
- Files contain one domain per line. Matching is case-insensitive; blank lines and lines beginning with `#` are ignored.
- Normal entries match the exact domain and its subdomains:
  - `example.com` matches `example.com` and `www.example.com`, but not `superexample.com`.
  - A leading `*` changes this: `*example.com` also matches `superexample.com`.
- Each loaded list builds a compressed reverse Trie index for domain-suffix lookup, rather than scanning all entries. Rules are still evaluated in configuration order, without an additional match-result cache.
- Blocking returns directly. Queries and background prefetch recheck rules and dynamic bindings where needed to avoid using a changed route.

### Cache

The LuCI **Cache** tab controls DNS caching.

#### 1. Enable Cache

The **Enable Cache** switch corresponds to `cache_enabled` and defaults to enabled. Disabling caching also prevents active prefetch from running.

Ordinary DNS cache hits do not read nftables sets for display-only membership status; CLI queries still check and display current set membership.

- Positive records use their response TTL. Negative entries use RFC 2308 TTL from SOA. Cache hits return decreasing TTLs. NODATA/NXDOMAIN require a valid SOA covering the terminal name; otherwise they return normally without caching. Error-code responses are not cached.
- On valid NXDOMAIN/NODATA, the SOA record's TTL is normalized to `min(SOA TTL, SOA.MINIMUM)`. Both the initial downstream response and stored SOA use this value. Hits continue decreasing it according to elapsed storage time, without resetting it. A shorter CNAME TTL can expire the whole entry earlier but does not change SOA.MINIMUM. Positive answers and direct SOA queries do not undergo this negative-TTL normalization.
- Validity does not imply cache eligibility: original TTL 0, NOERROR/NXDOMAIN without SOA, and error-code responses are not stored. Winning responses are still delivered to waiters with their original RCODE. Normal negative caching uses `min(SOA TTL, SOA.MINIMUM)`; a CNAME chain cached with a negative terminal result further limits the lifetime.
- **HitCount**
  - The key includes the lowercase fully qualified domain and query type; A and AAAA are separate. EDNS requests additionally key on the effective forwarded OPT contents, excluding UDP payload size. HitCount starts at 0 and increments on each valid cache hit, including CLI queries. Initial upstream resolution, prefetch, and waiting for prefetch do not count as hits. Replacement inherits all current hits, including hits during refresh. Counts saturate rather than wrapping, with no time decay.
  - No history is retained after deletion or eviction. Only an existing entry passes its HitCount to its refresh replacement; readding a deleted or evicted key starts at 0.
- **Insertion, deletion, and lifecycle**
  - There is no periodic expired-entry cleanup. An insertion into a full cache evicts one entry with the lowest HitCount, without prioritizing expired entries. Ties evict the entry least recently hit by a client; never-hit entries use initial insertion order. Background refresh does not improve this tie-break priority. A frequently hit expired entry can therefore remain while a valid cold entry is evicted.
  - Expiration does not immediately delete entries, nor permit stale answers. Entries remain for prefetch scheduling and hit-count inheritance. With active prefetch disabled, an expired entry cannot directly answer clients; a client query starts fresh resolution. The original cached upstream is preferred if routing is unchanged and it still belongs to the current group; failure falls back to other upstreams using the current strategy. Such expired entries may remain until capacity eviction or the next client-triggered resolution.
  - The displayed cache count includes expired entries; it is not the number of immediately usable answers.
  - The cache exists only in memory, without persistence across processes. Explicit clearing removes entries and invalidates in-flight results. Stopping waits for service tasks and clears the cache. Restarting, including enabled OpenWrt configuration reloads, destroys the old process's cache and starts empty. Entry versions and clear-generation markers only protect concurrency within one process: old tasks cannot delete or overwrite newer entries, or recreate evicted/cleared entries. They are not persistence or recovery versions. Clearing releases cache references, but unfinished tasks may temporarily retain objects. Go garbage collection can reclaim objects after all references disappear; it does not guarantee immediate return of heap memory to the OS. Clearing a running process's cache therefore need not immediately reduce its memory footprint; process exit lets the OS reclaim memory.

#### 2. Cache Size

The **Cache Size** field corresponds to `cache_size` and limits the number of entries. The default is `2048`.

#### 3. Cache DNS Record Types

`cache_rr` lists the DNS query types to cache. The default is A, AAAA, CNAME, SRV, HTTPS and SVCB, including when the field is absent. Other types and numeric type codes (such as `65400` or `TYPE65400`) can be selected. `ANY` means the ANY query type, not all types. When caching is enabled, at least one type is required; an explicitly empty value or invalid type is a configuration error.

The selection applies to the whole response by query type, including any CNAME chain. Unselected types are still resolved and share concurrent in-flight queries, but do not read, write, or prefetch DNS cache entries. Disabling caching retains the selection.

#### 4. Cache Prefetch

The **Cache Prefetch** switch enables active prefetch, corresponds to `cache_prefetch`, and defaults to enabled.

- If the new field is absent, its default is `1`.
- Entries that have consumed at least 80% of their original TTL (at most 20% remaining) become pending, including expired entries. The scheduler waits for the earliest prefetch time or necessary cache and task changes rather than polling; later cache updates do not cause unnecessary wakeups, and a full scheduler waits for a slot. Pending excludes in-flight tasks, which start in earliest-original-expiration order. The global background concurrency limit is `max(16, min(ceil(cache_size / 128), 64))`, using configured capacity; the default `2048` gives `16`. A completed task immediately frees a slot for a pending task. Every entry can be prefetched, without filtering by HitCount or current demand.
- Refresh first queries the entry's original winning upstream. A successful result is used directly; on failure, other members are tried according to the current strategy.
- **Foreground behavior with active prefetch enabled**
  - Unexpired: immediately return decreasing-TTL cache data with path `Cache Hit`.
  - Expired and being prefetched: wait for that same task, with path `Prefetch Hit`. Success returns the new answer; failure returns failure, never expired data. Logs and CLI retain this path. Reusing a prefetch result does not count as a cache hit.
  - Expired but not being prefetched, or never cached: start foreground resolution immediately, with path `Upstream Query`, unconstrained by the background limit. Other foreground requests for the same key and background scans share that task without duplicate queries.
- A successful cacheable refresh with TTL greater than 0 replaces the corresponding old version and inherits HitCount. On failure, TTL 0, or an uncacheable winning response (such as an error code or a negative answer without SOA), an unexpired old entry keeps its answer, original expiration, path, and count, with retry delayed until its original expiration to avoid immediate repeated retries. An expired old entry is deleted, without stale answers or retained hit history.
- Validity does not imply cache eligibility: TTL 0, NOERROR/NXDOMAIN without SOA, and error-code responses are not stored or periodically prefetched. Winners still reach waiters with the original RCODE. Negative TTL uses `min(SOA TTL, SOA.MINIMUM)`, further limited by a CNAME chain when present.
- Background task count is not network request count: foreground queries, upstream concurrency, CNAME completion, and TCP retries can add requests. The concurrency limit is not a rate limit; immediate replacement can increase the upstream request rate when many entries become due together.
- Each waiter receives an independent copy of in-flight results, avoiding concurrent modification of DNS messages. Network I/O holds neither cache nor scheduling locks. Clearing cancels existing tasks and wakes waiters; stopping cancels and waits for the scheduler and all resolution tasks.

### Logging

The LuCI **Logging** tab corresponds to `log_query` and `log_level`.

#### 1. Log Queries

The **Log Queries** switch corresponds to `log_query` and is disabled by default.

- Logs and CLI reflect only queries that actually reach updns; other queries cannot appear there.
- For dnsmasq forwarding, only requests reaching updns are recorded.

#### 2. Log Level

The **Log Level** selector corresponds to `log_level`: `error`, `warn`, `info`, or `debug`, defaulting to `info`.

### Rules

The LuCI **Rules** area configures domain matching, ad blocking, DNS routing, nftables set integration, and address-family filtering through UCI `rule` sections.

- Rules are evaluated in order; the first applicable rule wins. A rule can reference multiple domain lists, matching if any one list matches. Ordinary rules support drag sorting.
- Choosing **Do not match (fallback rule)** in the domain-match selector (`domain_match='0'`) marks a fallback rule. At most one is allowed, and it runs after ordinary rules. Without a fallback or ordinary match, the complete current upstream list is the candidate group. Local resolver upstreams follow resolver-file order before custom upstreams, which follow configuration order. Only Strict Order tries that sequence one at a time; Dynamic Scheduling and Concurrent Query do not guarantee a local resolver wins first. Local records, valid cache, and HTTPS/SVCB bindings retain their respective behavior.
- Once an ordinary or fallback rule matches, only its referenced upstreams are used. An empty or entirely failed group does not automatically fall back to the full upstream list. Valid HTTPS/SVCB bindings can select upstreams through the bound rule. Valid DNS error-code responses can also win and are not transport failures.
- A rule may optionally set `ecs` to an IPv4 or IPv6 CIDR, e.g. `203.0.113.0/24` or `2001:db8::/32`. Upstream queries, including CNAME follow-ups and cache prefetches, carry the subnet with host bits masked. The subnet is sent to the upstream, so consider privacy. Empty means no ECS; incoming client ECS is not forwarded. Local answers and cache hits do not query upstreams. HTTPS/SVCB bindings use the ECS of the rule actually selected for upstream routing. LuCI hides and clears ECS when blocking is selected.
- Rules other than `nxdomain`/`zeroip` can select one or more upstreams and optionally specify nftables sets for IPv4/IPv6 results. Restarting or reloading the service clears referenced sets, which are dynamically populated again according to the rules.
- Rules can also add their selected upstream endpoint IPs to their nftables sets. Hostname endpoints, including DoH URL hosts, are resolved and periodically refreshed. New addresses are appended; old addresses are not automatically removed from shared sets. This supplies match criteria for transparent-proxy or routing rules; updns does not configure proxies or traffic routing itself and cannot independently guarantee prevention of DNS leaks. Endpoint hostnames use the system resolver, so evaluate their resolution path together with system DNS, routing, and firewall configuration.

  | Action        | Behavior                                                                          |
  | ------------- | --------------------------------------------------------------------------------- |
  | `ipv4+ipv6` | Return IPv4 and IPv6 results                                                      |
  | `ipv4only`  | Return only IPv4 results                                                          |
  | `ipv6only`  | Return only IPv6 results                                                          |
  | `nxdomain`  | Return NXDOMAIN directly, without upstream queries or caching                     |
  | `zeroip`    | Return `0.0.0.0` for A and `::` for AAAA, without upstream queries or caching |
- Rule-generated `nxdomain`/`zeroip` responses bypass cache reads, writes, and periodic prefetch, and are not written to nftables sets. Zero-IP records have TTL 60 seconds; rule NXDOMAIN has no SOA. CLI/log paths remain `NXDOMAIN RULE` or `ZERO-IP RULE`, never cache hits. Upstream NXDOMAIN retains normal negative-cache behavior.
- `ipv4+ipv6`, `ipv4only`, and `ipv6only` filter only A/AAAA records. MX, TXT, NS, SOA, SRV, PTR, other non-address records, and CNAME remain unchanged. HTTPS/SVCB records still return, retaining parameters such as `alpn` and `ech`.
- **HTTPS/SVCB handling**

  - **Address hints:** Filter `ipv4hint`/`ipv6hint` according to the action (for example, `ipv4only` removes `ipv6hint`). Retained hint addresses are added to the rule's sets just like A/AAAA addresses.
  - **Dynamic binding:** Queries matching a domain list can bind CNAME and HTTPS/SVCB target names to the source rule; bound targets can themselves create bindings. Targets match exactly, not their subdomains. When sources or the target's own list match different rules, the earliest configured rule supplies the upstream, action, ECS, and NFT sets. A target's domain-list blocking rule takes precedence. Fallback and default-upstream queries neither create nor override bindings.
  - **Updates and capacity:** Bindings do not expire with TTL. A successful new foreground lookup or active prefetch updates that source and query type; cache hits and failed responses do not. A source's obsolete associations are removed, while other valid sources retain theirs. A changed winning rule invalidates downstream associations observed under the previous rule. Reloading lists revalidates associations. Target and source-association counts are each limited by the number of nonempty, noncomment entries in all loaded lists, including duplicates. Shrinking the limit retains valid existing associations but prevents additions while over the limit. Capacity exhaustion, cycles, chains over 16 hops, and blocked targets cause the query to fail with a warning instead of evicting existing bindings.
  - **Address handling:** A/AAAA records and HTTPS/SVCB hints are still added directly to the winning rule's NFT sets. Target A/AAAA records are no longer warmed in the background; they are queried on client demand or by active prefetch of their own cache entries. Error responses do not add hints to NFT sets.
  - **Incremental updates:** Forward and reverse indexes limit recalculation to the changed source, targets, and downstream associations. Reloading a domain list revalidates the entire binding table.

### DNS Auditing — CLI

```text
root@OpenWrt:~# updns google.com

╭─ updns ──────────────────────────────────────────╮
│
│  DOMAIN
│  ──────────────────────────────────────────────
│  Domain       : google.com.
│  Query Type   : A / AAAA
│  Query Path   : Cache Hit
│
│  DNS RESOLUTION
│  ──────────────────────────────────────────────
│  Matched Rule : US Access
│  Upstream     : A=Google-DoH / AAAA=Google-DoH
│  Action       : IPv4 + IPv6
│  Response     : NOERROR
│
│  NFT SETS
│  ──────────────────────────────────────────────
│  IPv4         : inet/fw4/us4
│                 ✓ Contains resolved IPv4
│  IPv6         : inet/fw4/us6
│                 ✓ Contains resolved IPv6
│
│  ANSWERS
│  ──────────────────────────────────────────────
│  • 142.251.219.142
│  • 2607:f8b0:4005:818::200e
│
╰──────────────────────────────────────────────────╯
```

- With the service running, CLI queries its local control interface, using the service's rules/cache and reporting nftables membership. Without the service, CLI resolves independently without service cache. By default it performs separate A and AAAA queries.
- `updns status` uses the control interface to show the service's listening port, cache configuration, and cache entries sorted by hit count. The `Record Types` field in the `CACHE` section lists the DNS record types configured for caching by the running service; the `TYPE` column in `CACHE HIT RANKING` shows each entry's query type. Separate entries for different query classes, CD bits or effective options can have the same domain and type. In an interactive terminal it refreshes every second; the domain column adapts to terminal width, with long names truncated using `…`. Scroll the cache ranking with the mouse wheel, by dragging the scrollbar, or with the arrow and Page Up/Page Down keys; press `q` to quit. Mouse interaction requires a terminal that supports and forwards mouse events. Redirected or piped output produces a text snapshot with full domain names. `Hit Count` belongs to the current cache entry, with A and AAAA counted separately; history is not retained after deletion. Cache counts include expired entries retained for refresh, and requesting status does not increase hits. If status cannot be read, the display shows `Unavailable` and the error instead of stale data. Interactive mode keeps retrying and updates automatically after recovery; non-interactive mode prints one snapshot and exits with a nonzero status. Unavailable status does not necessarily mean the service has stopped. Use `updns status.` to query the single-label domain `status`.
- `Sockets` shows current upstream sockets by UDP, TCP, DoT, and DoH; TCP retries after UDP truncation count as TCP. UDP/TCP/DoT are counted after connection establishment (excluding the DoT TLS handshake), until closure. All protocols include idle reusable connections, and one HTTP/2 connection can carry multiple queries. UDP/TCP/DoT connections handle one query at a time; UDP connections are limited to 32 uses and 30 seconds, and reuse reduces source-port randomness. Listening, client, control, domain-list download, and upstream hostname resolution sockets are excluded. This is not a query or client count; the one-second interactive sampling can miss short-lived sockets. If an older running service does not provide the data, it displays `Unavailable`.
- `In-Flight` counts ongoing upstream DNS queries by protocol, including connection establishment and the DoT handshake; completion, failure, or cancellation decrements the count. A truncated UDP query leaves the UDP count before its TCP retry enters the TCP count. Multiple DoH queries can share one connection. Idle connections and client query counts are excluded. One-second interactive sampling can miss short-lived queries; older services display `Unavailable`.
- Use `updns <domain> <type>` to query a specific DNS record type. Ordinary types such as A, AAAA, HTTPS, MX, TXT, and PTR are supported, and names are case-insensitive. Other ordinary types can be queried by number using `TYPE<number>`, for example `updns example.com TYPE65400`. Full DNS records are shown; zone transfers and protocol-specific types are unsupported. Queries still follow rules and can update nftables sets. `updns -h` and no arguments show help; `updns -v` shows the version.
- `Local Answer` means hosts/DHCP data; `Cache Hit` means valid cache; `Prefetch Hit` means waiting for and reusing prefetch; `Upstream Query` means foreground resolution. `Upstream` reports each type separately, such as `A=local-dhcp / AAAA=local-hosts`, or `(none)` when absent. Cache hits show the cached origin, not a newly queried upstream. Local ANY answers combining both sources show `local-hosts+local-dhcp`.
- Failures still produce a complete report: `Response` shows `ERROR`, with an `ERRORS` section listing short normalized reasons per type, such as `Upstream timeout`, `Upstream connection refused`, `Upstream host unresolvable`, `Network not ready`, `No upstream configured`, or `All upstreams failed`. The command exits nonzero when both types fail. If only A or AAAA fails, the other result still appears; any successful type makes the exit code 0.
- Borders use the actual terminal column count, without minimum/maximum width limits. When terminal size cannot be read, `COLUMNS` is used, otherwise 48 columns. Text aligns by Unicode display width and wraps at whole grapheme boundaries, with continuations aligned to the value start. Narrow terminals put labels and values on separate lines. Extremely narrow terminals reduce indentation and replace unfit double-width graphemes with `?`. ANSI color/link escapes are removed from dynamic text, and control characters become spaces. Emoji and ambiguous-width characters can still differ between terminals.

## Advanced Technical Details

### Local Resolution

updns reads `/etc/hosts`, hosts files under `/tmp/hosts/`, and DHCP leases directly, supporting A, AAAA, PTR, and ANY. The first dnsmasq section of `/etc/config/dhcp` supplies the local domain and paths through `domain`, `expandhosts`, `leasefile`, `addnhosts`, and `hostsdir`; odhcpd `hostsdir` is also included. Without OpenWrt DHCP configuration, the default lease path is `/tmp/dhcp.leases`, the suffix is `lan`, and hosts short names are not automatically expanded.

- Local records take precedence over old upstream cache. Hosts override DHCP only for the same name and address family: IPv6 from hosts can coexist with IPv4 from DHCP. Expired leases are not used.
- Queries check for changes to files, directories, and local-domain settings. Answers use TTL 0, without DNS caching or periodic prefetch; logs and CLI show `Local Answer`.
- Local data does not bypass NXDOMAIN/Zero-IP blocking, address-family filters, or nftset rules.
- Unreadable or unparseable local data produces rate-limited warnings, with fallback to cache/upstream resolution. `use_local_resolv` only controls importing upstream addresses from resolv.conf, independently of local-record resolution.

### Data Structures and Performance

The cache uses a hash table and three indexed min-heaps: LFU eviction priority, refresh scheduling time, and ready-task expiration. Hit-priority updates, insertion/deletion, and individual scheduling are O(log N). The scheduler sleeps when there is no work, and entries enter the ready queue only at state transitions, avoiding periodic full scans, sorting, and DNS-record copies. All indexes remove entries synchronously with deletion, without unbounded stale-node accumulation. Total space is O(N), with the in-flight map proportional to actual shared resolutions.

### GitHub Actions package repository

The repository provides automated publication through GitHub Actions and GitHub Pages. The workflow builds the backend separately for Go-compatible package architectures defined by OpenWrt, using the **OpenWrt 25.12.6 SDK**, and publishes under the **25.12 release series**. The architecture-independent LuCI and Chinese translation packages are built once with the x86_64 SDK, copied unchanged into every supported architecture's feed, and checked for `noarch` metadata. Publication requires all requested builds to succeed; actual architecture availability depends on the workflow results. Other OpenWrt release series require validation and workflow changes and must not be considered supported yet. Sharing a feed within a series still requires dependency and ABI compatibility checks across patch releases. A successful build does not imply testing on a device.

For maintainers setting up the repository:

1. Add the private key contents as the repository Actions secret `APK_SIGNING_KEY`. Changing the key requires users to reestablish trust; the workflow rejects direct replacement of an existing signing key.
2. The workflow uses the GitHub Environment named `downloads.garinasset.com`, which also labels deployments under **Deployments** on the repository homepage.
3. Default-branch pushes and manual runs compare package versions, SDK release, and target architectures with the published manifest. The backend uses `PKG_VERSION` and `PKG_RELEASE` from `openwrt/updns/Makefile`; LuCI and the translation use those fields from `openwrt/luci-app-updns/Makefile`. The first release builds all packages. A LuCI-only version increase builds only LuCI and the translation; a backend-only increase builds the backend for each architecture; a new architecture builds only its missing backend. Unchanged packages are verified and reused from the published repository. The backend source archive is generated only when its version changes or the old manifest lacks a source archive; otherwise it is verified and reused. Builds at an unchanged backend version use the published source archive, and its checksum is checked against the signed manifest before publication. A missing previously published architecture fails the workflow rather than silently deleting it. If package versions, SDK, and architectures are unchanged, package builds are skipped; page changes can still trigger a page refresh. Changed package versions must be strictly greater; Git tags are not required. The translation package version includes LuCI's release number, so increasing LuCI's `PKG_RELEASE` also updates the translation. Source changes require increasing the corresponding component version, otherwise existing architectures retain their published packages.
4. Set the workflow's `OPENWRT_RELEASE` to a full SDK release such as `25.12.6`; the script derives the `25.12` series directory. Changing the SDK within a series rebuilds and publishes all packages even at unchanged package versions. Clients do not treat same-version rebuilds as normal upgrades, so also increase the affected packages' `PKG_RELEASE` when users should receive the rebuild through `apk upgrade`. Each series keeps only its latest package set, without retaining superseded packages. Switching to a new series creates a new directory and retains the previously published series and signatures. Replacements must remain compatible with older patch releases within the series; otherwise, they cannot simply overwrite the existing packages. Keep GitHub Pages storage limits in mind. Each series' `manifest.json` records the full SDK release, package versions, and package SHA-256 checksums.
5. Browse downloads at [https://downloads.garinasset.com/updns/](https://downloads.garinasset.com/updns/). CI generates static directory indexes for the project root and every subdirectory, showing file sizes, SHA-256 checksums, and download links. Sizes use 1024 per step with KB/MB/GB labels (corresponding to KiB/MiB/GiB): KB below 1 MB, MB below 1 GB, and GB otherwise, with exactly two decimal places and no size tooltip. Directories and parent rows show `—`. It does not generate a separate checksum manifest in each directory. Pages reuse the download homepage's CSS, fonts, icons, and light/dark preference; in supported browsers, the theme color follows the header background. Breadcrumbs look like `Home / updns / openwrt`. The first `..` row returns to the parent directory; at the project root it returns to the download homepage. All fields remain visible, staying on one line when their column has enough space and wrapping otherwise. The template is `scripts/pages.html`. Changes only to the template or generator script skip APK builds, the SDK, and build artifact downloads: `update-pages` restores every release series from the published site, regenerates HTML, and deploys the entire site without relying on temporary Actions artifacts. Package version or SDK changes build and publish the affected components. Restoration verifies signatures, the public key, and every APK's SHA-256. New manifests also record the SHA-256 of `packages.adb`; legacy manifests without it produce a warning and retain the original index. The combined template and generator digest is stored separately in signed `openwrt/pages.json`, so page-only updates leave package manifests and their signatures unchanged. The signing key is still required to confirm the public key and sign page state. Fonts, icons, and homepage CSS require network access in the browser. This is not a server-generated GitHub Pages directory listing and does not modify the custom domain's root homepage. Same-site checksums do not replace independent public-key verification or repository signatures.
6. The remote package repository is independent of the local `artifacts/` directory.

## Basic UCI Example

```text
config updns 'general'
    option enabled '0'
    option port '153'
    option use_local_resolv '1'
    option local_resolv_file '/tmp/resolv.conf.d/resolv.conf.auto'
    option query_strategy '2'
    option cache_enabled '1'
    option cache_size '2048'
    list cache_rr 'A'
    list cache_rr 'AAAA'
    list cache_rr 'CNAME'
    list cache_rr 'SRV'
    list cache_rr 'HTTPS'
    list cache_rr 'SVCB'
    option cache_prefetch '1'
    option log_query '0'
    option log_level 'info'

config domainlist 'example'
    option name 'example-domains'
    option file '/etc/updns/domainlists/example.txt'

config rule 'example_rule'
    option name 'Example'
    option domain_match '1'
    list domain_lists 'example-domains'
    list upstreams 'Google-DoH'
    option action 'ipv4+ipv6'
    list ipv4_nftsets 'inet/fw4/example_v4'
    list ipv6_nftsets 'inet/fw4/example_v6'
    option add_upstream_ips '0'
```

See [`openwrt/updns/root/etc/config/updns`](../openwrt/updns/root/etc/config/updns) for the full packaged configuration. Log levels are `debug`, `info`, `warn`, and `error`; per-query DNS logs also require `log_query`.

## LuCI Product and Frontend Reference

The entry is **Services → Turnout DNS**, at `/admin/services/updns`. The page has Running Status, Settings and Operation, Upstream DNS, Domain Lists, Cache, Logging, and Rules areas.

### Page and Configuration Model

| Area              | UCI section / fields                                                                                                                              | Behavior                                                                                                                                            |
| ----------------- | ------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------- |
| Running Status    | Service status, configured port, and cache status file                                                                                             | Display service state, configured operation mode, and cached entries, with periodic refresh                                                          |
| Settings and Operation | `updns.general`: `enabled`, `port`, `use_local_resolv`, `local_resolv_file`, `query_strategy`                                    | Service control, operation mode, local resolvers, and upstream strategy                                                                             |
| Upstream DNS      | `updns.upstream`: `name`, `address`, `protocol`, `timeout`                                                                              | Manage UDP/TCP/DoT/DoH upstreams; custom entries can be reordered, imported local entries stay at the top and cannot be edited, deleted, or dragged |
| Domain Lists      | `updns.domainlist`: `name`, `file`, optional `url` and `update_interval`                                                                     | Manage local or URL lists referenced by rules                                                                                                     |
| Cache             | `updns.general`: `cache_enabled`, `cache_size`, `cache_rr`, `cache_prefetch`                                                              | Cache enablement, capacity, query types, and active prefetch                                                                                        |
| Logging           | `updns.general`: `log_query`, `log_level`                                                                                                   | Query logging and severity                                                                                                                          |
| Rules             | `updns.rule`: `name`, `domain_match`, `domain_lists`, `upstreams`, `ecs`, `action`, `ipv4_nftsets`, `ipv6_nftsets`, `add_upstream_ips` | Matching, upstreams, ECS, return types, and nftables handling                                                                                            |

Fresh installs default to `enabled=0`: the process does not start, and boot autostart is disabled. Other defaults: port `153`, local resolver import enabled, Concurrent Query (`query_strategy=2`), cache enabled with capacity `2048`, active prefetch enabled, and query logging disabled.

The rule editor's blocking selector (no blocking / NXDOMAIN / Zero-IP) is a UI control for `action`, not a separate UCI field. NXDOMAIN sets `action='nxdomain'`; Zero-IP sets `action='zeroip'`. Selecting either hides and clears upstreams, nftables sets, and address-family return options.

A rule with **Do not match (fallback rule)** (`domain_match='0'`) becomes the fallback. Only one is allowed; it runs after all ordinary rules fail to match. LuCI keeps it after ordinary rules.

### Frontend Files and Maintenance

| Content                           | Source                                                                                                                           |
| --------------------------------- | -------------------------------------------------------------------------------------------------------------------------------- |
| Page view, forms, and status      | [`config.js`](../openwrt/luci-app-updns/root/www/luci-static/resources/view/updns/config.js)                                    |
| Menu route                        | [`menu.d/luci-app-updns.json`](../openwrt/luci-app-updns/root/usr/share/luci/menu.d/luci-app-updns.json)                        |
| rpcd/ubus permissions             | [`acl.d/luci-app-updns.json`](../openwrt/luci-app-updns/root/usr/share/rpcd/acl.d/luci-app-updns.json)                          |
| Simplified Chinese                | [`updns.po`](../openwrt/luci-app-updns/po/zh_Hans/updns.po)                                                                     |
| Packaged backend UCI              | [`updns`](../openwrt/updns/root/etc/config/updns)                                                                               |
| Package metadata and dependencies | [`openwrt/luci-app-updns/Makefile`](../openwrt/luci-app-updns/Makefile), [`openwrt/updns/Makefile`](../openwrt/updns/Makefile) |

The page reads and saves UCI. Imported local upstreams appear as generated `local-resolv-N` entries. Global ordering determines the candidate sequence when neither an ordinary rule nor fallback applies; explicit rule upstreams retain their own reference order, with actual queries following the selected strategy. Service status comes from rpcd `service.list`, operation mode from the configured port even when the service is stopped, and cached entries from `/tmp/updns_cache_size`. The page obtains nftables sets from `nft list sets` and filters them by set type into IPv4 and IPv6 options. Domain-list files use rpcd file interfaces.

When the service is enabled but not running, its status is “Applying” while configuration is being applied and “Unavailable” if the process remains stopped afterward.

Generated and custom upstreams use the same columns and right-side drag/edit/delete controls. All three controls are disabled for generated entries, with tooltips identifying their automatic origin.

Upstream column titles remain, but the column-description row is hidden; editor dialogs retain labels and help. Above the list, only local resolver import information or read errors are shown, without sorting instructions.

Protocol badges use line icons and colored capsules: amber UDP, green TCP, royal-blue DoH, and deep-sea-blue DoT text on a pale-blue background. Text remains visible rather than relying on color alone. Icons are inline SVG without external resources; generated/custom entries share styles. Protocol values and selector options are unchanged.

When changing the page, check UCI fields, rpcd ACLs, and backend behavior together. ACLs authorize explicit file paths; new state files, file-access paths, or system commands require matching ACL updates. Visible text uses `_()` and corresponding PO translations. Form-area or tab-layout changes require checking mapping and sorting logic.

## Build, Installation, and Testing

### Local Development

Requires Go 1.26 or later. Run on a macOS/Linux development machine; the locally built binary is for development/checks and cannot be installed directly on the router.

```sh
make build
make test
make lint
```

The binary is `bin/updns`. `make test` enables race detection; `make lint` runs gofmt and go vet.

### OpenWrt APK

Use an SDK matching the target OpenWrt release. The build script targets an x86_64 SDK. Place the source and SDK on a Linux x86_64 build host, then run from the project root:

```sh
./scripts/build-openwrt.sh /path/to/openwrt-sdk
```

The script synchronizes feeds, builds `updns` and `luci-app-updns`, and generates the Simplified Chinese translation package through LuCI's build rules. For a same-version update, raise the relevant package version before rebuilding:

- Backend: `PKG_RELEASE` in [`openwrt/updns/Makefile`](../openwrt/updns/Makefile)
- LuCI and translation: `PKG_VERSION` or `PKG_RELEASE` in [`openwrt/luci-app-updns/Makefile`](../openwrt/luci-app-updns/Makefile)

APKs are under the SDK's `bin/packages/x86_64/`, in `packages/` and `luci/`. Use the actual output filenames.

### Installing APKs (Local Builds)

Locally built APKs are not signed with a trusted key, so `--allow-untrusted` is required. Copy all three packages to the device, then install:

```sh
apk add --allow-untrusted \
    /tmp/updns-<version>.apk \
    /tmp/luci-app-updns-<version>.apk \
    /tmp/luci-i18n-updns-zh-cn-<version>.apk
```

Alternatively, upload and install with [`deploy.sh`](../deploy.sh):

```sh
./deploy.sh ./artifacts/updns-<version>.apk \
    ./artifacts/luci-app-updns-<version>.apk \
    ./artifacts/luci-i18n-updns-zh-cn-<version>.apk \
    root@router-host
```

For test/development environments, see [`scripts/build-openwrt.sh`](../scripts/build-openwrt.sh) and the deployment script. Releases should use an SDK matching the target firmware and be verified on OpenWrt hardware.

The repository's `artifacts/` directory holds the latest successfully built and tested packages. Replace a component's old package only after its new package passes validation.

## Troubleshooting

- **Service not running:** Check `general.enabled` in `/etc/config/updns`, inspect `logread -e updns`, and ensure the listening port is free.
- **Upstream query failure:** Check address, protocol and connectivity; set `log_level='debug'` for details.
- **Cache not working:** Check `cache_enabled=1`. `nxdomain`/`zeroip` rules answer directly without upstream queries, cache reads/writes, or prefetch. Upstream NXDOMAIN is stored only when eligible for negative caching.
- **nftables updates failing:** Ensure `nftables` is installed, target sets exist, and set types match the address family.
- **LuCI cannot read data:** Check required UCI/file/command permissions in rpcd ACLs, then reload rpcd/LuCI.

procd collects regular updns logs for `logread`. Per-query DNS logs also require `log_query`.

Valid winning DNS responses, including upstream `SERVFAIL`/`REFUSED` and negative answers without SOA, do not generate query-failure warnings. With `log_query` enabled, regular query logs retain the actual RCODE. Only when no upstream produces a valid final response (timeout, question mismatch, referral, truncation, CNAME completion failure, etc.) do queries use rate-limited warn logs with per-upstream reasons. Network-not-ready failures use debug logs.

Per-query logs use `QUERY [CLI]` or `QUERY [SRV]`, then domain, query type, matched rule, query path, and RCODE. Unmatched rules show `-`. Server queries append `@client-address` when available and `#network-prefix` for EDNS Client Subnet (ECS). Missing fields are omitted; CLI has no client/ECS placeholders. dnsmasq can supply ECS with `addsubnet`.

## Project Structure

| Area                                   | Location                                                  | Purpose                                              |
| -------------------------------------- | --------------------------------------------------------- | ---------------------------------------------------- |
| Entry point and CLI                    | `cmd/updns/`                                            | Service startup, query commands, and output          |
| Configuration, rules, upstreams, cache | `config/`, `rules/`, `resolver/`, `cache/`        | UCI parsing, matching, DNS queries, and caching      |
| DNS service and control interface      | `server/`                                               | Requests, control interface, status, and cache logic |
| nftables and logging                   | `nftset/`, `logging/`                                 | Set operations and logs                              |
| OpenWrt packages and LuCI              | `openwrt/`                                              | Init, packaged UCI, UI, ACLs, and translations       |
| Build and deployment                   | `scripts/build-openwrt.sh`, `deploy.sh`, `Makefile` | Local builds, SDK packaging, and installation        |

## License and commercial support

This project is distributed under the [Mozilla Public License 2.0 (MPL-2.0)](../LICENSE), which permits personal and commercial use. When distributing or modifying MPL-covered code, comply with the license requirements to retain notices and make the corresponding source available. Third-party component licenses are listed in [THIRD_PARTY_NOTICES.md](../THIRD_PARTY_NOTICES.md).

This license change does not retroactively alter licenses granted for previously distributed versions; those versions remain subject to the license accompanying them.

OpenWrt binaries and their corresponding versioned source archives are available from the [download site](https://downloads.garinasset.com/updns/openwrt/).

For paid technical support or custom development, contact contact@garinasset.com to discuss.
