# Turnout DNS

[简体中文](./README.md) | **English**

Turnout DNS (application name: `updns`) is a local DNS server for `OpenWrt`. Compared with `dnsmasq`, it provides more flexible DNS routing and seamless integration with `NFT sets`. In addition, it supports `DoT`and`DoH`, along with features such as **proactive prefetching**, **ad blocking**, and **DNS auditing**.

On your OpenWrt network, updns can run as a standalone local DNS server or as the upstream DNS server of dnsmasq.

## 🧩 Tech Stack

| Technology                                                                                                                                                            | Purpose                                                                                                           |
| --------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------- |
| [![Go](https://img.shields.io/badge/Go-00ADD8?logo=go&logoColor=white)](https://go.dev/)                                                                               | Backend language; compiles to a single executable implementing the DNS service, rule matching, and caching        |
| [![miekg/dns](https://img.shields.io/badge/miekg%2Fdns-00ADD8?logo=go&logoColor=white)](https://github.com/miekg/dns)                                                  | Go DNS library for message parsing, UDP/TCP serving, and upstream queries                                         |
| [![DoT](<https://img.shields.io/badge/DoT-DNS%20over%20TLS-4285F4>)](https://datatracker.ietf.org/doc/html/rfc7858)                                                    | Encrypted upstream DNS transport over TLS                                                                         |
| [![DoH](<https://img.shields.io/badge/DoH-DNS%20over%20HTTPS-4285F4>)](https://datatracker.ietf.org/doc/html/rfc8484)                                                  | Upstream DNS transport over HTTPS                                                                                 |
| [![OpenWrt](https://img.shields.io/badge/OpenWrt-00B5E2?logo=openwrt&logoColor=white)](https://openwrt.org/)                                                           | Target platform, providing the router OS, packages, and service management                                        |
| [![APK](<https://img.shields.io/badge/APK-OpenWrt%20Packages-00B5E2?logo=openwrt&logoColor=white>)](https://openwrt.org/docs/guide-user/additional-software/apk)       | Package format used by OpenWrt 25.12 and later; distributes the backend, LuCI app, and Chinese translation        |
| [![OpenWrt SDK](<https://img.shields.io/badge/OpenWrt%20SDK-00B5E2?logo=openwrt&logoColor=white>)](https://openwrt.org/docs/guide-developer/toolchain/using_the_sdk)   | Cross-compilation and packaging toolchain for building APKs on Linux x86_64                                       |
| [![UCI](<https://img.shields.io/badge/UCI-OpenWrt%20Config-00B5E2?logo=openwrt&logoColor=white>)](https://openwrt.org/docs/guide-user/base-system/uci)                 | OpenWrt configuration interface for the port, upstreams, domain lists, and rules                                  |
| [![dnsmasq](<https://img.shields.io/badge/dnsmasq-DNS%20Forwarder-00B5E2?logo=openwrt&logoColor=white>)](https://openwrt.org/docs/guide-user/base-system/dhcp)         | Optional forwarding integration: dnsmasq can forward queries to updns                                             |
| [![procd](<https://img.shields.io/badge/procd-init%20%26%20process-00B5E2?logo=openwrt&logoColor=white>)](https://openwrt.org/docs/guide-developer/procd-init-scripts) | OpenWrt process manager for service start/stop, supervision, and log collection                                   |
| [![nftables](https://img.shields.io/badge/nftables-Netfilter-0F4C81)](https://netfilter.org/projects/nftables/)                                                        | Optional Linux firewall integration; rules add applicable resolved addresses to nft sets for routing or filtering |
| [![LuCI](<https://img.shields.io/badge/LuCI-Web%20UI-00B5E2?logo=openwrt&logoColor=white>)](https://github.com/openwrt/luci)                                           | OpenWrt web UI framework for updns configuration and Chinese localization                                         |
| [![rpcd / ubus](<https://img.shields.io/badge/rpcd%20%2F%20ubus-OpenWrt%20RPC-00B5E2?logo=openwrt&logoColor=white>)](https://openwrt.org/docs/techref/ubus)            | LuCI/OpenWrt RPC interfaces for reading runtime status and required files                                         |
| [![JavaScript](https://img.shields.io/badge/JavaScript-F7DF1E?logo=javascript&logoColor=black)](https://developer.mozilla.org/docs/Web/JavaScript)                     | LuCI view logic for rule editing, dynamic selectors, and runtime status                                           |
| [![gettext](https://img.shields.io/badge/gettext-PO-A42E2B?logo=gnu&logoColor=white)](https://www.gnu.org/software/gettext/)                                           | Internationalization format for Simplified Chinese UI text                                                        |
| [![GitHub](https://img.shields.io/badge/GitHub-181717?logo=github&logoColor=white)](https://github.com/)                                                               | Source hosting and version control                                                                                |
| [![GitHub Actions](<https://img.shields.io/badge/GitHub%20Actions-2088FF?logo=githubactions&logoColor=white>)](https://docs.github.com/en/actions)                     | CI/CD automation for automatically deploying code changes to the production server                                |
| [![MPL-2.0](https://img.shields.io/badge/license-MPL--2.0-blue.svg)](./LICENSE)                                                                                          | Mozilla Public License 2.0; commercial use is permitted                                                           |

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

`updns` processes DNS requests according to **domain-matching rules**, prioritizing **blocking rules**, followed by `Hosts`, local `DHCP` records, and valid cache entries. Finally, it determines whether to forward queries to **upstream DNS servers** as needed. Resolution results can optionally be synchronized with `nftset` to update the corresponding `nftables` sets. Finally, the DNS response is returned to the client.

**Resolution Fallback Mechanism**: If no rules match and no fallback rule is configured, the entire **upstream DNS list** is used as the default resolution source.

## 💻 DNS Auditing

### Audit A/AAAA Records

```sh
updns <domain>
```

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

### Runtime Dashboard

Use the interactive terminal interface to view the service status, DNS cache statistics, proactive prefetching status, and cache hit rankings in real time.

```sh
updns status
```

### Audit a Specific DNS Record Type

```sh
# For example, an MX record
updns example.com MX
```

## 🖥️ LuCI Support

After installing updns and its LuCI app, open **Services → Turnout DNS** in the OpenWrt web interface.

## 📦 Installation

### Version Support

The official package repository currently provides prebuilt **APK** packages only for **OpenWrt 25.12**, with architecture-specific builds. Prebuilt packages are not currently available for historical major OpenWrt releases. On other versions, you must manually build the packages using the corresponding OpenWrt SDK or source tree.

### Installation Steps

The following instructions apply to OpenWrt `25.12`:

```sh

# Download the repository signing public key
wget -O /tmp/updns-public.pem https://downloads.garinasset.com/updns/openwrt/signing.pem

# Verify the public key SHA-256 checksum: 27ffe5d333a95b10c81de1279078036a00a4d169741a1f26c5e4e98e539aeb4e
sha256sum /tmp/updns-public.pem

# Install the public key
cp /tmp/updns-public.pem /etc/apk/keys/updns.pem

# Configure the package repository
. /etc/openwrt_release
RELEASE="${DISTRIB_RELEASE%.*}"
ARCH="$(apk --print-arch)"
echo "https://downloads.garinasset.com/updns/openwrt/${RELEASE}/${ARCH}/packages.adb" >> /etc/apk/repositories.d/customfeeds.list

# Update package indexes and install packages
apk update
apk add updns luci-app-updns luci-i18n-updns-zh-cn
```

Do not use --allow-untrusted when installing packages from the repository to ensure package signature verification and trusted package sources.After upgrading the firmware or changing the device architecture, recheck the repository URL and package compatibility.

## 📖 Detailed Documentation

See [docs/GUIDE.en.md](./docs/GUIDE.en.md) for complete functionality, build and installation instructions, configuration, CLI usage, and development guidance.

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

## License and commercial support

This project is distributed under the [Mozilla Public License 2.0 (MPL-2.0)](./LICENSE), which permits personal and commercial use. When distributing or modifying MPL-covered code, comply with the license requirements to retain notices and make the corresponding source available. Third-party component licenses are listed in [THIRD_PARTY_NOTICES.md](./THIRD_PARTY_NOTICES.md).

This license change does not retroactively alter licenses granted for previously distributed versions; those versions remain subject to the license accompanying them.

OpenWrt binaries and their corresponding versioned source archives are available from the [download site](https://downloads.garinasset.com/updns/openwrt/).

For paid technical support or custom development, contact contact@garinasset.com to discuss scope and fees.
