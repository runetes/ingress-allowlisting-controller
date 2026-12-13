package main

import (
	"flag"
	"fmt"
	"sort"
	"strings"
)

const generalFlagGroup = "General"

// flagGroups maps a flag name to its -help group. Flags not registered through flagGroup (e.g.
// -kubeconfig, registered by controller-runtime) are shown under General.
var flagGroups = map[string]string{}

// flagGroup registers the flags declared in register under a -help group.
func flagGroup(title string, register func()) {
	before := map[string]bool{}
	flag.VisitAll(func(f *flag.Flag) { before[f.Name] = true })
	register()
	flag.VisitAll(func(f *flag.Flag) {
		if !before[f.Name] {
			flagGroups[f.Name] = title
		}
	})
}

// legacyWriterFlags are the flags that select the hard-coded writers. The AllowListPatch and
// AllowListGenerate kinds replace them (docs/allowlist-patch.md); they keep working unchanged.
var legacyWriterFlags = []string{
	"ingress-support-enabled",
	"gateway-support-enabled",
	"networkpolicy-support-enabled",
	"service-support-enabled",
	"httproute-support-enabled",
}

const deprecationNotice = " This flag is deprecated: the hard-coded writer keeps working unchanged, and AllowListPatch and AllowListGenerate objects replace it (migration and one sample per writer in docs/allowlist-patch.md)."

// deprecateFlags marks each named flag of fs as deprecated in its usage, which -help prints. A
// name fs does not know panics: a renamed flag must not silently lose its marker.
func deprecateFlags(fs *flag.FlagSet, names []string) {
	for _, name := range names {
		f := fs.Lookup(name)
		if f == nil {
			panic("deprecateFlags: unknown flag --" + name)
		}
		f.Usage += deprecationNotice
	}
}

// warnDeprecatedLegacyWriters warns at startup about each hard-coded writer that is on.
func warnDeprecatedLegacyWriters(f rbacFeatures) {
	on := map[string]bool{
		"ingress-support-enabled":       f.ingress,
		"gateway-support-enabled":       f.gateway,
		"networkpolicy-support-enabled": f.networkPolicy,
		"service-support-enabled":       f.service,
		"httproute-support-enabled":     f.httpRoute,
	}
	var flags []string
	for _, name := range legacyWriterFlags {
		if on[name] {
			flags = append(flags, "--"+name)
		}
	}
	if len(flags) == 0 {
		return
	}
	setupLog.Warnf("%s deprecated: the hard-coded writers keep working unchanged, and AllowListPatch and AllowListGenerate objects replace them (--allowlist-patch-enabled; a sample per writer and the migration in docs/allowlist-patch.md)", strings.Join(flags, ", "))
}

// printUsage prints the flags of fs by group: General first, then the other groups alphabetically,
// flags alphabetically within a group, each in the same format as flag.PrintDefaults.
func printUsage(fs *flag.FlagSet, groups map[string]string) {
	out := fs.Output()
	fmt.Fprintf(out, "Usage of %s:\n", fs.Name())

	byGroup := map[string]*flag.FlagSet{}
	var titles []string
	fs.VisitAll(func(f *flag.Flag) { // VisitAll is alphabetical
		title, ok := groups[f.Name]
		if !ok {
			title = generalFlagGroup
		}
		if byGroup[title] == nil {
			byGroup[title] = flag.NewFlagSet(title, flag.ContinueOnError)
			byGroup[title].SetOutput(out)
			titles = append(titles, title)
		}
		// Re-register the flag in its group's set so PrintDefaults formats it; keep the original
		// default, as Var records the current value.
		byGroup[title].Var(f.Value, f.Name, f.Usage)
		byGroup[title].Lookup(f.Name).DefValue = f.DefValue
	})

	sort.Slice(titles, func(i, j int) bool {
		if (titles[i] == generalFlagGroup) != (titles[j] == generalFlagGroup) {
			return titles[i] == generalFlagGroup
		}
		return titles[i] < titles[j]
	})
	for _, title := range titles {
		fmt.Fprintf(out, "\n# %s\n", title)
		byGroup[title].PrintDefaults()
	}
}
