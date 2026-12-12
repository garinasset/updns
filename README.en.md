# Turnout DNS

[Simplified Chinese](./README.md) | **English**

Turnout DNS (application name: `updns`) is a local DNS server for `OpenWrt`. Unlike `dnsmasq`, `updns` provides more flexible DNS routing and `NFT set` integration. It also supports `DoT` and `DoH`, as well as **active prefetching**, **ad blocking**, and **DNS auditing**.

On an `OpenWrt` network, `updns` can run as a standalone local DNS server or as an upstream DNS server for `dnsmasq`.

## 🧩 Tech Stack

| Technology                                                                                                                                                            | Purpose                                                                                                           |
| --------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------- |
| [![Go](https://img.shields.io/badge/Go-00ADD8?logo=go&logoColor=white)](https://go.dev/)                                                                               | Backend language that compiles to a single executable implementing DNS services, rule matching, and caching     |
| [![miekg/dns](https://img.shields.io/badge/miekg%2Fdns-00ADD8?logo=go&logoColor=white)](https://github.com/miekg/dns)                                                  | Go DNS library for DNS message parsing, UDP/TCP services, and upstream queries                                    |
| [![DoT](<https://img.shields.io/badge/DoT-DNS%20over%20TLS-4285F4>)](https://datatracker.ietf.org/doc/html/rfc7858)                                                    | Encrypted upstream DNS transport over TLS                                                                        |
| [![DoH](<https://img.shields.io/badge/DoH-DNS%20over%20HTTPS-4285F4>)](https://datatracker.ietf.org/doc/html/rfc8484)                                                  | Upstream DNS transport over HTTPS                                                                                |
| [![OpenWrt](https://img.shields.io/badge/OpenWrt-00B5E2?logo=openwrt&logoColor=white)](https://openwrt.org/)                                                           | Target platform providing the router OS, packages, and service management                                          |
| [![APK](<https://img.shields.io/badge/APK-OpenWrt%20Packages-00B5E2?logo=openwrt&logoColor=white>)](https://openwrt.org/docs/guide-user/additional-software/apk)       | Package format used by OpenWrt 25.12 and later for distributing the backend, LuCI app, and Simplified Chinese translations |
| [![OpenWrt SDK](<https://img.shields.io/badge/OpenWrt%20SDK-00B5E2?logo=openwrt&logoColor=white>)](https://openwrt.org/docs/guide-developer/toolchain/using_the_sdk)   | Cross-compilation and packaging toolchain for building APK packages on Linux x86_64                              |
| [![UCI](<https://img.shields.io/badge/UCI-OpenWrt%20Config-00B5E2?logo=openwrt&logoColor=white>)](https://openwrt.org/docs/guide-user/base-system/uci)                 | OpenWrt unified configuration interface for ports, upstreams, domain lists, and rules                             |
| [![dnsmasq](<https://img.shields.io/badge/dnsmasq-DNS%20Forwarder-00B5E2?logo=openwrt&logoColor=white>)](https://openwrt.org/docs/guide-user/base-system/dhcp)         | Optional DNS forwarding integration; dnsmasq can forward queries to updns                                         |
| [![procd](<https://img.shields.io/badge/procd-init%20%26%20process-00B5E2?logo=openwrt&logoColor=white>)](https://openwrt.org/docs/guide-developer/procd-init-scripts) | OpenWrt process manager for service start/stop, persistence, and log collection                                   |
| [![nftables](https://img.shields.io/badge/nftables-Netfilter-0F4C81)](https://netfilter.org/projects/nftables/)                                                        | Optional Linux firewall integration; writes resolved addresses to nft sets for routing or filtering              |
| [![LuCI](<https://img.shields.io/badge/LuCI-Web%20UI-00B5E2?logo=openwrt&logoColor=white>)](https://github.com/openwrt/luci)                                           | OpenWrt web management framework providing the updns configuration page and Simplified Chinese translations       |
| [![rpcd / ubus](<https://img.shields.io/badge/rpcd%20%2F%20ubus-OpenWrt%20RPC-00B5E2?logo=openwrt&logoColor=white>)](https://openwrt.org/docs/techref/ubus)            | RPC interface between LuCI and OpenWrt for runtime status and required files                                      |
| [![JavaScript](https://img.shields.io/badge/JavaScript-F7DF1E?logo=javascript&logoColor=black)](https://developer.mozilla.org/docs/Web/JavaScript)                     | LuCI view logic for rule editing, dynamic selectors, and runtime status                                           |
| [![gettext](https://img.shields.io/badge/gettext-PO-A42E2B?logo=gnu&logoColor=white)](https://www.gnu.org/software/gettext/)                                           | Internationalization format for maintaining the Simplified Chinese UI                                             |
| [![GitHub](https://img.shields.io/badge/GitHub-181717?logo=github&logoColor=white)](https://github.com/)                                                               | Source hosting and version control                                                                                |
| [![GitHub Actions](<https://img.shields.io/badge/GitHub%20Actions-2088FF?logo=githubactions&logoColor=white>)](https://docs.github.com/en/actions)                     | CI/CD automation that deploys code changes to the production server                                               |
| [![MPL-2.0](https://img.shields.io/badge/license-MPL--2.0-blue.svg)](./LICENSE)                                                                                          | Mozilla Public License 2.0                                                                                        |

## 🚀 Workflow

```mermaid
graph TD
    A([Client])
    B([updns])
    C{Rule Matching}
    D([Local Data / Cache / Upstream DNS])
    E([nftset · Optional])
    F([Return Response])

    A --> B --> C --> D --> E --> F

    style A fill:#E8F0FE,stroke:#4285F4,color:#174EA6
    style B fill:#2459A2,stroke:#174078,color:#FFFFFF
    style C fill:#FFF3CD,stroke:#E5A000,color:#805B00
    style D fill:#E6F4EA,stroke:#34A853,color:#137333
    style E fill:#F3E8FF,stroke:#A855F7,color:#6B21A8
    style F fill:#E0F2FE,stroke:#0EA5E9,color:#075985
```

`updns` processes DNS requests according to **domain matching rules**, prioritizing **blocking rules**, then querying local `Hosts` and `DHCP` data and valid cache entries, and finally deciding whether to forward the request to **upstream DNS**. Resolution results can optionally update the corresponding `nftables` sets through `nftset`, and the DNS response is ultimately returned to the client.

**Resolution fallback**: If no rule matches and no fallback rule is configured, `updns` uses the entire **upstream DNS list** for resolution.

## 💻 DNS Auditing

### A/AAAA Record Example

```text
OpenWrt → ~ # updns google.com

╭─ updns ───────────────────────────────────────────────────────────────────────────────────────────╮
│
│  DOMAIN
│  ───────────────────────────────────────────────────────────────────────────────────────────────
│  Domain       : google.com.
│  Query Type   : A / AAAA
│  Query Path   : Cache Hit
│
│  DNS RESOLUTION
│  ───────────────────────────────────────────────────────────────────────────────────────────────
│  Matched Rule : US Access
│  Upstream     : A=Google-DoH / AAAA=Google-DoH
│  Action       : IPv4 + IPv6
│  Response     : NOERROR
│
│  NFT SETS
│  ───────────────────────────────────────────────────────────────────────────────────────────────
│  IPv4         : inet/fw4/us4
│                 ✓ Contains resolved IPv4
│  IPv6         : inet/fw4/us6
│                 ✓ Contains resolved IPv6
│
│  ANSWERS
│  ───────────────────────────────────────────────────────────────────────────────────────────────
│  • 142.251.218.174
│  • 2607:f8b0:4005:80a::200e
│
╰───────────────────────────────────────────────────────────────────────────────────────────────────╯

```

### Dashboard Example

```text
OpenWrt → ~ # updns status

╭─ SERVICE ────────────────────────────────────────────────────────────────────────────────────────╮
│  Status       : Running                                                                          │
│  Listen       : :53 UDP / TCP                                                                    │
╰──────────────────────────────────────────────────────────────────────────────────────────────────╯
╭─ CACHE ──────────────────────────────────────────────────────────────────────────────────────────╮
│  Status       : Enabled                                                                          │
│  Entries      : 2048 / 2048                                                                      │
│  Record Types : A, AAAA, CNAME, HTTPS, SRV, SVCB                                                 │
│  Prefetch     : Enabled                                                                          │
╰──────────────────────────────────────────────────────────────────────────────────────────────────╯
╭─ CACHE HIT RANKING ──────────────────────────────────────────────────────────────────────────────╮
│  DOMAIN                                                                  TYPE        HIT COUNT   │
│  gateway.fe.apple-dns.cn.                                                HTTPS            1799  █│
│  k128-inapp.gslb.ksyuncdn.com.                                           HTTPS            1771  ││
│  main.vscode-cdn.net.                                                    A                1701  ││
│  main.vscode-cdn.net.                                                    AAAA             1700  ││
│  example.com.                                                            A                1643  ││
│  example.com.                                                            AAAA             1484  ││
│  _dns.resolver.arpa.                                                     SVCB             1482  ││
│  imap.mail-aipo.apple-dns.cn.                                            A                1423  ││
│  account.xiaomi.com.                                                     A                1421  ││
│  stock.xueqiu.com.                                                       A                1420  ││
│  connectivity-check.ubuntu.com.                                          A                1408  ││
│  connectivity-check.ubuntu.com.                                          AAAA             1407  ││
│  update.code.visualstudio.com.                                           A                1406  ││
│  update.code.visualstudio.com.                                           HTTPS            1397  ││
│  update.code.visualstudio.com.                                           AAAA             1387  ││
│  otheve.beacon.qq.com.                                                   A                1308  ││
│  h.trace.qq.com.                                                         A                1296  ││
│  otheve.beacon.qq.com.                                                   AAAA             1289  ││
│  h.trace.qq.com.                                                         AAAA             1284  ││
│  imap.gmail.com.                                                         A                1253  ││
│  main.vscode-cdn.net.                                                    HTTPS            1251  ││
│  www.mem.gov.cn.                                                         A                1242  ││
│  www.mem.gov.cn.                                                         AAAA             1242  ││
│  apple.com.                                                              A                1211  ││
│  zdscxx.moa.gov.cn.                                                      A                1182  ││
│  zdscxx.moa.gov.cn.                                                      AAAA             1182  ││
│  apple.com.                                                              AAAA             1176  ││
│  gateway.fe2.apple-dns.net.                                              AAAA             1159  ││
│  gateway.fe2.apple-dns.net.                                              A                1157  ││
│  gcp-us-west1-1.origin.onrender.com.cdn.cloudflare.net.                  A                1097  ││
│  weatherkit-apple-com.v.aaplimg.com.                                     A                1060  ││
╰──────────────────────────────────────────────────────────────────────────────────────────────────╯
q quit | Wheel/↑↓ PgUp/PgDn | 2048 entries | 1s
```

### Query a Specific DNS Record Type Example

```text
# MX record
OpenWrt → ~ # updns google.com MX

╭─ updns ───────────────────────────────────────────────────────────────────────────────────────────╮
│
│  DOMAIN
│  ───────────────────────────────────────────────────────────────────────────────────────────────
│  Domain       : google.com.
│  Query Type   : MX
│  Query Path   : Upstream Query
│
│  DNS RESOLUTION
│  ───────────────────────────────────────────────────────────────────────────────────────────────
│  Matched Rule : US Access
│  Upstream     : MX=Google-DoH
│  Action       : IPv4 + IPv6
│  Response     : NOERROR
│
│  NFT SETS
│  ───────────────────────────────────────────────────────────────────────────────────────────────
│  IPv4         : inet/fw4/us4
│                 — resolved IPv4 query unavailable
│  IPv6         : inet/fw4/us6
│                 — resolved IPv6 query unavailable
│
│  ANSWERS
│  ───────────────────────────────────────────────────────────────────────────────────────────────
│  • google.com. 49 IN MX 10 smtp.google.com.
│
╰───────────────────────────────────────────────────────────────────────────────────────────────────╯
```

## 🖥️ LuCI Support

After installing `updns` and the LuCI app, go to **Services → Turnout DNS** in the OpenWrt management interface to configure it.

![LuCI screenshot example](docs/assets/screenshot.en.png)

## 📦 Installation

### Version Support

The official package feed currently provides prebuilt **APK** packages only for **OpenWrt 25.12** and the corresponding architectures. Prebuilt packages are not provided for older OpenWrt major releases. To use it on another version, manually compile it using the matching OpenWrt SDK or source environment.

### Installation Steps

The following instructions apply to OpenWrt `25.12`:

```sh
# Download the package feed signing public key
wget -O /tmp/updns-public.pem https://downloads.garinasset.com/updns/openwrt/signing.pem

# Verify the expected SHA-256 checksum: 27ffe5d333a95b10c81de1279078036a00a4d169741a1f26c5e4e98e539aeb4e
sha256sum /tmp/updns-public.pem

# Install the public key
cp /tmp/updns-public.pem /etc/apk/keys/updns.pem

# Configure the package feed
. /etc/openwrt_release
echo "https://downloads.garinasset.com/updns/openwrt/${DISTRIB_RELEASE%.*}/${DISTRIB_ARCH}/packages.adb" >> /etc/apk/repositories.d/customfeeds.list

# Update the package feed and install packages
apk update
apk add updns luci-app-updns luci-i18n-updns-zh-cn
```

Do not use `--allow-untrusted` to install packages from the feed, as this could bypass package trust verification. After upgrading firmware or changing the device architecture, recheck the feed URL and package compatibility.

## 📖 Detailed Documentation

See [docs/GUIDE.en.md](./docs/GUIDE.en.md) for complete feature descriptions, build and installation instructions, configuration, CLI usage, and development guidance.

## 📚 Official Documentation

[Go](https://go.dev/doc/) ·
[miekg/dns](https://pkg.go.dev/github.com/miekg/dns) ·
[OpenWrt](https://openwrt.org/docs/start) ·
[OpenWrt SDK](https://openwrt.org/docs/guide-developer/toolchain/using_the_sdk) ·
[UCI](https://openwrt.org/docs/guide-user/base-system/uci) ·
[dnsmasq](https://openwrt.org/docs/guide-user/base-system/dhcp) ·
[procd](https://openwrt.org/docs/guide-developer/procd-init-scripts) ·
[rpcd / ubus](https://openwrt.org/docs/techref/ubus) ·
[nftables](https://wiki.nftables.org/) ·
[LuCI](https://github.com/openwrt/luci/wiki) ·
[DoT RFC 7858](https://datatracker.ietf.org/doc/html/rfc7858) ·
[DoH RFC 8484](https://datatracker.ietf.org/doc/html/rfc8484)

## License and Commercial Support

This project is released under the [Mozilla Public License 2.0 (MPL-2.0)](./LICENSE), permitting personal and commercial use. When distributing or modifying MPL-covered code, comply with the license requirements for preserving notices and making the corresponding source code available. Third-party component licenses are listed in [THIRD_PARTY_NOTICES.md](./THIRD_PARTY_NOTICES.md).

OpenWrt binary packages and their corresponding versioned source archives are available from the [download site](https://downloads.garinasset.com/updns/openwrt/).

For paid technical support or custom development, contact contact@garinasset.com.
