package config

import (
	"net"
	"reflect"
	"testing"

	"github.com/nextdns/nextdns/netstatus"
)

func TestProfiles_Get(t *testing.T) {
	type args struct {
		sourceIP net.IP
		destIP   net.IP
		mac      net.HardwareAddr
	}
	parseMAC := func(mac string) net.HardwareAddr {
		m, err := net.ParseMAC(mac)
		if err != nil {
			panic(err.Error())
		}
		return m
	}
	tests := []struct {
		name     string
		profiles []string
		args     args
		want     string
	}{
		{"PrefixMatch",
			[]string{
				"10.10.10.128/27=profile1",
				"28:a0:2b:56:e9:66=profile2",
				"10.10.10.0/27=profile3",
				"profile4",
			},
			args{sourceIP: net.ParseIP("10.10.10.21"), destIP: net.ParseIP("10.10.10.1"), mac: parseMAC("84:89:ad:7c:e3:db")},
			"profile3",
		},
		{"MACMatch",
			[]string{
				"10.10.10.128/27=profile1",
				"28:a0:2b:56:e9:66=profile2",
				"10.10.10.0/27=profile3",
				"profile4",
			},
			args{sourceIP: net.ParseIP("10.10.10.21"), destIP: net.ParseIP("10.10.10.1"), mac: parseMAC("28:a0:2b:56:e9:66")},
			"profile2",
		},
		{"DefaultMatch",
			[]string{
				"10.10.10.128/27=profile1",
				"28:a0:2b:56:e9:66=profile2",
				"10.10.10.0/27=profile3",
				"profile4",
			},
			args{sourceIP: net.ParseIP("1.2.3.4"), destIP: net.ParseIP("10.10.10.1"), mac: parseMAC("28:a0:2b:56:e9:db")},
			"profile4",
		},
		{"NonLastDefault",
			[]string{
				"profile4",
				"10.10.10.128/27=profile1",
				"28:a0:2b:56:e9:66=profile2",
				"10.10.10.0/27=profile3",
			},
			args{sourceIP: net.ParseIP("10.10.10.21"), destIP: net.ParseIP("10.10.10.1"), mac: parseMAC("84:89:ad:7c:e3:db")},
			"profile3",
		},
		{"MultipleDefaults",
			[]string{
				"profile1",
				"profile2",
			},
			args{},
			"profile2",
		},
		{"IPv4HostCondition",
			[]string{
				"10.10.10.21=profile-host-v4",
				"profile-default",
			},
			args{sourceIP: net.ParseIP("10.10.10.21")},
			"profile-host-v4",
		},
		{"IPv6HostCondition",
			[]string{
				"2001:db8::1=profile-host-v6",
				"profile-default",
			},
			args{sourceIP: net.ParseIP("2001:db8::1")},
			"profile-host-v6",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var ps Profiles
			for _, def := range tt.profiles {
				if err := ps.Set(def); err != nil {
					t.Errorf("Profiles.Set(%s) = Err %v", def, err)
				}
			}
			if got := ps.Get(tt.args.sourceIP, tt.args.destIP, tt.args.mac); got != tt.want {
				t.Errorf("Profiles.Get() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestProfiles_GetWithUser(t *testing.T) {
	var ps Profiles
	for _, def := range []string{
		"@rs=user-profile",
		"default-profile",
	} {
		if err := ps.Set(def); err != nil {
			t.Fatalf("Profiles.Set(%s) = Err %v", def, err)
		}
	}

	if got := ps.Get(net.ParseIP("127.0.0.1"), net.ParseIP("127.0.0.1"), nil); got != "default-profile" {
		t.Fatalf("Profiles.Get() = %v, want %v", got, "default-profile")
	}

	if got := ps.GetWithUser(net.ParseIP("127.0.0.1"), net.ParseIP("127.0.0.1"), nil, "rs"); got != "user-profile" {
		t.Fatalf("Profiles.GetWithUser() = %v, want %v", got, "user-profile")
	}

	if got := ps.GetWithUser(net.ParseIP("127.0.0.1"), net.ParseIP("127.0.0.1"), nil, "other"); got != "default-profile" {
		t.Fatalf("Profiles.GetWithUser() = %v, want %v", got, "default-profile")
	}
}

func TestProfiles_Set_ReplacesUserRule(t *testing.T) {
	var ps Profiles
	if err := ps.Set("@rs=profile1"); err != nil {
		t.Fatalf("Profiles.Set() = Err %v", err)
	}
	if err := ps.Set("@rs=profile2"); err != nil {
		t.Fatalf("Profiles.Set() = Err %v", err)
	}
	if got, want := len(ps), 1; got != want {
		t.Fatalf("len(Profiles) = %d, want %d", got, want)
	}
	if got := ps.GetWithUser(nil, nil, nil, "rs"); got != "profile2" {
		t.Fatalf("Profiles.GetWithUser() = %v, want %v", got, "profile2")
	}
}

func TestProfiles_InterfaceRuleRoundTrip(t *testing.T) {
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	var name string
	var ip net.IP
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			t.Fatal(err)
		}
		for _, addr := range addrs {
			if network, ok := addr.(*net.IPNet); ok {
				name, ip = iface.Name, network.IP
				break
			}
		}
		if name != "" {
			break
		}
	}
	if name == "" {
		t.Skip("no loopback interface with addresses")
	}

	var ps Profiles
	for _, v := range []string{"default", name + "=first", name + "=second"} {
		if err := ps.Set(v); err != nil {
			t.Fatalf("Profiles.Set(%s) = Err %v", v, err)
		}
	}
	want := []string{"default", name + "=second"}
	if got := ps.Strings(); !reflect.DeepEqual(got, want) {
		t.Errorf("Profiles.Strings() = %q, want %q", got, want)
	}
	if got := ps.Get(nil, ip, nil); got != "default" {
		t.Errorf("parsing resolved the interface before the first snapshot: got profile %q", got)
	}
}

func TestProfiles_InterfaceWithoutAddressDoesNotMatch(t *testing.T) {
	ps := Profiles{{ID: "default"}, {ID: "vpn", Iface: "tun0"}}
	if got := ps.Get(nil, net.ParseIP("192.0.2.1"), nil); got != "default" {
		t.Errorf("Profiles.Get() = %q, want %q", got, "default")
	}
}

func TestProfiles_UnavailableInterface(t *testing.T) {
	const name = "ndtest.vpn.0.24"
	var ps Profiles
	rules := []string{"default", name + "=vpn"}
	for _, rule := range rules {
		if err := ps.Set(rule); err != nil {
			t.Fatalf("Profiles.Set(%q): %v", rule, err)
		}
	}
	if got := ps.Strings(); !reflect.DeepEqual(got, rules) {
		t.Errorf("Profiles.Strings() = %q, want %q", got, rules)
	}
	if got := ps.Get(nil, net.ParseIP("192.0.2.1"), nil); got != "default" {
		t.Errorf("Profiles.Get() = %q, want default", got)
	}
}

func TestProfiles_InvalidCondition(t *testing.T) {
	for _, rule := range []string{"=vpn", "@=vpn", "192.0.2.0/33=vpn", "192.0.2.0/bad=vpn", "192.0.2.256=vpn", "192.0.2.999/24=vpn", "2001:db8:::1=vpn", "2001:db8::zz=vpn", "Guest #2=vpn"} {
		var ps Profiles
		if err := ps.Set(rule); err == nil {
			t.Errorf("Profiles.Set(%q) succeeded, want error", rule)
		}
	}
}

func TestProfiles_FirstInterfaceScan(t *testing.T) {
	var ps Profiles
	for _, rule := range []string{"default", "vpn0=vpn", "192.0.2.0/24=lan", "@alice=user"} {
		if err := ps.Set(rule); err != nil {
			t.Fatal(err)
		}
	}
	dest := net.ParseIP("2001:db8::1")
	scanned := ps.WithInterfaces([]netstatus.Interface{{Name: "vpn0", Addrs: []net.Addr{&net.IPNet{IP: dest}}}})
	for _, rules := range []Profiles{ps, scanned} {
		if got := rules.Get(net.ParseIP("192.0.2.1"), nil, nil); got != "lan" {
			t.Errorf("missing destination: got %q, want lan", got)
		}
	}
	for _, tt := range []struct {
		name, source, user, before string
	}{
		{"later subnet rule", "192.0.2.1", "", "lan"},
		{"later user rule", "127.0.0.1", "alice", "user"},
		{"default", "198.51.100.1", "", "default"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			source := net.ParseIP(tt.source)
			if got := ps.GetWithUser(source, dest, nil, tt.user); got != tt.before {
				t.Errorf("before first scan: got %q, want %q", got, tt.before)
			}
			if got := scanned.GetWithUser(source, dest, nil, tt.user); got != "vpn" {
				t.Errorf("after first scan: got %q, want vpn", got)
			}
		})
	}
}

func TestProfiles_InterfaceChanges(t *testing.T) {
	oldIP := net.ParseIP("192.0.2.1")
	newIP := net.ParseIP("2001:db8::1")
	ps := Profiles{{ID: "default"}, {ID: "vpn", Iface: "tun0"}}
	for _, tt := range []struct {
		name                   string
		ifaces                 []netstatus.Interface
		oldProfile, newProfile string
	}{
		{"appeared", []netstatus.Interface{{Name: "tun0", Addrs: []net.Addr{&net.IPNet{IP: oldIP}}}}, "vpn", "default"},
		{"renumbered", []netstatus.Interface{{Name: "tun0", Addrs: []net.Addr{&net.IPNet{IP: newIP}}}}, "default", "vpn"},
		{"removed", []netstatus.Interface{{Name: "eth0", Addrs: []net.Addr{&net.IPNet{IP: newIP}}}}, "default", "default"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			oldMatch, newMatch := ps.Get(nil, oldIP, nil), ps.Get(nil, newIP, nil)
			updated := ps.WithInterfaces(tt.ifaces)
			if got := updated.Get(nil, oldIP, nil); got != tt.oldProfile {
				t.Errorf("old address matched %q, want %q", got, tt.oldProfile)
			}
			if got := updated.Get(nil, newIP, nil); got != tt.newProfile {
				t.Errorf("new address matched %q, want %q", got, tt.newProfile)
			}
			if ps.Get(nil, oldIP, nil) != oldMatch || ps.Get(nil, newIP, nil) != newMatch {
				t.Error("refresh modified the previous snapshot")
			}
			ps = updated
		})
	}
}
