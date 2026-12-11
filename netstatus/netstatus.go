package netstatus

import (
	"context"
	"fmt"
	"net"
	"sort"
	"sync"
	"time"
)

type Change string

func (c Change) Changed() bool {
	return c != ""
}

func (c Change) String() string {
	return string(c)
}

var handlers struct {
	sync.Mutex
	c []chan<- Change
}

var cancel context.CancelFunc

// Notify sends a Change to c any time the network interfaces status change.
func Notify(c chan<- Change) {
	handlers.Lock()
	defer handlers.Unlock()
	if handlers.c == nil {
		ctx, stop := context.WithCancel(context.Background())
		cancel = stop
		go startChecker(ctx)
	}
	handlers.c = append(handlers.c, c)
}

// Stop unsubscribes from network interfaces change notification.
func Stop(c chan<- Change) {
	handlers.Lock()
	defer handlers.Unlock()
	newC := handlers.c[:0]
	for _, ch := range handlers.c {
		if ch != c {
			newC = append(newC, ch)
		}
	}
	handlers.c = newC
	if len(handlers.c) == 0 && cancel != nil {
		// Keep zero-subscriber state as nil so Notify can restart the checker.
		handlers.c = nil
		cancel()
		cancel = nil
	}
}

func broadcast(c Change) {
	handlers.Lock()
	chans := append([]chan<- Change(nil), handlers.c...)
	handlers.Unlock()
	// Best-effort delivery: a slow or stuck receiver should not block the
	// checker goroutine (or prevent Stop/Notify from making progress).
	for _, ch := range chans {
		select {
		case ch <- c:
		default:
		}
	}
}

// Interface is the state of a network interface at the time it was read.
type Interface struct {
	Name  string
	Flags net.Flags
	Addrs []net.Addr
}

// Interfaces reads the named interface, or all interfaces if name is empty.
// An absent name yields an empty snapshot. An incomplete read returns an error.
func Interfaces(name string) ([]Interface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list interfaces: %w", err)
	}
	snapshot := make([]Interface, 0)
	for _, iface := range ifaces {
		if name != "" && iface.Name != name {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			return nil, fmt.Errorf("read addresses for %s: %w", iface.Name, err)
		}
		snapshot = append(snapshot, Interface{Name: iface.Name, Flags: iface.Flags, Addrs: addrs})
	}
	sort.Slice(snapshot, func(i, j int) bool { return snapshot[i].Name < snapshot[j].Name })
	return snapshot, nil
}

func startChecker(ctx context.Context) {
	Watch(ctx, func(c Change, _ []Interface) {
		if c.Changed() {
			broadcast(c)
		}
	}, nil)
}

// Watch reports the first complete snapshot (with an empty Change) and each
// subsequent change. Failed reads leave the previous snapshot in effect.
func Watch(ctx context.Context, update func(Change, []Interface), onError func(error)) {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	watch(ctx, tick.C, Interfaces, update, onError)
}

func watch(ctx context.Context, ticks <-chan time.Time, read func(string) ([]Interface, error), update func(Change, []Interface), onError func(error)) {
	var prev []Interface
	for ctx.Err() == nil {
		current, err := read("")
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if onError != nil {
				onError(err)
			}
		} else {
			change := Change(diff(prev, current))
			if prev == nil || change.Changed() {
				update(change, current)
			}
			prev = current
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

func diff(old, new []Interface) string {
	if old == nil || new == nil {
		return ""
	}
	l := len(old)
	if l2 := len(new); l2 > l {
		l = l2
	}
	for i := 0; i < l; i++ {
		if len(old) <= i {
			return fmt.Sprintf("%s added", new[i].Name)
		}
		if len(new) <= i {
			return fmt.Sprintf("%s removed", old[i].Name)
		}
		if old[i].Name != new[i].Name {
			if old[i].Name < new[i].Name {
				return fmt.Sprintf("%s removed", old[i].Name)
			}
			return fmt.Sprintf("%s added", new[i].Name)
		}
		if old[i].Flags != new[i].Flags {
			oldUp := old[i].Flags&net.FlagUp != 0
			newUp := new[i].Flags&net.FlagUp != 0
			if oldUp != newUp {
				if oldUp && !newUp {
					return fmt.Sprintf("%s down", new[i].Name)
				}
				return fmt.Sprintf("%s up", new[i].Name)
			}
			return fmt.Sprintf("%s flag %v -> %v", new[i].Name, old[i].Flags, new[i].Flags)
		}
		if d := diffAddrs(old[i].Addrs, new[i].Addrs); d != "" {
			return fmt.Sprintf("%s %s", new[i].Name, d)
		}
	}
	return ""
}

func diffAddrs(oldAddrs, newAddrs []net.Addr) string {
oldIP:
	for _, oip := range oldAddrs {
		for _, nip := range newAddrs {
			if oip.String() == nip.String() {
				continue oldIP
			}
		}
		return fmt.Sprintf("%s removed", oip)
	}
	if len(oldAddrs) != len(newAddrs) {
	newIP:
		for _, nip := range newAddrs {
			for _, oip := range oldAddrs {
				if oip.String() == nip.String() {
					continue newIP
				}
			}
			return fmt.Sprintf("%s added", nip)
		}
	}
	return ""
}
