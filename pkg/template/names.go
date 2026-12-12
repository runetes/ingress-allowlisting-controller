package template

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"regexp"
	"strings"

	"github.com/runetes/ingress-allowlisting-controller/pkg/util"
)

// The naming helpers of the generate kinds. They are the same functions the hard-coded writers use
// (pkg/controllers/writers), so a generated object keeps the name and the label values the writer
// gave it; the parity tests compare both.

// maxNameLength is the longest name of a Kubernetes object (a DNS subdomain).
const maxNameLength = 253

var invalidLabelValue = regexp.MustCompile(`[^-A-Za-z0-9_.]`)

// LabelSafe sanitises s for a label value: characters a label cannot hold become "_", and a value
// longer than 63 characters is cut to 54 and suffixed with "-<fnv32>", which keeps it collision
// resistant.
func LabelSafe(s string) string {
	v := invalidLabelValue.ReplaceAllString(s, "_")
	if len(v) > 63 {
		h := fnv.New32a()
		_, _ = h.Write([]byte(s))
		v = fmt.Sprintf("%s-%08x", v[:54], h.Sum32())
	}
	return v
}

// joinName is name(parts): the parts joined with "-", cut to a valid length. A name that fits is
// returned as it is; a longer one is cut to 244 characters and suffixed with "-<fnv32>".
func joinName(parts []string) string {
	return truncateName(strings.Join(parts, "-"))
}

// joinNameWith is name(parts, discriminators): joinName with "-<fnv32 of the sorted, de-duplicated
// discriminators>" appended when there are some. Two objects built from the same parts and
// different discriminators (the paths of two rules of a route) get different names.
func joinNameWith(parts, discriminators []string) string {
	return truncateName(strings.Join(parts, "-") + discriminatorSuffix(discriminators))
}

// hashedName is name(readable, identity): readable + "." + the first 8 hex digits of a SHA-256 of
// the identity (its parts separated by \0), the readable part cut so that the whole fits a name.
// Names that join parts of several namespaces collide when they only join them; the hash of what
// identifies the object does not.
func hashedName(readable string, identity []string) string {
	h := sha256.New()
	for i, part := range identity {
		if i > 0 {
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte(part))
	}
	suffix := "." + hex.EncodeToString(h.Sum(nil))[:8]
	if len(readable)+len(suffix) > maxNameLength {
		// A name must not end a part with '.' or '-' before the suffix.
		readable = strings.TrimRight(readable[:maxNameLength-len(suffix)], ".-")
	}
	return readable + suffix
}

func truncateName(name string) string {
	const hashSuffixLen = 9 // "-" + 8 hex chars
	if len(name) <= maxNameLength {
		return name
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return fmt.Sprintf("%s-%08x", name[:maxNameLength-hashSuffixLen], h.Sum32())
}

// discriminatorSuffix is "-<fnv32>" of the sorted discriminators joined with \0, "" without any.
// The \0 keeps ["/a","/b"] and ["/a/b"] apart.
func discriminatorSuffix(discriminators []string) string {
	if len(discriminators) == 0 {
		return ""
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.Join(util.DedupSorted(discriminators), "\x00")))
	return fmt.Sprintf("-%08x", h.Sum32())
}
