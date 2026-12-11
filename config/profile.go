package config

import (
	"bytes"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/nextdns/nextdns/netstatus"
)

// profile defines a profile ID with some optional conditions.
type profile struct {
	ID      string
	Prefix  *net.IPNet
	MAC     net.HardwareAddr
	Iface   string
	DestIPs []net.IP
	User    string
}

// newConfig parses a configuration id with an optional condition.
func newConfig(v string) (profile, error) {
	before, after, ok := strings.Cut(v, "=")
	if !ok {
		return profile{ID: v}, nil
	}

	cond := strings.TrimSpace(before)
	conf := strings.TrimSpace(after)
	c := profile{ID: conf}

	if u, ok := strings.CutPrefix(cond, "@"); ok {
		if u == "" {
			return profile{}, fmt.Errorf("%s: invalid user condition format", cond)
		}
		c.User = u
	} else if _, ipnet, err := net.ParseCIDR(cond); err == nil {
		c.Prefix = ipnet
	} else if ip := net.ParseIP(cond); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			c.Prefix = &net.IPNet{
				IP:   ip4,
				Mask: net.CIDRMask(32, 32),
			}
		} else {
			c.Prefix = &net.IPNet{
				IP:   ip.To16(),
				Mask: net.CIDRMask(128, 128),
			}
		}
	} else if mac, err := net.ParseMAC(cond); err == nil {
		c.MAC = mac
	} else {
		if cond == "" || strings.Contains(cond, " #") || strings.ContainsAny(cond, "\x00\r\n") {
			return profile{}, fmt.Errorf("%q: invalid interface condition", cond)
		}
		// Reject malformed address literals while allowing interface names such as
		// "LAN: Office" to be configured before the interface exists.
		addr, _, hasMask := strings.Cut(cond, "/")
		if (hasMask && net.ParseIP(addr) != nil) || strings.Count(cond, ":") > 1 {
			return profile{}, fmt.Errorf("%s: invalid condition format", cond)
		}
		c.Iface = cond
	}
	return c, nil
}

func (p *profile) setInterfaceIPs(ifaces []netstatus.Interface) {
	p.DestIPs = nil
	for _, iface := range ifaces {
		if iface.Name != p.Iface {
			continue
		}
		for _, addr := range iface.Addrs {
			if ipnet, ok := addr.(*net.IPNet); ok {
				p.DestIPs = append(p.DestIPs, ipnet.IP)
			}
		}
		return
	}
}

// Match returns true if the rule matches ip or interface and mac.
func (p profile) Match(sourceIP, destIP net.IP, mac net.HardwareAddr, user string) bool {
	if p.User != "" {
		if user == "" {
			return false
		}
		if p.User != user {
			return false
		}
	}
	if p.Prefix != nil {
		if sourceIP == nil {
			return false
		}
		if !p.Prefix.Contains(sourceIP) {
			return false
		}
	}
	if len(p.MAC) > 0 {
		if len(mac) == 0 {
			return false
		}
		if !bytes.Equal(p.MAC, mac) {
			return false
		}
	}
	// An interface rule with no address matches nothing.
	if p.Iface != "" {
		if destIP == nil {
			return false
		}
		for i := range p.DestIPs {
			if p.DestIPs[i].Equal(destIP) {
				return true
			}
		}
		return false
	}
	return true
}

func (p profile) isDefault() bool {
	return p.Prefix == nil && len(p.MAC) == 0 && p.Iface == "" && p.User == ""
}

func (p profile) String() string {
	if p.User != "" {
		return fmt.Sprintf("@%s=%s", p.User, p.ID)
	}
	if p.MAC != nil {
		return fmt.Sprintf("%s=%s", p.MAC, p.ID)
	}
	if p.Prefix != nil {
		return fmt.Sprintf("%s=%s", p.Prefix, p.ID)
	}
	if p.Iface != "" {
		return fmt.Sprintf("%s=%s", p.Iface, p.ID)
	}
	return p.ID
}

// Profiles is a list of profile with rules.
type Profiles []profile

// Get returns the configuration matching the ip and mac conditions.
func (ps *Profiles) Get(sourceIP, destIP net.IP, mac net.HardwareAddr) string {
	return ps.get(sourceIP, destIP, mac, "")
}

// GetWithUser returns the configuration matching ip, mac and user conditions.
func (ps *Profiles) GetWithUser(sourceIP, destIP net.IP, mac net.HardwareAddr, user string) string {
	return ps.get(sourceIP, destIP, mac, user)
}

func (ps *Profiles) get(sourceIP, destIP net.IP, mac net.HardwareAddr, user string) string {
	var def string
	for _, p := range *ps {
		if p.Match(sourceIP, destIP, mac, user) {
			if p.isDefault() {
				def = p.ID
				continue
			}
			return p.ID
		}
	}
	return def
}

func (ps Profiles) HasInterfaceRules() bool {
	return slices.ContainsFunc(ps, func(p profile) bool { return p.Iface != "" })
}

// NeedsInterfaces reports whether an interface rule could affect this query.
// An earlier source or MAC match is conclusive even before addresses are known.
func (ps Profiles) NeedsInterfaces(sourceIP, destIP net.IP, mac net.HardwareAddr) bool {
	if destIP == nil {
		return false
	}
	for _, p := range ps {
		if p.Iface != "" {
			return true
		}
		if !p.isDefault() && p.Match(sourceIP, destIP, mac, "") {
			return false
		}
	}
	return false
}

// WithInterfaces returns a copy with interface rules matched against the snapshot.
func (ps Profiles) WithInterfaces(ifaces []netstatus.Interface) Profiles {
	updated := slices.Clone(ps)
	for i := range updated {
		if updated[i].Iface != "" {
			updated[i].setInterfaceIPs(ifaces)
		}
	}
	return updated
}

func (ps *Profiles) HasUserRules() bool {
	for _, p := range *ps {
		if p.User != "" {
			return true
		}
	}
	return false
}

// String is the method to format the flag's value
func (ps *Profiles) String() string {
	return fmt.Sprint(*ps)
}

func (ps *Profiles) Strings() []string {
	if ps == nil {
		return nil
	}
	var s []string
	for _, p := range *ps {
		s = append(s, p.String())
	}
	return s
}

// Set is the method to set the flag value, part of the flag.Value interface.
func (ps *Profiles) Set(value string) error {
	p, err := newConfig(value)
	if err != nil {
		return err
	}
	// Replace if c match the same criteria of an existing config
	for i, _p := range *ps {
		if (p.User != "" && p.User == _p.User) ||
			(p.MAC != nil && _p.MAC != nil && bytes.Equal(p.MAC, _p.MAC)) ||
			(p.Iface != "" && p.Iface == _p.Iface) ||
			(p.Prefix != nil && _p.Prefix != nil && p.Prefix.String() == _p.Prefix.String()) ||
			(p.isDefault() && _p.isDefault()) {
			(*ps)[i] = p
			return nil
		}
	}
	*ps = append(*ps, p)
	return nil
}
