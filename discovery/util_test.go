package discovery

import (
	"reflect"
	"testing"
)

func TestAppendUniq_InsertSortedAndDedup(t *testing.T) {
	set := []string{"b", "d"}
	got := appendUniq(set, "c", "a", "d", "e")
	want := []string{"a", "b", "c", "d", "e"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("appendUniq() = %v, want %v", got, want)
	}
}

func TestMatchesHostLookup(t *testing.T) {
	// Only ASCII letters fold. The final dot is optional.
	names := []string{"Printer.LOCAL", "printer.local.", "printer.local..", "CAFÉ.local.", "café.local", "café.LOCAL."}
	for _, name := range names {
		key := prepareHostLookup(name)
		for _, host := range names {
			got := matchesHostLookup(host, key)
			if want := prepareHostLookup(host) == key; got != want {
				t.Errorf("matchesHostLookup(%q, %q) = %t, want %t", host, key, got, want)
			}
		}
	}
}
