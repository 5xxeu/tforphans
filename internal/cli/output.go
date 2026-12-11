package cli

import (
	"fmt"
	"io"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"

	"github.com/5xxeu/tforphans/internal/model"
	"github.com/5xxeu/tforphans/internal/report"
	"github.com/5xxeu/tforphans/internal/state"
	"github.com/5xxeu/tforphans/internal/tf"
)

// runPlan says what the run checks, before the slow part starts: which
// roots are queried, which states are read and what else lists objects.
func runPlan(o *options, stateDirs []string) string {
	var parts []string
	if o.configFile != "" {
		parts = append(parts, "flags from "+o.configFile)
	}
	if !o.src.noQuery {
		parts = append(parts, fmt.Sprintf("terraform query in %s", strings.Join(o.src.roots, ", ")))
	} else if len(o.src.roots) > 0 {
		parts = append(parts, fmt.Sprintf("states of %s", strings.Join(o.src.roots, ", ")))
	}
	if len(stateDirs) > 0 {
		parts = append(parts, fmt.Sprintf("states of %d more root modules under -state-roots", len(stateDirs)))
	}
	if n := len(o.src.states); n > 0 {
		parts = append(parts, fmt.Sprintf("%d -state", n))
	}
	for _, name := range o.src.scans {
		what := "whole account"
		if o.src.scanScope != nil || o.src.scopeState {
			what = "limited by -scan-scope"
		}
		parts = append(parts, fmt.Sprintf("-scan %s (provider from the environment, %s)", name, what))
	}
	if n := len(o.src.plugins); n > 0 {
		parts = append(parts, fmt.Sprintf("%d plugins", n))
	}
	if !o.ignore.noDefaults {
		parts = append(parts, "default ignore presets (objects the cloud creates; -no-default-presets shows them)")
	}
	return strings.Join(parts, "; ")
}

// printScopes prints, per source, the accounts its results came from: with
// credentials from the environment, a root can list another project than
// the one its configuration manages.
func printScopes(w io.Writer, live []model.Resource) {
	w = report.LazySection(w, "Result scopes")
	seen := map[string]map[string]bool{}
	var sources []string
	for _, r := range live {
		for _, k := range scopeKeys {
			v, ok := model.Scalar(r.Identity[k])
			if !ok || v == "" {
				continue
			}
			if seen[r.Source] == nil {
				seen[r.Source] = map[string]bool{}
				sources = append(sources, r.Source)
			}
			seen[r.Source][k+" "+v] = true
		}
	}
	slices.Sort(sources)
	for _, src := range sources {
		vals := slices.Sorted(maps.Keys(seen[src]))
		fmt.Fprintf(w, "  %s: results from %s\n", report.Clean(src), report.Clean(strings.Join(vals, ", ")))
	}
}

// printSummary writes the report to stderr: summary, diagnostics, the
// blocks details adds, and coverage last. Only the error of details is
// returned; the report itself does not fail a run on a closed stderr.
func printSummary(w io.Writer, o *options, s report.Summary, details func(io.Writer) error) error {
	fmt.Fprintln(w)
	report.Section(w, "Summary")
	fmt.Fprintf(w, "%d live, %s managed, %s uncertain, %d ignored, %s unmanaged\n",
		s.Live, countAccent(w, report.Good, s.Managed),
		countAccent(w, report.Attention, s.Uncertain), s.Ignored,
		countAccent(w, report.Attention, s.Orphans))
	fmt.Fprintf(w, "%d states read, %d resource types queried, %d skipped", s.States, s.Queried, len(s.Skipped))
	if n := len(o.src.plugins); n > 0 {
		// Plugin results have no queried types: say where they came from.
		fmt.Fprintf(w, ", %s run", plural(n, "plugin"))
	}
	if len(s.Skipped) > 0 && !o.verbose {
		fmt.Fprint(w, " (-v to list)")
	}
	fmt.Fprintln(w)
	for _, p := range s.Providers {
		fmt.Fprintf(w, "%s: %d of %d resource types can be listed, %d queried\n", report.Clean(strings.TrimPrefix(p.Provider, "registry.terraform.io/")), p.ListTypes, p.ResourceTypes, p.QueriedTypes)
	}
	if s.Managed > 0 {
		// How certain "managed" is: an identity names the object exactly,
		// attributes may miss a key that is not an attribute.
		fmt.Fprintf(w, "managed objects matched by identity: %d, by attributes: %d\n", s.ManagedByIdentity, s.Managed-s.ManagedByIdentity)
	}
	if o.verbose {
		for _, sk := range s.Skipped {
			where := ""
			if sk.Root != "" {
				where = " in " + report.Clean(sk.Root)
			}
			fmt.Fprintf(w, "  skipped %s%s: %s\n", report.Clean(sk.Type), where, report.Clean(sk.Reason)+reasonLink(sk.ReasonCode))
		}
		for _, p := range slices.Compact(slices.Sorted(slices.Values(s.NoList))) {
			fmt.Fprintf(w, "  no list resources: %s\n", report.Clean(p))
		}
	}
	printDiagnostics(report.LazySection(w, "Diagnostics"), o, s)
	if details != nil {
		// Before coverage, which stays the last line.
		if err := details(w); err != nil {
			return err
		}
	}
	printExpected(w, o, s.Expected)
	fmt.Fprintln(w)
	report.Section(w, "Coverage")
	// The last line says whether "nothing unmanaged" can be trusted.
	// Complete covers what can be listed; say what could not be.
	var out []string
	gapTypes, argTypes := map[string]bool{}, map[string]bool{}
	for _, c := range s.Coverage {
		switch {
		case c.Status == report.Skipped:
			out = append(out, c.Type)
		case slices.ContainsFunc(c.Reasons, func(r string) bool { return strings.HasPrefix(r, report.GapPrefix) }):
			gapTypes[c.Type] = true
			if slices.ContainsFunc(c.Reasons, func(r string) bool { return strings.HasPrefix(r, report.GapPrefix+tf.MissingArgs) }) {
				argTypes[c.Type] = true
			}
		}
	}
	// What no run with these sources can check, as opposed to the gaps of
	// this run below.
	var beyond []string
	if len(out) > 0 {
		beyond = append(beyond, fmt.Sprintf("%d types left out on purpose or without any listing", len(out)))
	}
	if len(s.NoList) > 0 {
		beyond = append(beyond, fmt.Sprintf("%d providers without list resources", len(slices.Compact(slices.Sorted(slices.Values(s.NoList))))))
	}
	if n := len(s.UnlistedTypes); n > 0 {
		beyond = append(beyond, fmt.Sprintf("%d types in the states that their provider cannot list", n))
	}
	if s.APIOff > 0 && !o.audit.strictAPI {
		beyond = append(beyond, fmt.Sprintf("%d listings whose API is not enabled (-strict-api=false left them out)", s.APIOff))
	}
	if s.StrictIgnored > 0 {
		beyond = append(beyond, fmt.Sprintf("%d failed listings or skipped types of -strict-ignore", s.StrictIgnored))
	}
	if s.Complete {
		if len(beyond) == 0 {
			fmt.Fprintln(w, "coverage: complete")
			return nil
		}
		fmt.Fprintf(w, "coverage: complete for what can be listed; not checked: %s (-v lists them)\n", strings.Join(beyond, ", "))
		return nil
	}
	var gaps []string
	failed := 0
	causes := map[string]int{}
	for _, f := range s.Failed {
		if (f.Category != tf.FailAPIOff || o.audit.strictAPI) && !o.audit.strictIgnore.Match(f.Type) {
			failed++
			causes[f.Category]++
		}
	}
	if n := failed; n > 0 {
		gaps = append(gaps, fmt.Sprintf("%d failed or truncated listings%s", n, failureCauses(causes)))
	}
	switch n, a := len(gapTypes), len(argTypes); {
	case n > 0 && a == n:
		gaps = append(gaps, fmt.Sprintf("%d types skipped that need an argument (-arg NAME=...; -v lists them)", n))
	case a > 0:
		gaps = append(gaps, fmt.Sprintf("%d types skipped that needed a check, %d of them for want of an argument (-arg NAME=...; -v lists them)", n, a))
	case n > 0:
		gaps = append(gaps, fmt.Sprintf("%d types skipped that needed a check", n))
	}
	if n := len(s.UnreadStates); n > 0 {
		// Name them: a count alone sends people through every root.
		var which []string
		for _, u := range s.UnreadStates {
			which = append(which, u.Root+": "+u.Error)
		}
		gaps = append(gaps, fmt.Sprintf("%d states not read: %s", n, report.Clean(strings.Join(firstN(which, 5), "; "))))
	}
	if n := len(slices.DeleteFunc(slices.Clone(s.Expected), func(e report.Expected) bool { return e.Status == report.ExpectConfirmed })); n > 0 {
		gaps = append(gaps, fmt.Sprintf("%d of %d expected scopes not confirmed", n, len(s.Expected)))
	}
	if n := len(s.Warnings); n > 0 {
		gaps = append(gaps, plural(n, "warning")+" in Diagnostics")
	}
	if len(gaps) == 0 {
		gaps = append(gaps, "nothing was listed")
	}
	effect := "unmanaged objects there may be missing from the result"
	if len(s.UnreadStates) > 0 {
		effect += ", and objects of unread states may show as unmanaged"
	}
	if len(beyond) > 0 {
		fmt.Fprintf(w, "not checkable with these sources, not counted as gaps: %s (-v lists them)\n", strings.Join(beyond, ", "))
	}
	fmt.Fprintf(w, "coverage: INCOMPLETE (%s): %s; -strict makes this exit 1\n", strings.Join(gaps, ", "), effect)
	return nil
}

// printExpected lists the -expect scopes that no complete listing
// confirmed; the confirmed ones only with -v, since a product of accounts
// and regions can be long.
func printExpected(w io.Writer, o *options, expected []report.Expected) {
	if len(expected) == 0 {
		return
	}
	fmt.Fprintln(w)
	report.Section(w, "Expected scopes")
	confirmed, shown := 0, 0
	for _, e := range expected {
		if e.Status == report.ExpectConfirmed {
			confirmed++
			if !o.verbose {
				continue
			}
		} else if shown++; shown > 20 && !o.verbose {
			continue
		}
		line := e.Status
		if e.Status != report.ExpectConfirmed {
			line = report.Accent(w, report.Attention, strings.ToUpper(e.Status))
		}
		link := ""
		if o.verbose {
			link = reasonLink(e.ReasonCode)
		}
		fmt.Fprintf(w, "  %s %s (%s)%s\n", line, report.Clean(report.ScopeText(e.Scope)), plural(e.Listings, "listing"), link)
	}
	if shown > 20 && !o.verbose {
		fmt.Fprintf(w, "  and %d more (-v lists them)\n", shown-20)
	}
	fmt.Fprintf(w, "%d of %d expected scopes confirmed by a complete listing\n", confirmed, len(expected))
}

// countAccent colors a count that is not zero: a highlighted 0 draws the
// eye to nothing.
func countAccent(w io.Writer, tone report.Tone, n int) string {
	if n == 0 {
		return "0"
	}
	return report.Accent(w, tone, fmt.Sprint(n))
}

// printDiagnostics writes to a section that gets its heading on the first
// line, so a new kind of diagnostic cannot end up under the summary.
func printDiagnostics(w io.Writer, o *options, s report.Summary) {
	printFailed(w, o, s.Failed)
	// The codes are in JSON; their pages only with -v, where the lines
	// that name them are printed too.
	links := map[string]bool{}
	for _, c := range s.Coverage {
		for _, d := range c.ReasonDetails {
			if o.verbose && !links[d.ReasonCode] {
				links[d.ReasonCode] = true
				fmt.Fprintf(w, "  reason %s: %s\n", d.ReasonCode, model.ReasonLink(d.ReasonCode))
			}
		}
	}
	printOwnership(w, s.Ownership, s.InState)
	for _, msg := range s.Warnings {
		fmt.Fprintln(w, "warning:", report.Clean(msg))
	}
	for _, msg := range s.Notes {
		fmt.Fprintln(w, "note:", report.Clean(msg))
	}
	if s.Uncertain > 0 {
		where := "they are listed in the output"
		if o.adopt != nil || o.format == "summary" {
			where = "-format json or text lists them"
		}
		fmt.Fprintf(w, "warning: %d objects are uncertain (%s).\n", s.Uncertain, where)
		fmt.Fprintln(w, "  They match state only by ID; their account, subscription or cluster could not be checked.")
		fmt.Fprintln(w, "  With states from several accounts or clusters, these objects may be unmanaged.")
		fmt.Fprintln(w, "  State without resource identity:")
		fmt.Fprintln(w, "    Pass -refresh to read identities without writing, or record them with")
		fmt.Fprintln(w, "    terraform apply -refresh-only and a current provider.")
		fmt.Fprintln(w, "  Proxmox and plugins marked unverified (state does not record the cluster):")
		fmt.Fprintln(w, "    Scan one cluster with its own states, then pass -proxmox-cluster-states")
		fmt.Fprintln(w, "    or -plugin-cluster-states.")
	}
}

// printFailed prints the queries that did not list everything: each one
// with -v or when there are few, otherwise one line per cause with the
// types, so that a missing argument is not lost among disabled APIs.
func printFailed(w io.Writer, o *options, failed []tf.Failure) {
	if len(failed) <= 5 || o.verbose {
		for _, f := range failed {
			fmt.Fprintf(w, "warning: %s not fully listed (%s): %s\n", report.Clean(f.Address), f.Category, report.Clean(f.Message))
		}
	}
	if len(failed) <= 5 {
		return
	}
	byCat := map[string][]string{}
	for _, f := range failed {
		if !slices.Contains(byCat[f.Category], f.Type) {
			byCat[f.Category] = append(byCat[f.Category], f.Type)
		}
	}
	n := 0
	for _, types := range byCat {
		n += len(types)
	}
	hint := ""
	if !o.verbose {
		hint = " (-v for messages)"
	}
	fmt.Fprintf(w, "warning: %d resource types not fully listed%s:\n", n, hint)
	for _, cat := range []string{tf.FailCrash, tf.FailMissingArg, tf.FailDenied, tf.FailTruncated, tf.FailNotFound, tf.FailRejected, tf.FailRetired, tf.FailProvider, tf.FailOther, tf.FailAPIOff} {
		types := byCat[cat]
		if len(types) == 0 {
			continue
		}
		slices.Sort(types)
		shown := types
		if !o.verbose {
			// A long list (a token without most permissions) buries the
			// few causes that need a look.
			shown = firstN(types, 8)
		}
		fmt.Fprintf(w, "  %s (%d): %s\n", cat, len(types), report.Clean(strings.Join(shown, ", ")))
		if cat == tf.FailDenied && len(types) > 8 {
			fmt.Fprintln(w, "    the credentials lack permission for these, or the account does not have the product (a bare 403 does not say which):")
			fmt.Fprintln(w, "    grant the permission, or leave out products you do not use with -exclude-types (or let them pass -strict with -strict-ignore)")
		}
		if cat == tf.FailMissingArg {
			fmt.Fprintln(w, "    pass the argument with -arg, for one set of types if needed: -arg 'google_compute_*:zone=europe-west1-b,europe-west1-c' (google: zone=auto reads every zone)")
		}
	}
}

// printOwnership limits the warning to eight objects; JSON keeps every owner.
func printOwnership(w io.Writer, ownership, inState []state.Duplicate) {
	if len(ownership)+len(inState) == 0 {
		return
	}
	fmt.Fprintln(w, "warning: duplicate state ownership:")
	entries := slices.Concat(ownership, inState)
	for i, d := range entries {
		if i == 8 {
			fmt.Fprintf(w, "  and %d more\n", len(entries)-i)
			break
		}
		what := "duplicate ownership"
		if i >= len(ownership) {
			what = "duplicate in state"
		}
		identity := model.Resource{Identity: d.Identity}.IdentityString()
		if len(d.Identity) == 0 {
			identity = fmt.Sprintf("id=%v", d.ID)
		}
		why := ""
		if d.Reason != "" {
			why = " (" + strings.ReplaceAll(d.Reason, "_", " ") + ")"
		}
		var owners []string
		for _, owner := range d.Owners {
			where := strings.Join(owner.Sources, ", ")
			if owner.Serial != nil {
				where += fmt.Sprintf("; serial %d", *owner.Serial)
			}
			owners = append(owners, owner.Address+" in "+where)
		}
		fmt.Fprintf(w, "  %s %s%s: %s %s: %s\n", d.Confidence, what, why, report.Clean(d.Type), report.Clean(identity), report.Clean(strings.Join(owners, "; ")))
	}
	fmt.Fprintln(w, "  use -format json for all objects and their state sources")
}

func reasonLink(code string) string {
	if code == "" {
		return ""
	}
	return " (" + model.ReasonLink(code) + ")"
}

// scopeKeys are identity keys that tell which account a result came from.
var scopeKeys = []string{"project", "account_id", "subscription_id"}

func countTransition(fs []report.Finding, transition string) int {
	n := 0
	for _, f := range fs {
		if f.Transition == transition {
			n++
		}
	}
	return n
}

// transitionSummary counts what became of resolved findings: "1 became
// managed, 2 no longer found".
func transitionSummary(fs []report.Finding) string {
	var parts []string
	for _, t := range [][2]string{{report.BecameManaged, "became managed"}, {report.BecameIgnored, "ignored"}, {report.NoLongerFound, "no longer found"}} {
		if n := countTransition(fs, t[0]); n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, t[1]))
		}
	}
	return strings.Join(parts, ", ")
}

// colorEnabled checks each stream separately: redirecting JSON stdout must not
// affect terminal diagnostics, and redirected output must contain no ANSI codes.
// Windows consoles show the codes as text unless VT processing is enabled.
func colorEnabled(w io.Writer) bool {
	return runtime.GOOS != "windows" && isTerminal(w) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}

// failureCauses breaks the failed listings down by cause, so that a token
// without read access (fixable by its owner) is told from a tool fault.
func failureCauses(causes map[string]int) string {
	names := []struct{ category, label string }{
		{tf.FailDenied, "permission denied"}, {tf.FailRejected, "rejected, e.g. not on the plan"},
		{tf.FailRetired, "API retired"}, {tf.FailTruncated, "truncated"},
		{tf.FailAPIOff, "API not enabled"}, {tf.FailNotFound, "not found"},
		{tf.FailCrash, "provider crashed"}, {tf.FailProvider, "provider error"},
		{tf.FailMissingArg, "missing argument"}, {tf.FailOther, "other"},
	}
	var parts []string
	for _, n := range names {
		if c := causes[n.category]; c > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", c, n.label))
			delete(causes, n.category)
		}
	}
	// A category not in the list counts as "other" with the ones listed so.
	rest := 0
	for _, c := range causes {
		rest += c
	}
	if rest > 0 {
		if i := slices.IndexFunc(parts, func(p string) bool { return strings.HasSuffix(p, " other") }); i >= 0 {
			var n int
			fmt.Sscanf(parts[i], "%d", &n)
			parts[i] = fmt.Sprintf("%d other", n+rest)
		} else {
			parts = append(parts, fmt.Sprintf("%d other", rest))
		}
	}
	if len(parts) < 2 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}
