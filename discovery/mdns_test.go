package discovery

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func BenchmarkMDNS_removeOldestEntry(b *testing.B) {
	r := &MDNS{
		addrs: map[string]mdnsEntry{},
		names: map[string]mdnsEntry{},
	}

	addr := "10.0.0.1"
	namePrefix := "homeassistant"

	for i := range mdnsMaxEntries {
		name := fmt.Sprintf("%s%d", namePrefix, i)
		r.addAssociation(addr, name)
	}
	// pre-alloc names
	names := make([]string, b.N)
	for i := 0; i < b.N; i++ {
		names[i] = fmt.Sprintf("%s%d", namePrefix, mdnsMaxEntries+i)
	}
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		name := names[i]
		r.addAssociation(addr, name)
	}
}

func TestMDNS_addAssociation_BoundsSingleNameAddresses(t *testing.T) {
	const name = "device.local."
	r := &MDNS{}

	for i := range mdnsMaxEntries * 2 {
		r.addAssociation(fmt.Sprintf("2001:db8::%x", i), name)
	}

	if got := r.associations; got != mdnsMaxEntries {
		t.Fatalf("association count = %d, want %d", got, mdnsMaxEntries)
	}
	if got := len(r.addrs); got != mdnsMaxEntries {
		t.Fatalf("address count = %d, want %d", got, mdnsMaxEntries)
	}
	if got := len(r.names); got != 1 {
		t.Fatalf("name count = %d, want 1", got)
	}
	if got := len(r.names[name].values); got != mdnsMaxEntries {
		t.Fatalf("addresses for name = %d, want %d", got, mdnsMaxEntries)
	}
}

func TestMDNS_addAssociation_DeduplicatesNameCase(t *testing.T) {
	r := &MDNS{}
	r.addAssociation("192.0.2.1", "Printer.LOCAL.")
	r.addAssociation("192.0.2.1", "PRINTER.local.")

	if got := r.associations; got != 1 {
		t.Fatalf("association count = %d, want 1", got)
	}
	if got := r.LookupAddr("192.0.2.1"); len(got) != 1 || got[0] != "Printer.LOCAL." {
		t.Fatalf("address names = %v, want original name", got)
	}
	if got := r.LookupHost("printer.local"); len(got) != 1 || got[0] != "192.0.2.1" {
		t.Fatalf("name addresses = %v, want original address", got)
	}
}

func TestMDNS_removeOldestEntry_ConsistentReverseIndex(t *testing.T) {
	now := time.Now()
	r := &MDNS{
		addrs: map[string]mdnsEntry{
			"10.0.0.1": {values: []string{"Host1.LOCAL.", "host2.local."}, lastUpdate: now},
			"10.0.0.2": {values: []string{"Host1.LOCAL."}, lastUpdate: now},
		},
		names: map[string]mdnsEntry{
			"host1.local.": {values: []string{"10.0.0.1", "10.0.0.2"}, lastUpdate: now.Add(-time.Minute)},
			"host2.local.": {values: []string{"10.0.0.1"}, lastUpdate: now},
		},
		associations: 3,
	}

	r.removeOldestEntry()

	if _, ok := r.names["host1.local."]; ok {
		t.Fatalf("oldest name was not removed from names map")
	}
	if got := r.addrs["10.0.0.1"].values; len(got) != 1 || got[0] != "host2.local." {
		t.Fatalf("unexpected addrs entry for 10.0.0.1: %v", got)
	}
	if _, ok := r.addrs["10.0.0.2"]; ok {
		t.Fatalf("addr with only removed name should be deleted")
	}
	if got := r.associations; got != 1 {
		t.Fatalf("association count = %d, want 1", got)
	}
}

func TestRemoveNameEntryReleasesOldStorage(t *testing.T) {
	const addr = "192.0.2.1"
	names := make([]string, 0, mdnsMaxEntries)
	names = append(names, "Camera.local.", "Printer.LOCAL", "TV.local.")
	entries := map[string]mdnsEntry{addr: {values: names}}

	removeNameEntry(entries, addr, "printer.local.")

	got := entries[addr].values
	if !slices.Equal(got, []string{"Camera.local.", "TV.local."}) {
		t.Fatalf("remaining names = %v", got)
	}
	if cap(got) >= cap(names) || &got[0] == &names[0] {
		t.Fatalf("eviction retained old storage (capacity %d)", cap(got))
	}
	if names[1] != "Printer.LOCAL" {
		t.Fatal("eviction modified a previously returned slice")
	}
}

func TestRemoveNameEntryScanDoesNotAllocate(t *testing.T) {
	const addr = "192.0.2.1"
	suffix := "." + strings.Repeat("x", 48) + ".local."
	names := make([]string, 64)
	for i := range names {
		names[i] = fmt.Sprintf("Device%02d%s", i, suffix)
	}
	entries := map[string]mdnsEntry{addr: {values: names}}
	// A miss scans every name without the cost of copying survivors.
	key := prepareHostLookup("Device99" + suffix)
	allocs := testing.AllocsPerRun(100, func() {
		removeNameEntry(entries, addr, key)
	})
	if allocs != 0 {
		t.Fatalf("scanning %d names allocated %v times", len(names), allocs)
	}
}
