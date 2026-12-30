package discovery

import (
	"slices"
	"strings"
)

func isValidName(name string) bool {
	if name == "" || name == "*" {
		return false
	}
	// ignore 331e87e5-3018-5336-23f3-595cdea48d9b
	if len(name) == 36 &&
		name[8] == '-' && name[13] == '-' && name[18] == '-' && name[23] == '-' &&
		strings.Trim(name, "0123456789abcdef-") == "" {
		return false
	}
	// ignore CC_22_3D_E4_CE_FE
	if len(name) == 17 &&
		name[2] == '_' && name[5] == '_' && name[8] == '_' && name[11] == '_' && name[14] == '_' &&
		strings.Trim(name, "0123456789ABCDEF_") == "" {
		return false
	}
	// ignore 10-0-0-213
	if len(name) >= 7 && len(name) <= 15 &&
		strings.Trim(name, "0123456789-") == "" {
		return false
	}
	return true
}

func prepareHostLookup(host string) string {
	lowerHost := []byte(host)
	lowerASCIIBytes(lowerHost)
	return absDomainName(lowerHost)
}

// matchesHostLookup compares host with a key from prepareHostLookup without
// allocating a lowercase copy of host.
func matchesHostLookup(host, key string) bool {
	if !strings.HasSuffix(host, ".") {
		key = strings.TrimSuffix(key, ".")
	}
	if len(host) != len(key) {
		return false
	}
	for i := 0; i < len(host); i++ {
		if lowerASCII(host[i]) != key[i] {
			return false
		}
	}
	return true
}

func lowerASCII(b byte) byte {
	if 'A' <= b && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

// lowerASCIIBytes makes x ASCII lowercase in-place.
func lowerASCIIBytes(x []byte) {
	for i, b := range x {
		x[i] = lowerASCII(b)
	}
}

// absDomainName returns an absolute domain name which ends with a
// trailing dot to match pure Go reverse resolver and all other lookup
// routines.
func absDomainName(b []byte) string {
	if len(b) == 0 || b[len(b)-1] != '.' {
		b = append(b, '.')
	}
	return string(b)
}

func appendUniq(set []string, adds ...string) []string {
	for _, add := range adds {
		pos, found := slices.BinarySearch(set, add)
		if found {
			continue
		}
		set = slices.Insert(set, pos, add)
	}
	return set
}
