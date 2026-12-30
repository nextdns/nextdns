# NextDNS CLI Client

NextDNS CLI is a command-line tool that allows you to use [NextDNS](https://nextdns.io)'s DNS-over-HTTPS (DoH) service with advanced capabilities. Although the most advanced features will only work with NextDNS, this program can work as a client for any DoH provider or a mix of NextDNS + another DNS (split horizon).

This CLI is mostly aimed at routers and UNIX based systems, but it is also a great client for Windows and macOS, especially for people who prefer a fully open-source client and don't mind the lack of a GUI.

See the [wiki](https://github.com/nextdns/nextdns/wiki) for installation and usage instructions.

### DNS fallback and startup clock recovery

By default, if DNS over HTTPS (DoH) is unavailable, lookups that need NextDNS
fail. Blocking DoH or changing networks does not enable plaintext DNS.

There is one exception for devices that need DNS to set their clock. During
the first ten minutes after startup, NextDNS can use plaintext DNS only if
all DoH endpoints fail, a DoH probe reports a certificate that is not yet
valid, and the system clock predates the binary's build time. Recovery ends
when the clock reaches the build time or the certificate's start date,
DoH connects, or the ten minutes elapse, whichever comes first. Network
changes never restart the window. Builds without an embedded timestamp
skip this exception.

- `-detect-captive-portals=true` allows plaintext DNS whenever DoH is
  unavailable, for example to sign in to a hotel network. The default is
  `false`.
- `-disable-fallback=true` prevents all plaintext fallback for NextDNS,
  including clock recovery, even when `-detect-captive-portals=true`. The
  default is `false`. This setting leaves encrypted DoH failover and
  explicitly configured forwarders unchanged.

**Privacy.** Both fallback modes can send ordinary client queries over
plaintext DNS. The network can read those queries and alter the answers.

**Routers without a battery-backed real-time clock (RTC).** After a power
loss, the router may need DNS to resolve its NTP server's hostname, while
DoH needs the correct time to verify TLS certificates. Disabling fallback
can leave both DNS and time synchronization unavailable. Before enabling
`-disable-fallback`, make sure the router can set its clock independently,
for example by configuring a trusted NTP server by IP address.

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
