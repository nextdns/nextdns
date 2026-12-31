package netstatus

import (
	"context"
	"errors"
	"net"
	"runtime"
	"slices"
	"testing"
	"time"
)

func Test_diff(t *testing.T) {
	tests := []struct {
		name string
		old  []Interface
		new  []Interface
		want string
	}{
		{
			"empty",
			nil,
			nil,
			"",
		},
		{
			"new interface",
			[]Interface{},
			[]Interface{
				{Name: "eth0"},
			},
			"eth0 added",
		},
		{
			"new interface inserted",
			[]Interface{
				{Name: "lo"},
			},
			[]Interface{
				{Name: "eth0"},
				{Name: "lo"},
			},
			"eth0 added",
		},
		{
			"interface removed",
			[]Interface{
				{Name: "eth0"},
			},
			[]Interface{},
			"eth0 removed",
		},
		{
			"interface removed head",
			[]Interface{
				{Name: "eth0"},
				{Name: "lo"},
			},
			[]Interface{
				{Name: "lo"},
			},
			"eth0 removed",
		},
		{
			"interface up",
			[]Interface{
				{Name: "eth0"},
			},
			[]Interface{
				{Name: "eth0", Flags: net.FlagUp},
			},
			"eth0 up",
		},
		{
			"interface down",
			[]Interface{
				{Name: "eth0", Flags: net.FlagUp},
			},
			[]Interface{
				{Name: "eth0"},
			},
			"eth0 down",
		},
		{
			"address changed",
			[]Interface{{Name: "tun0", Addrs: []net.Addr{strAddr("192.0.2.1/32")}}},
			[]Interface{{Name: "tun0", Addrs: []net.Addr{strAddr("192.0.2.2/32")}}},
			"tun0 192.0.2.1/32 removed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := diff(tt.old, tt.new); got != tt.want {
				t.Errorf("diff() = %v, want %v", got, tt.want)
			}
		})
	}
}

type strAddr string

func (addr strAddr) String() string {
	return string(addr)
}
func (strAddr) Network() string {
	return ""
}

func Test_diffAddrs(t *testing.T) {
	tests := []struct {
		name     string
		oldAddrs []net.Addr
		newAddrs []net.Addr
		want     string
	}{
		{
			"addr added",
			[]net.Addr{strAddr("a")},
			[]net.Addr{strAddr("a"), strAddr("b")},
			"b added",
		},
		{
			"addr removed",
			[]net.Addr{strAddr("a"), strAddr("b")},
			[]net.Addr{strAddr("a")},
			"b removed",
		},
		{
			"duplicate addr replaced",
			[]net.Addr{strAddr("a"), strAddr("a")},
			[]net.Addr{strAddr("a"), strAddr("b")},
			"b added",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := diffAddrs(tt.oldAddrs, tt.newAddrs); got != tt.want {
				t.Errorf("diffAddrs() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNotifyStopConcurrent(t *testing.T) {
	handlers.Lock()
	handlers.c = nil
	cancel = nil
	handlers.Unlock()

	for i := 0; i < 128; i++ {
		c := make(chan Change, 1)
		Notify(c)
		runtime.Gosched()
		Stop(c)
	}
}

func TestWatchRetriesIncompleteSnapshots(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ticks := make(chan time.Time)
	close(ticks) // Advance one poll per read.
	wantErr := errors.New("address enumeration failed")
	old := []Interface{{Name: "tun0", Addrs: []net.Addr{strAddr("192.0.2.1/32")}}}
	updated := []Interface{{Name: "tun0", Addrs: []net.Addr{strAddr("192.0.2.2/32")}}}
	reads := []struct {
		ifaces []Interface
		err    error
	}{{nil, wantErr}, {old, nil}, {nil, wantErr}, {old, nil}, {updated, nil}, {[]Interface{}, nil}}
	var changes []Change
	var failures int
	watch(ctx, ticks, func() ([]Interface, error) {
		if len(reads) == 0 {
			t.Fatal("unexpected extra poll")
		}
		r := reads[0]
		reads = reads[1:]
		return r.ifaces, r.err
	}, func(c Change, _ []Interface) {
		changes = append(changes, c)
		if len(reads) == 0 {
			cancel()
		}
	}, func(err error) {
		if !errors.Is(err, wantErr) {
			t.Fatalf("unexpected error: %v", err)
		}
		failures++
	})
	want := []Change{"", "tun0 192.0.2.1/32 removed", "tun0 removed"}
	if failures != 2 || !slices.Equal(changes, want) {
		t.Errorf("got %d errors and changes %q, want 2 errors and %q", failures, changes, want)
	}
}
