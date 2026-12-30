# NextDNS CLI Client

NextDNS CLI is a command-line tool that allows you to use [NextDNS](https://nextdns.io)'s DNS-over-HTTPS (DoH) service with advanced capabilities. Although the most advanced features will only work with NextDNS, this program can work as a client for any DoH provider or a mix of NextDNS + another DNS (split horizon).

This CLI is mostly aimed at routers and UNIX based systems, but it is also a great client for Windows and macOS, especially for people who prefer a fully open-source client and don't mind the lack of a GUI.

See the [wiki](https://github.com/nextdns/nextdns/wiki) for installation and usage instructions.

### DNS fallback after upgrading

NextDNS no longer allows plaintext DNS by default during the first ten minutes
after startup or a network change. If DoH is unavailable, lookups that need
NextDNS can fail until the encrypted connection recovers.

Before upgrading a router, check how it sets its clock after a power loss.
An incorrect clock can prevent DoH certificate validation. If the router
needs NextDNS to resolve its NTP server's hostname, it may then be unable
to set the time. Use a battery-backed clock or configure a trusted NTP
server by IP address so the router can set its clock without DNS.

If you need plaintext DNS to sign in to a captive portal or set the clock,
`-detect-captive-portals=true` allows fallback whenever DoH is unavailable.
This applies to ordinary client queries too. A network that blocks DoH can
then read those queries and alter the answers. To restore the default, set
`-detect-captive-portals=false`.

### Shell completion

```sh
nextdns completion bash | sudo tee /etc/bash_completion.d/nextdns
nextdns completion zsh  > "${fpath[1]}/_nextdns"
nextdns completion fish > ~/.config/fish/completions/nextdns.fish
```

### TCP query limits

The proxy accepts up to 128 TCP connections across all listeners. Each
connection can process four queries at once. If more queries arrive, the
proxy queues up to 32 additional queries totaling at most 65,535 payload
bytes. Exceeding either queue limit closes that connection.

Queued queries and idle connections do not count toward
`-max-inflight-requests`. The `-timeout` setting applies when resolution
starts. Disconnecting cancels outstanding lookups and discards queued queries.

### Cache diagnostics

Use `nextdns cache-stats` for cache diagnostics. The `cache-keys` command has been
removed.

### Interface-based profiles

A rule such as `-profile tun0=abc123` matches queries received on the addresses of
that interface. If the interface is absent or has no addresses, other profile rules
continue to apply. NextDNS checks for interface changes every ten seconds and
updates the rule when the interface appears, disappears, or changes addresses.

The first interface scan runs in the background. Until it succeeds, NextDNS skips
interface rules and uses the next matching rule or the configured default. After
a successful scan, interface rules participate in their configured order. If a
later scan fails, NextDNS keeps using the last complete snapshot.

On Windows, UDP queries use the other profile rules because the UDP listener
does not supply the destination address needed for interface matching.

### OpenWrt IPv6 relay DNS

With `setup-router` enabled, NextDNS replaces the IPv6 DNS servers advertised by
OpenWrt's downstream RA/DHCPv6 relay or hybrid interfaces with a local router
address. This applies both when dnsmasq forwards to NextDNS and when NextDNS
serves port 53 directly. Explicit IPv4 DNS entries and the upstream master
interface are preserved.

The override requires odhcpd, netifd and rpcd's UCI interface (`ubus call uci get
'{"config":"dhcp"}'`). NextDNS prefers a local ULA and falls back to a link-local
address, checking UDP and TCP DNS before advertising it. Readiness checks retry
for up to five seconds per interface while dnsmasq starts, and stop on shutdown.
If the interface is down or no suitable resolver responds, setup reports an error
and leaves the original IPv6 DNS configuration in place. Restart NextDNS once the
interface is ready.

Original DNS options are saved in `/etc/nextdns-openwrt-relay.json` before changes
are applied. Shutdown restores those options, including their original UCI types,
unless they have subsequently been edited or the interface has been replaced.
The recovery file survives daemon restarts/reboots. Startup recovers it before
configuring dnsmasq, and retains it if restoration fails. It is removed only after UCI commit and odhcpd reload succeed.

Clients may retain earlier DNS advertisements until their lifetimes expire or
network configuration is renewed. This uses odhcpd's rewriting of existing RDNSS
and DHCPv6 DNS options; it does not intercept hardcoded DNS, add missing upstream
DNS options, or rewrite authenticated DHCPv6 replies. Router firewall rules must
allow clients to reach the advertised address on UDP and TCP port 53.

Run the unit and failure-path tests with `go test ./router/openwrt`. To check
actual UCI/rpcd list replacement and restoration in a disposable OpenWrt 24.10.7
container, run `router/openwrt/testdata/relay-integration.sh` (requires Go and
Docker). This container test does not exercise client-visible RA/DHCPv6 packets;
validate those on a routed test network before deployment.
