package template

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// canonicalCIDR returns s as a CIDR in its one spelling: a CIDR keeps its host bits as written
// (10.0.0.5/8 stays 10.0.0.5/8), a bare IP becomes a host route (/32 or /128), IPv6 is lower case
// and compressed. Two spellings of the same value therefore render the same bytes.
func canonicalCIDR(s string) (string, error) {
	s = strings.TrimSpace(s)
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.String(), nil
	}
	if a, err := netip.ParseAddr(s); err == nil {
		a = a.Unmap()
		return netip.PrefixFrom(a, a.BitLen()).String(), nil
	}
	return "", fmt.Errorf("%q is neither a CIDR nor an IP address", s)
}

// canonicalCIDRs returns the values normalised, sorted and de-duplicated, like the legacy
// util.DedupSorted on top of normalisation. It never returns nil.
func canonicalCIDRs(values []string) ([]string, error) {
	out := make([]string, 0, len(values))
	for _, v := range values {
		c, err := canonicalCIDR(v)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// canonicalGroups canonicalises every group, orders the groups by their content and drops
// identical ones, so the order in which CIDRs objects or sources were read never reaches the output.
func canonicalGroups(groups [][]string) ([][]string, error) {
	out := make([][]string, 0, len(groups))
	for _, g := range groups {
		c, err := canonicalCIDRs(g)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	slices.SortFunc(out, slices.Compare[[]string])
	return slices.CompactFunc(out, slices.Equal[[]string]), nil
}

// Marshal returns the canonical bytes of a rendered value: JSON with map keys sorted, so the same
// logical value always yields the same bytes.
func Marshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

// Hash returns the hex SHA-256 of Marshal(v): the stable hash of a rendered output that the
// controllers record in status and compare to skip a write whose output did not change.
func Hash(v any) (string, error) {
	b, err := Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
