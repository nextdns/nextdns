package config

import (
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"time"

	"github.com/nextdns/nextdns/host"
	"github.com/nextdns/nextdns/host/service"
)

type Config struct {
	File                        string
	Listens                     []string
	Control                     string
	ConfigDeprecated            Profiles
	Profile                     Profiles
	Forwarders                  Forwarders
	LogQueries                  bool
	CacheSize                   string
	CacheMetrics                bool
	CacheMaxAge                 time.Duration
	MaxTTL                      time.Duration
	ReportClientInfo            bool
	DiscoveryDNS                string
	MDNS                        string
	DetectCaptivePortals        bool
	DisableUnsecureDNSFallback  bool
	BogusPriv                   bool
	UseHosts                    bool
	Timeout                     time.Duration
	MaxInflightRequests         uint
	MaxInflightUpstreamRequests uint
	SetupRouter                 bool
	AutoActivate                bool
	Debug                       bool
}

// Validate checks constraints between configuration values.
func (c *Config) Validate() error {
	if c.MaxInflightUpstreamRequests == 0 {
		return fmt.Errorf("max-inflight-upstream-requests must be greater than zero")
	}
	proxyLimit := c.MaxInflightRequests
	if proxyLimit == 0 {
		proxyLimit = 256
	}
	maxUpstreamLimit := proxyLimit / 2
	if maxUpstreamLimit == 0 {
		maxUpstreamLimit = 1
	}
	if c.MaxInflightUpstreamRequests > maxUpstreamLimit {
		return fmt.Errorf("max-inflight-upstream-requests must not exceed %d when max-inflight-requests is %d", maxUpstreamLimit, proxyLimit)
	}
	return nil
}

func (c *Config) Parse(cmd string, args []string, useStorage bool) {
	if cmd == "" {
		cmd = os.Args[0]
	}
	fs := c.flagSet(cmd)
	fs.Parse(args, useStorage)
	defaultListen := "localhost:53"
	if runtime.GOOS == "windows" {
		defaultListen = "127.0.0.1:53"
	}
	if len(c.Listens) == 0 {
		c.Listens = []string{defaultListen}
	} else {
		if c.SetupRouter && (len(c.Listens) > 1 || c.Listens[0] != defaultListen) {
			fmt.Fprintln(fs.flag.Output(), "WARNING: listen is ignored when setup-router is enabled")
		}
	}
}

func (c *Config) Save() error {
	fs := c.flagSet("")
	cs, err := fs.storer()
	if err != nil {
		return err
	}
	return cs.SaveConfig(fs.storage)
}

func (c *Config) Write(w io.Writer) error {
	fs := c.flagSet("")
	for name, entry := range fs.storage {
		if entry, ok := entry.(service.ConfigListEntry); ok {
			for _, value := range entry.Strings() {
				if _, err := fmt.Fprintf(w, "%s %s\n", name, value); err != nil {
					return err
				}
			}
			continue
		}
		if _, err := fmt.Fprintf(w, "%s %s\n", name, entry.String()); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) flagSet(cmd string) flagSet {
	fs := flagSet{
		config:  c,
		storage: map[string]service.ConfigEntry{},
	}
	if cmd != "" {
		fs.flag = flag.NewFlagSet(" "+cmd, flag.ExitOnError)
		fs.flag.StringVar(&c.File, "config-file", "", "Custom path to configuration file.")
	}
	fs.BoolVar(&c.Debug, "debug", false, "Enable debug logs.")
	fs.StringsVar(&c.Listens, "listen", "Listen address for UDP DNS proxy server.")
	fs.StringVar(&c.Control, "control", DefaultControl, "Address to the control socket.")
	fs.Var(&c.ConfigDeprecated, "config", "deprecated, use -profile instead")
	fs.Var(&c.Profile, "profile",
		"NextDNS custom profile id.\n"+
			"\n"+
			"The profile id can be prefixed with a condition that is match for\n"+
			"each query:\n"+
			"* 10.0.3.0/24=c2ke6y: A CIDR can be used to restrict a profile to\n"+
			"  a subnet.\n"+
			"* 2001:0DB8::/64=c2ke6y: An IPv6 CIDR.\n"+
			"* 00:1c:42:2e:60:4a=c2ke6y: A MAC address can be used to restrict\n"+
			"  profile to a specific host on the LAN.\n"+
			"* eth0=c2ke6y: An interface name can be used to restrict a profile\n"+
			"  to all hosts behind this interface. Addresses are refreshed on network changes.\n"+
			"  If the interface is unavailable, the rule matches no queries.\n"+
			"  Until the first scan succeeds, interface rules are skipped.\n"+
			"* @alice=c2ke6y: On macOS, Windows and Linux (systemd-logind), the\n"+
			"  active interactive user can be used to pick a profile for localhost requests.\n"+
			"\n"+
			"This parameter can be repeated. The first match wins.")
	fs.Var(&c.Forwarders, "forwarder",
		"A DNS server to use for a specified domain.\n"+
			"\n"+
			"Forwarders can be defined to send proxy DNS traffic to an alternative\n"+
			"DNS upstream resolver for specific domains. The format of this parameter\n"+
			"is [DOMAIN=]SERVER_ADDR[,SERVER_ADDR...].\n"+
			"\n"+
			"A SERVER_ADDR can ben either an IP[:PORT] for DNS53 (unencrypted UDP,\n"+
			"TCP), or a HTTPS URL for a DNS over HTTPS server. For DoH, a bootstrap\n"+
			"IP can be specified as follow: https://dns.nextdns.io#45.90.28.0.\n"+
			"Several servers can be specified, separated by commas to implement\n"+
			"failover."+
			"\n"+
			"This parameter can be repeated. The first match wins.")
	fs.BoolVar(&c.LogQueries, "log-queries", false, "Log DNS queries.")
	fs.StringVar(&c.CacheSize, "cache-size", "0",
		"Set the size of the cache in byte. Use 0 to disable caching. The value\n"+
			"can be expressed with unit like kB, MB, GB. The cache is automatically\n"+
			"flushed when the pointed profile is updated.")
	fs.BoolVar(&c.CacheMetrics, "cache-metrics", false,
		"Enable cache metrics collection for the control socket.\n"+
			"\n"+
			"Collecting metrics adds a small CPU and memory overhead.")
	fs.DurationVar(&c.CacheMaxAge, "cache-max-age", 0,
		"If set to greater than 0, a cached entry will be considered stale after\n"+
			"this duration, even if the record's TTL is higher.")
	fs.DurationVar(&c.MaxTTL, "max-ttl", 0,
		"If set to greater than 0, defines the maximum TTL value that will be\n"+
			"handed out to clients. The specified maximum TTL will be given to\n"+
			"clients instead of the true TTL value if it is lower. The true TTL\n"+
			"value is however kept in the cache to evaluate cache entries\n"+
			"freshness. This is best used in conjunction with the cache to force\n"+
			"clients not to rely on their own cache in order to pick up\n"+
			"profile changes faster.")
	fs.BoolVar(&c.ReportClientInfo, "report-client-info", false,
		"Embed clients information with queries.")
	fs.StringVar(&c.DiscoveryDNS, "discovery-dns", "",
		"The address of a DNS server to be used to discover client names.\n"+
			"If not defined, the address learned via DHCP will be used. This setting\n"+
			"is only active if report-client-info is set to true.")
	fs.StringVar(&c.MDNS, "mdns", "all",
		"Enable mDNS to discover client information and serve mDNS learned names over DNS.\n"+
			"Use \"all\" to listen on all interface or an interface name to limit mDNS on a\n"+
			"specific network interface. Use \"disabled\" to disable mDNS altogether.")
	fs.BoolVar(&c.DetectCaptivePortals, "detect-captive-portals", false,
		"Allow plaintext DNS whenever DoH is unavailable, for example to sign\n"+
			"in to a captive portal. Disabled by default.\n"+
			"\n"+
			"By default, plaintext fallback is limited to clock recovery during\n"+
			"the first ten minutes after startup. All DoH endpoints must fail, a\n"+
			"probe must report a certificate that is not yet valid, and the clock\n"+
			"must predate the embedded build time. Recovery stops when the clock\n"+
			"reaches that time, the certificate becomes valid, or DoH connects.\n"+
			"Network changes do not restart the window. Builds without a timestamp\n"+
			"skip clock recovery.\n"+
			"\n"+
			"Either mode lets the network read ordinary client queries and alter\n"+
			"answers while plaintext fallback is active.")
	fs.BoolVar(&c.DisableUnsecureDNSFallback, "disable-unsecure-dns-fallback", false,
		"Disable all plaintext DNS fallback for NextDNS. Defaults to false.\n"+
			"This overrides -detect-captive-portals and disables clock recovery.\n"+
			"Routers without a battery-backed clock may lose both DNS and time\n"+
			"sync at startup if they need DNS to find their NTP server.\n"+
			"Encrypted DoH failover and configured forwarders are unaffected.")
	fs.BoolVar(new(bool), "hardened-privacy", false, "Deprecated.")
	fs.BoolVar(&c.BogusPriv, "bogus-priv", true,
		"Bogus private reverse lookups.\n"+
			"\n"+
			"All reverse lookups for private IP ranges (ie 192.168.x.x, etc.) are\n"+
			"answered with \"no such domain\" rather than being forwarded upstream.\n"+
			"The set of prefixes affected is the list given in RFC6303, for IPv4\n"+
			"and IPv6.")
	fs.BoolVar(&c.UseHosts, "use-hosts", true,
		"Lookup /etc/hosts before sending queries to upstream resolver.")
	fs.DurationVar(&c.Timeout, "timeout", 5*time.Second, "Maximum duration allowed for a request before failing.")
	fs.UintVar(&c.MaxInflightRequests, "max-inflight-requests", 256,
		"Maximum number of inflight requests handled by the proxy. No additional\n"+
			"requests will be processed after this threshold is met. Increasing\n"+
			"this value can reduce latency in case of burst of requests but it can\n"+
			"also increase significantly memory usage.")
	fs.UintVar(&c.MaxInflightUpstreamRequests, "max-inflight-upstream-requests", 32,
		"Maximum number of concurrent network query requests allowed for each upstream\n"+
			"resolver. Cached and local answers do not count toward this limit. When\n"+
			"the limit is reached, additional requests for that resolver fail fast.\n"+
			"The value must not exceed half of max-inflight-requests, reserving proxy-wide\n"+
			"capacity for other answers.")
	fs.BoolVar(&c.SetupRouter, "setup-router", false,
		"Automatically configure NextDNS for a router setup.\n"+
			"Common types of router are detected to integrate gracefully. Changes\n"+
			"applies are undone on daemon exit. The listen option is ignored when\n"+
			"this option is used.")
	fs.BoolVar(&c.AutoActivate, "auto-activate", false,
		"Run activate at startup and deactivate on exit.")
	return fs
}

type multiStringValue []string

func (s *multiStringValue) String() string {
	return fmt.Sprint(*s)
}

func (s *multiStringValue) Strings() []string {
	return *s
}

func (s *multiStringValue) Set(value string) error {
	if slices.Contains(*s, value) {
		return nil
	}
	*s = append(*s, value)
	return nil
}

// flagSet wraps a Config to make it interact with both flag and service.Config
// packages at the same time. This way settings can be changed via command line
// arguments and stored on disk using using the service package.
type flagSet struct {
	config  *Config
	flag    *flag.FlagSet
	storage map[string]service.ConfigEntry
}

func (fs flagSet) Parse(args []string, useStorage bool) {
	// Parse a copy of args to get the config file.
	_ = fs.flag.Parse(append([]string{}, args...))
	if useStorage || fs.config.File != "" {
		cs, err := fs.storer()
		if err != nil {
			fmt.Fprintln(fs.flag.Output(), err)
			os.Exit(2)
		}
		if err = cs.LoadConfig(fs.storage); err != nil {
			fmt.Fprintln(fs.flag.Output(), err)
			os.Exit(2)
		}
	}

	// Migrate from config to profile
	if len(fs.config.ConfigDeprecated) > 0 {
		fs.config.Profile = append(fs.config.Profile, fs.config.ConfigDeprecated...)
		fs.config.ConfigDeprecated = nil
	}
	for i, arg := range args {
		if arg == "-config" {
			args[i] = "-profile"
		}
	}

	_ = fs.flag.Parse(args)
	if len(fs.flag.Args()) > 0 {
		fmt.Fprintf(fs.flag.Output(), "Unrecognized parameter: %v\n", fs.flag.Args()[0])
		fs.flag.PrintDefaults()
		os.Exit(2)
	}
}

func (fs flagSet) StringsVar(p *[]string, name string, usage string) {
	f := (*multiStringValue)(p)
	if fs.flag != nil {
		fs.flag.Var(f, name, usage)
	}
	fs.storage[name] = f
}

func (fs flagSet) StringVar(p *string, name string, value string, usage string) {
	if fs.flag != nil {
		fs.flag.StringVar(p, name, value, usage)
	}
	fs.storage[name] = service.ConfigValue{Value: p, Default: value}
}

func (fs flagSet) BoolVar(p *bool, name string, value bool, usage string) {
	if fs.flag != nil {
		fs.flag.BoolVar(p, name, value, usage)
	}
	fs.storage[name] = service.ConfigFlag{Value: p, Default: value}
}

func (fs flagSet) DurationVar(p *time.Duration, name string, value time.Duration, usage string) {
	if fs.flag != nil {
		fs.flag.DurationVar(p, name, value, usage)
	}
	fs.storage[name] = service.ConfigDuration{Value: p, Default: value}
}

func (fs flagSet) UintVar(p *uint, name string, value uint, usage string) {
	if fs.flag != nil {
		fs.flag.UintVar(p, name, value, usage)
	}
	fs.storage[name] = service.ConfigUint{Value: p, Default: value}
}

func (fs flagSet) Var(value flag.Value, name string, usage string) {
	if fs.flag != nil {
		fs.flag.Var(value, name, usage)
	}
	fs.storage[name] = value
}

func (fs flagSet) storer() (service.ConfigStorer, error) {
	if file := fs.config.File; file != "" {
		// If config file is not provided, use system's default config manager.
		return service.ConfigFileStorer{File: file}, nil
	}
	return host.NewService(service.Config{Name: "nextdns"})
}
