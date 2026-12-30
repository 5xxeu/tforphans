// Package report filters and prints unmanaged resources.
package report

import (
	"bufio"
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/5xxeu/tforphans/internal/glob"
	"github.com/5xxeu/tforphans/internal/model"
	"github.com/5xxeu/tforphans/internal/state"
	"github.com/5xxeu/tforphans/internal/tf"
)

// Ignore holds rules of the form TYPE_GLOB[:NAME_GLOB] [KEY=GLOB...].
// NAME_GLOB is matched against the display name, the import ID and every
// identity value. Each KEY=GLOB must hold too: KEY is an identity key
// (project=prod-*), or attr. and a path into the resource's attributes
// (attr.labels.goog-gke-node=*), which tforphans then fetches for the
// rule's types.
type Ignore struct {
	rules []ignoreRule
}

type ignoreRule struct {
	typ, name glob.Pattern
	hasName   bool
	conds     []ignoreCond
	// origin is the file and line (or preset) of the rule, for -explain.
	origin, text string
}

type ignoreCond struct {
	attr bool     // a path into attributes, not an identity key
	path []string // identity key, or attribute path
	val  glob.Pattern
}

// condition matches a trailing KEY=GLOB word.
var condition = regexp.MustCompile(`^(attr\.)?([A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z0-9_.-]+)?)=(\S*)$`)

// LoadIgnore reads an ignore file. A missing optional file is an empty rule
// set. It gives up when ctx ends (-timeout): a named pipe nobody writes to
// blocks already when it is opened. The file is parsed as it is read, so
// a huge line fails at the scanner's limit instead of filling memory (the
// file may come with a repository). The reading goroutine stays blocked
// until the process exits; nothing waits for it.
func LoadIgnore(ctx context.Context, path string, optional bool) (*Ignore, error) {
	type result struct {
		ig  *Ignore
		err error
	}
	done := make(chan result, 1)
	go func() {
		f, err := os.Open(path)
		if err != nil {
			done <- result{nil, err}
			return
		}
		defer f.Close()
		ig, err := parseIgnore(f, path)
		done <- result{ig, err}
	}()
	select {
	case res := <-done:
		if res.err != nil && optional && os.IsNotExist(res.err) {
			return &Ignore{}, nil
		}
		return res.ig, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// maxIgnoreRules bounds one ignore file: each rule compiles two patterns,
// and a repository under audit can bring the file.
const maxIgnoreRules = 100000

func ParseIgnore(r io.Reader) (*Ignore, error) { return parseIgnore(r, "ignore") }

func parseIgnore(r io.Reader, origin string) (*Ignore, error) {
	ig := &Ignore{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		l := strings.TrimSpace(sc.Text())
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if len(ig.rules) >= maxIgnoreRules {
			return nil, fmt.Errorf("line %d: more than %d rules in %s", n, maxIgnoreRules, origin)
		}
		// Conditions are the trailing KEY=GLOB words; a display name glob
		// before them may hold spaces.
		words := strings.Fields(l)
		var conds []ignoreCond
		for len(words) > 1 {
			m := condition.FindStringSubmatch(words[len(words)-1])
			if m == nil {
				break
			}
			c := ignoreCond{attr: m[1] != "", path: []string{m[2]}, val: glob.Compile(m[3])}
			if c.attr {
				c.path = strings.Split(m[2], ".")
			} else if strings.Contains(m[2], ".") {
				return nil, fmt.Errorf("line %d: %s: identity keys have no path; attribute paths start with \"attr.\"", n, words[len(words)-1])
			}
			conds = append([]ignoreCond{c}, conds...)
			words = words[:len(words)-1]
		}
		typ, name, hasName := strings.Cut(strings.Join(words, " "), ":")
		ig.rules = append(ig.rules, ignoreRule{typ: glob.Compile(strings.TrimSpace(typ)), name: glob.Compile(strings.TrimSpace(name)), hasName: hasName, conds: conds,
			origin: fmt.Sprintf("%s:%d", origin, n), text: l})
	}
	return ig, sc.Err()
}

//go:embed presets/*.ignore
var presets embed.FS

// Presets lists the built-in ignore presets.
func Presets() []string {
	entries, _ := presets.ReadDir("presets")
	var out []string
	for _, e := range entries {
		out = append(out, strings.TrimSuffix(e.Name(), ".ignore"))
	}
	return out
}

// DefaultPresets are applied unless -no-default-presets: they hide only
// objects known by marks a user cannot give their own (reserved names,
// labels and domains), or whose hiding does no harm.
var DefaultPresets = []string{"aws-system", "cloudflare-system", "gcp-system"}

// Preset returns a built-in ignore preset by name.
func Preset(name string) (*Ignore, error) {
	data, err := presets.ReadFile("presets/" + name + ".ignore")
	if err != nil || strings.ContainsAny(name, "/.") {
		return nil, fmt.Errorf("unknown ignore preset %q (have %s)", name, strings.Join(Presets(), ", "))
	}
	return parseIgnore(strings.NewReader(string(data)), "preset "+name)
}

// Merge adds the rules of other.
func (ig *Ignore) Merge(other *Ignore) { ig.rules = append(ig.rules, other.rules...) }

// Attributes returns the top-level attributes that rules for typ look at,
// which have to be fetched (include_resource) for the type.
func (ig *Ignore) Attributes(typ string) []string {
	var out []string
	for _, rule := range ig.rules {
		if !rule.typ.Match(typ) {
			continue
		}
		for _, c := range rule.conds {
			if c.attr && !slices.Contains(out, c.path[0]) {
				out = append(out, c.path[0])
			}
		}
	}
	return out
}

func (ig *Ignore) Match(r model.Resource) bool {
	_, ok := ig.Rule(r)
	return ok
}

// Rule names the first rule that matches r: where it is written and its
// text ("preset aws-system:3: aws_default_security_group").
func (ig *Ignore) Rule(r model.Resource) (string, bool) {
	for _, rule := range ig.rules {
		if rule.typ.Match(r.Type) && rule.matchName(r) && rule.matchConds(r) {
			return rule.origin + ": " + rule.text, true
		}
	}
	return "", false
}

func (rule ignoreRule) matchName(r model.Resource) bool {
	if !rule.hasName {
		return true
	}
	cands := []string{r.DisplayName, r.BaseName, r.ImportID}
	for _, v := range r.Identity {
		if s, ok := model.Scalar(v); ok {
			cands = append(cands, s)
		}
	}
	for _, c := range cands {
		if c != "" && rule.name.Match(c) {
			return true
		}
	}
	return false
}

func (rule ignoreRule) matchConds(r model.Resource) bool {
	for _, c := range rule.conds {
		var v any = r.Identity
		if c.attr {
			v = r.Attributes
		}
		for _, p := range c.path {
			m, ok := v.(map[string]any)
			if !ok {
				return false
			}
			if v, ok = m[p]; !ok {
				return false
			}
		}
		s, ok := model.Scalar(v)
		if !ok || !c.val.Match(s) {
			return false
		}
	}
	return true
}

// UnreadState is a root module whose state could not be read, with the
// line of the error that says why.
type UnreadState struct {
	Root  string `json:"root"`
	Error string `json:"error"`
	// ReasonCode is set when tforphans itself explains why nothing was read
	// ("no_roots_found"); empty for errors reported by terraform or a backend.
	ReasonCode string `json:"reason_code,omitempty"`
}

// NoRootsFound is the ReasonCode of a -state-roots tree without any root.
const NoRootsFound = "no_roots_found"

// NewUnreadState keeps the telling line of err: terraform's "Error: ..."
// line when there is one, else the first.
//
// Errors of several workspaces ("workspace NAME: ...") are shortened one by
// one and keep their names.
func NewUnreadState(root string, err error) UnreadState {
	var parts, hints []string
	ws, first, found := "", "", false
	flush := func() {
		if !found && first != "" && !slices.Contains(parts, first) {
			parts = append(parts, first)
		}
	}
	for _, l := range strings.Split(err.Error(), "\n") {
		l = errorLine(strings.TrimSpace(l))
		// tforphans' own advice ("(a required_version rejects this
		// terraform: ...)") comes after the error and is kept.
		if strings.HasPrefix(l, "(") && strings.HasSuffix(l, ")") {
			if !slices.Contains(hints, l) {
				hints = append(hints, l)
			}
			continue
		}
		if name, ok := strings.CutPrefix(l, "workspace "); ok {
			if n, _, ok := strings.Cut(name, ": "); ok {
				flush()
				ws, first, found = "workspace "+n+": ", l, false
				continue
			}
		}
		if first == "" {
			first = ws + l
		}
		if strings.HasPrefix(l, "Error: ") && !slices.Contains(parts, ws+l) {
			parts = append(parts, ws+l)
			found = true
		}
	}
	flush()
	return UnreadState{Root: root, Error: strings.Join(slices.Concat(parts, hints), "; ")}
}

var (
	ansiEscape = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	// Terragrunt prefixes its log lines with a time and a level, and the
	// lines it passes on from terraform with STDERR and the program name.
	terragruntPrefix = regexp.MustCompile(`^(?:\d{2}:\d{2}:\d{2}(?:\.\d+)?\s+)?(ERROR|STDERR)\s+(?:\[[^\]]*\]\s+)?(?:(?:terraform|tofu):\s+)?`)
)

// errorLine turns a Terragrunt log line into the form terraform prints, so
// that "ERROR  [unit] ..." counts as an error and not as noise.
func errorLine(l string) string {
	l = ansiEscape.ReplaceAllString(l, "")
	m := terragruntPrefix.FindStringSubmatch(l)
	if m == nil {
		return l
	}
	rest := strings.TrimSpace(l[len(m[0]):])
	if m[1] == "ERROR" && !strings.HasPrefix(rest, "Error: ") {
		return "Error: " + rest
	}
	return rest
}

// Summary describes how complete the scan was.
type Summary struct {
	States                     int               `json:"states"`
	DuplicateOwnership         int               `json:"duplicate_ownership"`
	PossibleDuplicateOwnership int               `json:"possible_duplicate_ownership"`
	DuplicateInState           int               `json:"duplicate_in_state"`
	Ownership                  []state.Duplicate `json:"-"`
	// Explain is set with -explain: why each live object counts as it does.
	Explain []Explanation     `json:"-"`
	InState []state.Duplicate `json:"-"`
	// UnreadStates are root modules whose state could not be read in full:
	// their objects may show as unmanaged.
	UnreadStates []UnreadState `json:"unread_states,omitempty"`
	// UnclassifiedTerragrunt are terragrunt.hcl files taken for shared
	// configuration because units include them, though one of them may be a
	// unit with generated configuration whose state was not read. Confirm
	// with -terragrunt-parent, or read it with -terragrunt-unit.
	UnclassifiedTerragrunt []string `json:"unclassified_terragrunt,omitempty"`
	// FailedSources are roots, scans and plugins that failed as a whole:
	// the run went on with the others, and exits 1 after the report.
	FailedSources []FailedSource `json:"failed_sources,omitempty"`
	// ManagedByIdentity counts managed objects matched by the resource
	// identity in state; the others were matched by attributes.
	ManagedByIdentity int `json:"managed_by_identity"`
	Live              int `json:"live"`
	// Managed counts objects matched to state, with their account or
	// cluster confirmed.
	Managed int `json:"managed"`
	// Uncertain counts objects matched to state whose account or cluster
	// state could not confirm (no identity, Proxmox, plugin results marked
	// unverified): managed, or an object of the same ID elsewhere.
	Uncertain int `json:"uncertain"`
	Ignored   int `json:"ignored"`
	Orphans   int `json:"orphans"`
	Queried   int `json:"queried_types"`
	// APIOff counts failed listings whose API is not enabled (they are in
	// failed_queries too); they count as gaps unless -strict-api=false.
	APIOff int `json:"api_not_enabled,omitempty"`
	// StrictIgnored counts failed listings and skipped types that
	// -strict-ignore kept from making coverage incomplete.
	StrictIgnored int `json:"strict_ignored,omitempty"`
	// Complete is false when something was not checked: failed or
	// truncated listings, unread states, plugin errors, types that needed
	// a check and were skipped.
	Complete bool `json:"complete"`
	// Environment is the -environment label: a baseline from another
	// environment proves nothing about this one.
	Environment       string `json:"environment,omitempty"`
	StatesComplete    bool   `json:"states_complete"`
	DiscoveryComplete bool   `json:"discovery_complete"`
	// CoverageLevel is "full" when the run is complete and no resource type
	// of the states is unlisted (see UnlistedTypes), "partial" otherwise,
	// "unsupported" when nothing could be listed at all.
	CoverageLevel string `json:"coverage_level"`
	// RefreshFailed are the states (root, workspace) whose -refresh failed
	// and whose stored state was read instead: resource identities were
	// not refreshed, so discovery is not complete.
	RefreshFailed []string           `json:"refresh_failed,omitempty"`
	Providers     []ProviderCoverage `json:"providers,omitempty"`
	// UnlistedTypes are types in the states that their provider cannot
	// list: objects of them are never checked.
	UnlistedTypes []UnlistedType `json:"unlisted_types,omitempty"`
	// UnqueriedTypes are types in the states whose provider this run never
	// asked at all, so no coverage of them is known (-types and
	// -exclude-types left out are not listed).
	UnqueriedTypes []UnlistedType `json:"unqueried_types,omitempty"`
	// Listable holds the types, with their provider family, that a provider
	// schema read, a scan or a plugin can list; QueriedFamilies the provider
	// families asked at all. See AddListable.
	Listable        map[[2]string]bool `json:"-"`
	QueriedFamilies map[string]bool    `json:"-"`
	// Listings tie actual type listings to their source and provider family.
	Listings []Listing `json:"listings,omitempty"`
	// UnqueriedRoots are roots whose requested query could not start.
	UnqueriedRoots []string `json:"-"`
	// Ran counts list block instances that started and types that scans
	// listed: what was actually checked, unlike Queried, which counts
	// blocks (a block with for_each = {} runs nothing).
	Ran int `json:"-"`
	// AllFailed is set when listings ran but none finished and every
	// failure counts as a gap (after -strict-api and -strict-ignore): the
	// run checked nothing, whatever Ran says.
	AllFailed bool `json:"-"`
	// Checks are the listings that ran to the end, with or without
	// results.
	Checks   []tf.Check   `json:"-"`
	Skipped  []tf.Skip    `json:"skipped_types,omitempty"`
	Failed   []tf.Failure `json:"failed_queries,omitempty"`
	Warnings []string     `json:"warnings,omitempty"`
	// Notes are hints that do not make coverage incomplete.
	Notes []string `json:"notes,omitempty"`
	// NoList are providers whose installed version has no list resources.
	NoList []string `json:"providers_without_list,omitempty"`
	// ByType counts the live objects of each type by outcome.
	ByType map[string]*TypeCount `json:"by_type"`
	// ByScope counts them by where they live ("zone example.com", "project
	// p"), when that is known.
	ByScope map[string]*TypeCount `json:"by_scope,omitempty"`
	// Coverage says for every type and scope whether it was listed in full.
	Coverage []Coverage `json:"coverage"`
	// Expected are the scopes -expect names, each confirmed or a gap.
	Expected []Expected `json:"expected,omitempty"`
}

type TypeCount struct {
	Live      int `json:"live"`
	Managed   int `json:"managed"`
	Uncertain int `json:"uncertain"`
	Ignored   int `json:"ignored"`
	Orphans   int `json:"orphans"`
}

// Uncertain is a live object matched to state without proof that the state
// instance is in the same account or cluster.
type Uncertain struct {
	model.Resource
	StateAddress string `json:"state_address"`
}

// Coverage statuses.
const (
	Complete   = "complete"   // listed, nothing failed
	Incomplete = "incomplete" // a listing failed or was cut off
	Skipped    = "skipped"    // left out on purpose or cannot be listed (see skipped_types)
)

// Coverage is how far one type was listed in one scope. Scope "" stands for
// the type as a whole: a failure without a scope concerns all of them.
type Coverage struct {
	Type   string `json:"type"`
	Scope  string `json:"scope,omitempty"`
	Status string `json:"status"`
	// Reasons are the failure categories (see failed_queries), the
	// reason a type was skipped, or GapPrefix and the reason a type that
	// needed a check was skipped.
	Reasons       []string         `json:"reasons,omitempty"`
	ReasonDetails []CoverageReason `json:"reason_details,omitempty"`
	TypeCount
}

// CoverageReason pairs stable metadata with one existing human reason.
type CoverageReason struct {
	model.ReasonDetails
	Reason string `json:"reason"`
}

// GapPrefix starts the reason of a type that needed a check and was
// skipped (see BuildCoverage).
const GapPrefix = "skipped: "

// StrictIgnored starts the reason of a failure or a skip that -strict-ignore
// kept from being a gap.
const StrictIgnored = "-strict-ignore: "

// BuildCoverage combines the counts per type and scope with the listings
// that ran (checks), the types skipped and the listings that failed.
// Every scope a check read gets a row, also one without objects. A type
// skipped where a check was needed (a required argument, a provider with
// only aliases) is incomplete unless the same root listed it through the
// same provider (the user's own list block with an alias of it) and, for a
// scan, in the same kind of scope: another root, provider or kind of scope
// (accounts for zones) may look elsewhere. A type left out on
// purpose (excluded) is skipped, and only when nothing listed it. failed
// must be classified.
func BuildCoverage(counts map[[2]string]*TypeCount, checks []tf.Check, skipped []tf.Skip, failed []tf.Failure) []Coverage {
	byKey := map[[2]string]*Coverage{}
	types := map[string]bool{}
	entry := func(typ, scope string) *Coverage {
		k := [2]string{typ, scope}
		if byKey[k] == nil {
			byKey[k] = &Coverage{Type: typ, Scope: scope, Status: Complete}
			types[typ] = true
		}
		return byKey[k]
	}
	for k, c := range counts {
		entry(k[0], k[1]).TypeCount = *c
	}
	checked := map[[4]string]bool{} // type, root, provider, scope kind
	for _, c := range checks {
		checked[[4]string{c.Type, c.Root, c.Provider, c.Kind}] = true
		if c.Scope != "" {
			entry(c.Type, c.Scope)
		}
	}
	for _, c := range checks {
		if c.Scope == "" && !types[c.Type] {
			entry(c.Type, "")
		}
	}
	details := map[[2]string]map[string][]model.ReasonDetails{}
	remember := func(c *Coverage, why string, d model.ReasonDetails) {
		k := [2]string{c.Type, c.Scope}
		if details[k] == nil {
			details[k] = map[string][]model.ReasonDetails{}
		}
		if d.ReasonCode == "" {
			d = model.Reason("listing_skipped", d.MissingKeys...)
		}
		// Human wording is not unique to a cause. Keep different codes
		// and actions, merging key names only for the same cause.
		for i, previous := range details[k][why] {
			if previous.ReasonCode == d.ReasonCode && previous.Action == d.Action {
				d.MissingKeys = model.Reason(d.ReasonCode, append(slices.Clone(previous.MissingKeys), d.MissingKeys...)...).MissingKeys
				details[k][why][i] = d
				return
			}
		}
		details[k][why] = append(details[k][why], d)
	}
	addReason := func(c *Coverage, why string, d model.ReasonDetails) {
		remember(c, why, d)
		c.Status = Incomplete
		if !slices.Contains(c.Reasons, why) {
			c.Reasons = append(c.Reasons, why)
		}
	}
	for _, f := range failed {
		why := f.Category
		if why == "" {
			why = tf.FailOther
		}
		if f.Scope != "" || !types[f.Type] {
			addReason(entry(f.Type, f.Scope), why, f.ReasonDetails())
			continue
		}
		for _, c := range byKey {
			if c.Type == f.Type {
				addReason(c, why, f.ReasonDetails())
			}
		}
	}
	isSkipped := map[string]bool{}
	for _, sk := range skipped {
		if !sk.Excluded {
			if checked[[4]string{sk.Type, sk.Root, sk.Provider, sk.Kind}] {
				continue
			}
			scope := ""
			if sk.Root != "" {
				scope = "root " + sk.Root
			}
			addReason(entry(sk.Type, scope), GapPrefix+sk.Reason, sk.ReasonDetails)
			continue
		}
		// A disabled API in one root says nothing about another root
		// that listed the type: it keeps a row of its own. So does a gap
		// that -strict-ignore lets pass, to stay visible.
		if sk.Reason == tf.FailAPIOff && sk.Root != "" || strings.HasPrefix(sk.Reason, StrictIgnored) {
			if checked[[4]string{sk.Type, sk.Root, sk.Provider, sk.Kind}] {
				continue
			}
			scope := ""
			if sk.Root != "" {
				scope = "root " + sk.Root
			}
			c := entry(sk.Type, scope)
			if c.Status == Complete {
				c.Status = Skipped
			}
			remember(c, sk.Reason, sk.ReasonDetails)
			if !slices.Contains(c.Reasons, sk.Reason) {
				c.Reasons = append(c.Reasons, sk.Reason)
			}
			continue
		}
		if types[sk.Type] && !isSkipped[sk.Type] {
			continue
		}
		isSkipped[sk.Type] = true
		c := entry(sk.Type, "")
		if c.Status == Complete {
			c.Status = Skipped
		}
		remember(c, sk.Reason, sk.ReasonDetails)
		if !slices.Contains(c.Reasons, sk.Reason) {
			c.Reasons = append(c.Reasons, sk.Reason)
		}
	}
	out := make([]Coverage, 0, len(byKey))
	for _, c := range byKey {
		slices.Sort(c.Reasons)
		for _, why := range c.Reasons {
			causes := details[[2]string{c.Type, c.Scope}][why]
			slices.SortFunc(causes, func(a, b model.ReasonDetails) int {
				if cmp := strings.Compare(a.ReasonCode, b.ReasonCode); cmp != 0 {
					return cmp
				}
				return strings.Compare(a.Action, b.Action)
			})
			for _, d := range causes {
				c.ReasonDetails = append(c.ReasonDetails, CoverageReason{ReasonDetails: d, Reason: why})
			}
		}
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type < out[j].Type
		}
		return out[i].Scope < out[j].Scope
	})
	return out
}

// typeStatus folds the coverage of each type over its scopes: incomplete
// when one scope is.
func typeStatus(cov []Coverage) map[string]string {
	// A scope that was listed outweighs one skipped elsewhere; a gap
	// outweighs both.
	rank := map[string]int{Skipped: 1, Complete: 2, Incomplete: 3}
	out := map[string]string{}
	for _, c := range cov {
		if rank[c.Status] > rank[out[c.Type]] {
			out[c.Type] = c.Status
		}
	}
	return out
}

// SummaryTable prints the counts per type, types with orphans first, and
// the types that were not fully listed.
//
// With a baseline the first line says how many findings are new and how
// many were known before, as the text report does.
func SummaryTable(w io.Writer, s Summary, baseline ...*Baseline) error {
	if len(baseline) > 0 && baseline[0] != nil {
		b := baseline[0]
		Section(w, "Baseline")
		fmt.Fprintf(w, "NEW %d, KNOWN %d, resolved %d, not verified %d\n\n", b.New, b.Known, b.Resolved, b.Unverified)
	}
	Section(w, "Resources by type")
	// Incomplete types without objects get a row too: a skipped or failed
	// type is where unmanaged objects may hide.
	byType := maps.Clone(s.ByType)
	if byType == nil {
		byType = map[string]*TypeCount{}
	}
	status := typeStatus(s.Coverage)
	for t, st := range status {
		if st == Incomplete && byType[t] == nil {
			byType[t] = &TypeCount{}
		}
	}
	if err := countTable(w, "TYPE", byType, s, status); err != nil {
		return err
	}
	if len(s.ByScope) > 0 {
		fmt.Fprintln(w)
		Section(w, "Resources by scope")
		if err := countTable(w, "SCOPE", s.ByScope, s, nil); err != nil {
			return err
		}
	}
	byCat := map[string][]string{}
	var cats []string
	for _, f := range s.Failed {
		if !slices.Contains(cats, f.Category) {
			cats = append(cats, f.Category)
		}
		if !slices.Contains(byCat[f.Category], f.Type) {
			byCat[f.Category] = append(byCat[f.Category], f.Type)
		}
	}
	const gap = "skipped, needed a check"
	for _, c := range s.Coverage {
		if !slices.ContainsFunc(c.Reasons, func(r string) bool { return strings.HasPrefix(r, GapPrefix) }) {
			continue
		}
		if !slices.Contains(cats, gap) {
			cats = append(cats, gap)
		}
		if !slices.Contains(byCat[gap], c.Type) {
			byCat[gap] = append(byCat[gap], c.Type)
		}
	}
	if len(cats) > 0 {
		fmt.Fprintln(w, "\nnot fully listed:")
	}
	slices.Sort(cats)
	for _, c := range cats {
		types := byCat[c]
		slices.Sort(types)
		if c == "" {
			c = "failed"
		}
		if _, err := fmt.Fprintf(w, "  %s (%d): %s\n", c, len(types), Clean(strings.Join(types, ", "))); err != nil {
			return err
		}
	}
	return nil
}

// countTable prints counts by type or scope, most unmanaged first, with the
// coverage of each row when status is given.
func countTable(w io.Writer, title string, counts map[string]*TypeCount, s Summary, status map[string]string) error {
	keys := slices.Collect(maps.Keys(counts))
	sort.Slice(keys, func(i, j int) bool {
		a, b := counts[keys[i]], counts[keys[j]]
		if a.Orphans != b.Orphans {
			return a.Orphans > b.Orphans
		}
		if a.Uncertain != b.Uncertain {
			return a.Uncertain > b.Uncertain
		}
		return keys[i] < keys[j]
	})
	var table bytes.Buffer
	tw := tabwriter.NewWriter(&table, 0, 4, 2, ' ', tabwriter.AlignRight)
	fmt.Fprint(tw, title+"\tLIVE\tMANAGED\tUNCERTAIN\tIGNORED\tUNMANAGED\t")
	if status != nil {
		fmt.Fprint(tw, "COVERAGE\t")
	}
	fmt.Fprintln(tw)
	for _, k := range keys {
		c := counts[k]
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%d\t", Clean(k), c.Live, c.Managed, c.Uncertain, c.Ignored, c.Orphans)
		if status != nil {
			fmt.Fprintf(tw, "%s\t", status[k])
		}
		fmt.Fprintln(tw)
	}
	fmt.Fprintf(tw, "total\t%d\t%d\t%d\t%d\t%d\t", s.Live, s.Managed, s.Uncertain, s.Ignored, s.Orphans)
	if status != nil {
		total := Complete
		if !s.Complete {
			total = Incomplete
		}
		fmt.Fprintf(tw, "%s\t", total)
	}
	fmt.Fprintln(tw)
	if err := tw.Flush(); err != nil {
		return err
	}
	return writeTable(w, table.String(), true)
}

// scopeIdentityKeys name the account or zone in an identity. Within a scope
// heading that names their value, rows leave them out.
var scopeIdentityKeys = []string{"account_id", "zone_id", "project", "subscription_id"}

// orphanTable prints one block per scope, in the order given (sorted by
// scope): a heading with the scope and the identity keys every row of it
// shares, then its rows without them; types are separated by a blank row.
// A source shared by all rows is said once instead of in a column.
func orphanTable(w io.Writer, orphans []model.Resource) error {
	oneSource := !slices.ContainsFunc(orphans, func(r model.Resource) bool { return r.Source != orphans[0].Source })
	scoped := slices.ContainsFunc(orphans, func(r model.Resource) bool { return r.ScopeName != "" })
	if oneSource && orphans[0].Source != "" {
		by := Clean(orphans[0].Source)
		if strings.HasPrefix(orphans[0].ListAddress, "list.") {
			// Listed by terraform query: the source is the root directory;
			// -scan results have data source addresses.
			by = "terraform query in " + by
		}
		fmt.Fprintf(w, "All found by %s.\n", by)
	}
	var table bytes.Buffer
	tw := tabwriter.NewWriter(&table, 0, 4, 2, ' ', 0)
	columns := "TYPE\tNAME\tIDENTITY"
	if !oneSource {
		columns += "\tSOURCE"
	}
	fmt.Fprintln(tw, columns)
	separator := strings.Repeat("\t", strings.Count(columns, "\t"))
	headings := map[int]string{}
	line := 1
	for start := 0; start < len(orphans); {
		end := start + 1
		for end < len(orphans) && orphans[end].ScopeName == orphans[start].ScopeName {
			end++
		}
		group := orphans[start:end]
		// Without a heading nothing would say the keys left out.
		var shared map[string]string
		if scoped {
			shared = sharedScopeKeys(group)
		}
		if start > 0 {
			fmt.Fprintln(tw, separator)
			line++
		}
		if scoped {
			name := group[0].ScopeName
			if name == "" {
				name = "no scope"
			}
			var keys []string
			for _, k := range slices.Sorted(maps.Keys(shared)) {
				keys = append(keys, k+"="+shared[k])
			}
			if len(keys) > 0 {
				name += " (" + strings.Join(keys, ", ") + ")"
			}
			headings[line] = fmt.Sprintf("%s: %d", Clean(name), len(group))
		}
		for i, r := range group {
			if i > 0 && r.Type != group[i-1].Type {
				fmt.Fprintln(tw, separator)
				line++
			}
			rest := model.Resource{Identity: maps.Clone(r.Identity)}
			for k, v := range shared {
				if c, ok := model.Canonical(rest.Identity[k]); ok && c == v {
					delete(rest.Identity, k)
				}
			}
			fmt.Fprintf(tw, "%s\t%s\t%s", Clean(r.Type), Clean(r.DisplayName), Clean(rest.IdentityString()))
			if !oneSource {
				fmt.Fprintf(tw, "\t%s", Clean(r.Source))
			}
			fmt.Fprintln(tw)
			line++
		}
		start = end
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	var out strings.Builder
	for i, l := range strings.SplitAfter(table.String(), "\n") {
		if h, ok := headings[i]; ok {
			out.WriteString(Accent(w, Heading, h) + "\n")
		}
		if strings.TrimSpace(l) != "" {
			l = "  " + l
		}
		out.WriteString(l)
	}
	return writeTable(w, out.String(), false)
}

// sharedScopeKeys are the scope keys whose value is the same in every row
// that has them, and that some row has.
func sharedScopeKeys(rs []model.Resource) map[string]string {
	shared := map[string]string{}
	for _, k := range scopeIdentityKeys {
		value, ok := "", true
		for _, r := range rs {
			raw, present := r.Identity[k]
			if !present {
				continue
			}
			c, scalar := model.Canonical(raw)
			if !scalar || c == "" || value != "" && c != value {
				ok = false
				break
			}
			value = c
		}
		if ok && value != "" {
			shared[k] = value
		}
	}
	return shared
}

// Text prints the unmanaged objects, then those that may be managed.
func Text(w io.Writer, orphans []model.Resource, uncertain []Uncertain) error {
	return TextWith(w, orphans, uncertain, TextOptions{})
}

// TextOptions qualify the empty result of TextWith.
type TextOptions struct {
	// New: a run with -baseline, orphans holds only the new findings, so
	// "none" must not read as "nothing unmanaged".
	New bool
	// Incomplete: coverage has gaps, so "none" is not an all-clear.
	Incomplete bool
}

// TextWith is Text with the empty result worded by opt.
func TextWith(w io.Writer, orphans []model.Resource, uncertain []Uncertain, opt TextOptions) error {
	title, none := "Unmanaged resources", "No unmanaged resources found"
	if opt.New {
		title, none = "New unmanaged resources", "No new unmanaged resources found"
	}
	if opt.Incomplete {
		none += ", but coverage is incomplete (see Coverage)."
	} else {
		none += "."
	}
	// A failed write (a full disk under > report.txt) must fail the run.
	var err error
	println := func(a ...any) {
		if err == nil {
			_, err = fmt.Fprintln(w, a...)
		}
	}
	if len(orphans) == 0 {
		println(SectionLine(w, title+" (0)"))
		// Uncertain objects below may be unmanaged, and a gap may hide
		// some: no all-clear color then.
		tone := Good
		if len(uncertain) > 0 || opt.Incomplete {
			tone = ""
		}
		println(Accent(w, tone, none))
	} else {
		println(SectionLine(w, fmt.Sprintf("%s (%d)", title, len(orphans))))
		if err != nil {
			return err
		}
		if err := orphanTable(w, orphans); err != nil {
			return err
		}
	}
	if len(uncertain) == 0 || err != nil {
		return err
	}
	println()
	println(SectionLine(w, fmt.Sprintf("Uncertain resources (%d)", len(uncertain))))
	println("Matched to state, but the account or cluster could not be confirmed.")
	println()
	if err != nil {
		return err
	}
	var table bytes.Buffer
	tw := tabwriter.NewWriter(&table, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TYPE\tNAME\tIDENTITY\tSOURCE\tSTATE ADDRESS")
	for _, u := range uncertain {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", Clean(u.Type), Clean(u.DisplayName), Clean(u.IdentityString()), Clean(u.Source), Clean(u.StateAddress))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	return writeTable(w, table.String(), false)
}

func JSON(w io.Writer, orphans []model.Resource, uncertain []Uncertain, s Summary, baseline ...*Baseline) error {
	if orphans == nil {
		orphans = []model.Resource{}
	}
	if uncertain == nil {
		uncertain = []Uncertain{}
	}
	if s.Coverage == nil {
		s.Coverage = []Coverage{}
	}
	var b *Baseline
	if len(baseline) > 0 {
		b = baseline[0]
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(struct {
		SchemaVersion      int               `json:"schema_version"`
		Orphans            []model.Resource  `json:"orphans"`
		Uncertain          []Uncertain       `json:"uncertain"`
		Summary            Summary           `json:"summary"`
		DuplicateOwnership []state.Duplicate `json:"duplicate_ownership,omitempty"`
		DuplicateInState   []state.Duplicate `json:"duplicate_in_state,omitempty"`
		Baseline           *Baseline         `json:"baseline,omitempty"`
		Explain            []Explanation     `json:"explain,omitempty"`
	}{SchemaVersion, orphans, uncertain, s, s.Ownership, s.InState, b, s.Explain})
}

// Explanation says why a live object counts as managed, uncertain,
// ignored or unmanaged (-explain).
type Explanation struct {
	model.ReasonDetails
	Type         string         `json:"type"`
	Identity     map[string]any `json:"identity"`
	DisplayName  string         `json:"display_name"`
	Scope        string         `json:"scope,omitempty"`
	Source       string         `json:"source"`
	Status       string         `json:"status"`
	Reason       string         `json:"reason"`
	StateAddress string         `json:"state_address,omitempty"`
	StateSource  string         `json:"state_source,omitempty"`
	Rule         string         `json:"rule,omitempty"`
}

// explainCompactAbove is the number of explanations from which the text
// output groups them unless -v asks for every object.
const explainCompactAbove = 20

// ExplainText prints one line per live object: its status and why. A long
// list is grouped (same status, type and reason code, with a count and the
// first object as an example) unless verbose: the JSON keeps every object.
func ExplainText(w io.Writer, es []Explanation, verbose bool) error {
	if len(es) == 0 {
		return nil
	}
	fmt.Fprintln(w)
	Section(w, "Why (-explain)")
	var table bytes.Buffer
	tw := tabwriter.NewWriter(&table, 0, 4, 2, ' ', 0)
	row := func(e Explanation, more int) {
		why := Clean(e.Reason) + reasonReference(e.ReasonCode)
		if more > 0 {
			why += fmt.Sprintf(" (and %d more like it; -v lists every object)", more)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", e.Status, Clean(e.Type), Clean(e.DisplayName),
			Clean((model.Resource{Identity: e.Identity}).IdentityString()), why)
	}
	fmt.Fprintln(tw, "STATUS\tTYPE\tNAME\tIDENTITY\tWHY")
	if verbose || len(es) <= explainCompactAbove {
		for _, e := range es {
			row(e, 0)
		}
	} else {
		type key struct{ status, typ, code string }
		first := map[key]int{}
		count := map[key]int{}
		var order []key
		for i, e := range es {
			k := key{e.Status, e.Type, e.ReasonCode}
			if _, ok := first[k]; !ok {
				first[k] = i
				order = append(order, k)
			}
			count[k]++
		}
		for _, k := range order {
			row(es[first[k]], count[k]-1)
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	return writeTable(w, table.String(), false)
}

// SchemaVersion of the JSON output. It goes up when a field is removed or
// changes its meaning or type; new fields do not change it.
const SchemaVersion = 1

// Import writes Terraform import blocks for the orphans. Feed them to
// `terraform plan -generate-config-out=generated.tf` to get resource blocks.
// When the orphans come from several roots or plugins, the blocks are
// grouped by source, since each group belongs in its own root module.
//
// reserved holds addresses (<type>.<name>) already used by state or
// configuration; generated names avoid them, since importing into a taken
// address either fails or binds the object to someone else's configuration.
//
// It returns the number of blocks written: an object whose type or provider
// is not a plain name is only noted in a comment.
func Import(w io.Writer, orphans []model.Resource, reserved map[string]bool) (int, error) {
	sources := map[string]bool{}
	for _, r := range orphans {
		sources[r.Source] = true
	}
	grouped := len(sources) > 1
	if grouped {
		orphans = append([]model.Resource(nil), orphans...)
		sort.SliceStable(orphans, func(i, j int) bool { return orphans[i].Source < orphans[j].Source })
	}
	used := maps.Clone(reserved)
	if used == nil {
		used = map[string]bool{}
	}
	var b strings.Builder
	written := 0
	// The next suffix to try per base name: used only grows, so a name that
	// was taken stays taken and the search need not start over at 2 (that
	// made N objects with one name N^2/2 lookups).
	nextSuffix := map[string]int{}
	for i, r := range orphans {
		// Types and identity keys come from providers and plugins; anything
		// that is not a plain type name is not written as configuration.
		if !typeName.MatchString(r.Type) || (r.Provider != "" && !localName.MatchString(r.Provider)) {
			fmt.Fprintf(&b, "# skipped: %s is not a valid resource type or provider name\n\n", tf.HCLString(r.Type))
			continue
		}
		if grouped && (i == 0 || orphans[i-1].Source != r.Source) {
			fmt.Fprintf(&b, "# Found by %s\n\n", Clean(r.Source))
		}
		base := resourceName(r)
		name := base
		if used[r.Type+"."+name] {
			baseKey := r.Type + "." + base
			i := max(2, nextSuffix[baseKey])
			for ; used[r.Type+"."+fmt.Sprintf("%s_%d", base, i)]; i++ {
			}
			name = fmt.Sprintf("%s_%d", base, i)
			nextSuffix[baseKey] = i + 1
		}
		used[r.Type+"."+name] = true
		fmt.Fprintf(&b, "import {\n  to = %s.%s\n", r.Type, name)
		if r.Provider != "" {
			fmt.Fprintf(&b, "  provider = %s\n", r.Provider)
		}
		if r.UndeclaredProvider != "" {
			fmt.Fprintf(&b, "  # the root module does not declare %s: add it to required_providers\n  # (and set provider = <its local name>), or move this block into the module\n", Clean(r.UndeclaredProvider))
		}
		if r.ScopeName != "" {
			fmt.Fprintf(&b, "  # in %s\n", Clean(r.ScopeName))
		}
		if r.ImportNote != "" {
			for _, line := range strings.Split(r.ImportNote, "\n") {
				fmt.Fprintf(&b, "  # %s\n", Clean(line))
			}
		}
		if r.ImportID != "" {
			fmt.Fprintf(&b, "  id = %s\n", tf.HCLString(r.ImportID))
		} else {
			b.WriteString("  identity = {\n")
			for _, k := range model.SortedKeys(r.Identity) {
				if r.Identity[k] == nil {
					continue
				}
				fmt.Fprintf(&b, "    %s = %s\n", tf.HCLString(k), hclValue(r.Identity[k]))
			}
			b.WriteString("  }\n")
		}
		b.WriteString("}\n\n")
		written++
	}
	_, err := io.WriteString(w, b.String())
	return written, err
}

var (
	nonIdent  = regexp.MustCompile(`[^a-z0-9]+`)
	typeName  = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*$`)
	localName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9-]*(\.[a-zA-Z_][a-zA-Z0-9_-]*)?$`)
)

func resourceName(r model.Resource) string {
	base := r.DisplayName
	if r.BaseName != "" {
		base = r.BaseName
	}
	if r.TagName != "" {
		base = r.TagName
	}
	n := identName(base)
	if n == "" {
		// A name in another script (Cyrillic VM names) leaves nothing.
		n = identName(r.IdentityString())
	}
	if len(n) > 60 {
		n = strings.TrimRight(n[:60], "_")
	}
	if n == "" || (n[0] >= '0' && n[0] <= '9') {
		n = "r_" + n
	}
	return n
}

// Clean flattens s to one line and drops control characters, since names
// and error messages come from APIs and could carry terminal escape
// sequences. Format characters (bidi overrides, zero-width spaces) are
// shown as \uXXXX: they could reorder or hide text, and dropping them
// would make two different IDs look the same.
func Clean(s string) string {
	return strings.Join(strings.Fields(clean(s, " ", func(rune) bool { return false })), " ")
}

// CleanLines drops control characters except newlines and tabs, for
// multi-line messages such as errors with provider diagnostics.
func CleanLines(s string) string {
	return clean(s, "", func(r rune) bool { return r == '\n' || r == '\t' })
}

// clean replaces control characters other than keep with ctrl and
// spells out format characters.
func clean(s, ctrl string, keep func(rune) bool) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case keep(r):
			b.WriteRune(r)
		case unicode.IsControl(r):
			b.WriteString(ctrl)
		case unicode.Is(unicode.Cf, r):
			fmt.Fprintf(&b, "\\u%04X", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// hclValue renders a JSON value as an HCL expression: strings quoted
// without template sequences, lists as tuples, objects with quoted keys.
func hclValue(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case string:
		return tf.HCLString(t)
	case []any:
		parts := make([]string, len(t))
		for i, e := range t {
			parts[i] = hclValue(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		parts := make([]string, 0, len(t))
		for _, k := range model.SortedKeys(t) {
			parts = append(parts, tf.HCLString(k)+" = "+hclValue(t[k]))
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	default:
		if s, ok := model.Scalar(t); ok {
			return s
		}
		return "null"
	}
}

func identName(s string) string {
	return strings.Trim(nonIdent.ReplaceAllString(strings.ToLower(s), "_"), "_")
}

// UnlistedType is a resource type found in the states that no listing
// covers, though its provider was queried.
type UnlistedType struct {
	Type      string `json:"type"`
	Provider  string `json:"provider"`
	Instances int    `json:"instances"`
}

// AddListable records that the provider (any address form) was asked and
// can list the types. An empty provider (a plugin result without
// provider_source) lists the types for every provider family, as matching
// treats it.
func (s *Summary) AddListable(provider string, types ...string) {
	if s.Listable == nil {
		s.Listable, s.QueriedFamilies = map[[2]string]bool{}, map[string]bool{}
	}
	family := ""
	if provider != "" {
		family = model.ProviderFamily(provider)
		s.QueriedFamilies[family] = true
	}
	for _, t := range types {
		s.Listable[[2]string{t, family}] = true
	}
}

// CanList reports whether the type was listable for the provider family.
func (s *Summary) CanList(typ, family string) bool {
	return s.Listable[[2]string{typ, family}] || s.Listable[[2]string{typ, ""}]
}

// FailedSource is a root, -scan or plugin that failed as a whole.
type FailedSource struct {
	Source string `json:"source"`
	Error  string `json:"error"`
	// Category groups the failure by cause, as failed_queries do (denied,
	// not_found, crashed, ...); omitted when the cause is not known.
	Category string `json:"category,omitempty"`
}

// FailSource records a root, scan or plugin that failed as a whole; the
// warning makes coverage incomplete.
func (s *Summary) FailSource(source string, err error) {
	s.FailSourceAs(source, "", err)
}

// FailSourceAs is FailSource with the cause of the failure.
func (s *Summary) FailSourceAs(source, category string, err error) {
	// The whole message: which block or data source failed is often on a
	// line of its own. Bounded, since terraform can say a lot.
	var lines []string
	for _, l := range strings.Split(err.Error(), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	msg := strings.Join(lines, "; ")
	if len(msg) > 2000 {
		msg = strings.ToValidUTF8(msg[:2000], "") + "..."
	}
	s.FailedSources = append(s.FailedSources, FailedSource{Source: source, Error: msg, Category: category})
	// Its results are dropped: listings it recorded before failing are no
	// evidence that a baseline finding is gone.
	for i := range s.Listings {
		if s.Listings[i].Source == source {
			s.Listings[i].Complete = false
		}
	}
	s.Warnings = append(s.Warnings, source+" failed: "+msg)
}
