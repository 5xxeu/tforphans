package report

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"regexp"
	"strings"

	"github.com/5xxeu/tforphans/internal/model"
	"github.com/5xxeu/tforphans/internal/state"
)

// Snapshot is a previous JSON report, used without running discovery.
type Snapshot struct {
	Orphans   []model.Resource
	Uncertain []Uncertain
	Summary   Summary
}

func ReadSnapshot(ctx context.Context, path string, maxSize int64) (*Snapshot, error) {
	if path == "-" {
		return nil, errors.New("report must be a file path, not -")
	}
	data, err := state.ReadFile(ctx, path, maxSize)
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return nil, err
	}
	var tooLarge *state.TooLargeError
	if errors.As(err, &tooLarge) {
		return nil, fmt.Errorf("%s: report is larger than %d bytes", path, tooLarge.Max)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var doc *struct {
		SchemaVersion int             `json:"schema_version"`
		Orphans       json.RawMessage `json:"orphans"`
		Uncertain     []Uncertain     `json:"uncertain"`
		Summary       Summary         `json:"summary"`
	}
	if err := model.DecodeJSON(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: expected one JSON object: %w", path, err)
	}
	if doc == nil {
		return nil, fmt.Errorf("%s: expected one JSON object", path)
	}
	if doc.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("%s: unsupported schema_version %d (want %d)", path, doc.SchemaVersion, SchemaVersion)
	}
	if b := bytes.TrimSpace(doc.Orphans); len(b) == 0 || b[0] != '[' {
		return nil, fmt.Errorf("%s: orphans must be an array", path)
	}
	out := &Snapshot{Summary: doc.Summary, Uncertain: doc.Uncertain}
	if err := model.DecodeJSON(doc.Orphans, &out.Orphans); err != nil {
		return nil, fmt.Errorf("%s: orphans: %w", path, err)
	}
	return out, nil
}

// Finding retains the baseline fields needed to identify and show an object.
type Finding struct {
	model.ReasonDetails
	Type           string         `json:"type"`
	Identity       map[string]any `json:"identity"`
	Scope          string         `json:"scope,omitempty"`
	Target         string         `json:"target,omitempty"`
	ProviderSource string         `json:"provider_source"`
	DisplayName    string         `json:"display_name"`
	ImportID       string         `json:"import_id"`
	Source         string         `json:"source"`
	ListAddress    string         `json:"list_address"`
	Reason         string         `json:"reason,omitempty"`
	// Transition says what became of a missing finding, when this run
	// knows: became_managed (StateAddress), ignored (Rule), uncertain, or
	// no_longer_found (its listing ran again without it).
	Transition   string `json:"transition,omitempty"`
	StateAddress string `json:"state_address,omitempty"`
	Rule         string `json:"rule,omitempty"`
}

func finding(r model.Resource, reason string) Finding {
	return Finding{Type: r.Type, Identity: r.Identity, Scope: r.ScopeName, Target: r.Target, ProviderSource: r.ProviderSource, DisplayName: r.DisplayName,
		ImportID: r.ImportID, Source: r.Source, ListAddress: r.ListAddress, Reason: reason}
}

// Seen is a live object of the current run that is no orphan: managed,
// ignored or uncertain.
type Seen struct {
	ReasonDetails model.ReasonDetails
	Resource      model.Resource
	Status        string
	StateAddress  string
	Rule          string
}

// Transitions for missing findings.
const (
	BecameManaged = "became_managed"
	BecameIgnored = "ignored"
	BecameUnsure  = "uncertain"
	NoLongerFound = "no_longer_found"
)

// seenKey ties a seen object to the listing that returned it.
type seenKey struct {
	findingKey
	source, address string
}

// seenIndex holds the seen objects per listing and key, reduced to the
// first object of each status per provider family: the answer of seenAs
// depends on nothing else, and a crafted report with many equal or
// differing entries then costs one pass, not one per finding.
type seenIndex struct {
	groups map[seenKey]map[string]map[string]seenEntry // family, status
	n      int
	// all is the answer for a finding without provider, per key.
	all map[seenKey]seenEntry
	ok  map[seenKey]bool
}

type seenEntry struct {
	Seen
	order int
}

func newSeenIndex(seen []Seen) *seenIndex {
	ix := &seenIndex{groups: map[seenKey]map[string]map[string]seenEntry{}, all: map[seenKey]seenEntry{}, ok: map[seenKey]bool{}}
	for _, s := range seen {
		k, ok := keyFinding(s.Resource)
		if !ok {
			continue
		}
		sk := seenKey{k, s.Resource.Source, s.Resource.ListAddress}
		family := ""
		if s.Resource.ProviderSource != "" {
			family = model.ProviderFamily(s.Resource.ProviderSource)
		}
		if ix.groups[sk] == nil {
			ix.groups[sk] = map[string]map[string]seenEntry{}
		}
		if ix.groups[sk][family] == nil {
			ix.groups[sk][family] = map[string]seenEntry{}
		}
		if _, dup := ix.groups[sk][family][s.Status]; !dup {
			ix.groups[sk][family][s.Status] = seenEntry{s, ix.n}
		}
		ix.n++
	}
	return ix
}

var seenRank = map[string]int{BecameUnsure: 0, "managed": 1, BecameIgnored: 2}

// find returns the least certain object of the key with a provider
// compatible with the given one (SameProvider: "" fits every provider).
func (ix *seenIndex) find(sk seenKey, provider string) (Seen, bool) {
	var best seenEntry
	found := false
	consider := func(statuses map[string]seenEntry) {
		for _, e := range statuses {
			if !found || seenRank[e.Status] < seenRank[best.Status] || seenRank[e.Status] == seenRank[best.Status] && e.order < best.order {
				best, found = e, true
			}
		}
	}
	g := ix.groups[sk]
	if provider == "" {
		if ix.ok[sk] {
			e, f := ix.all[sk]
			return e.Seen, f
		}
		for _, statuses := range g {
			consider(statuses)
		}
		ix.ok[sk] = true
		if found {
			ix.all[sk] = best
		}
		return best.Seen, found
	}
	consider(g[model.ProviderFamily(provider)])
	consider(g[""])
	return best.Seen, found
}

// seenAs finds r among the objects seen this run. Only the listing that
// found r, run again unchanged (same source, address, fingerprint and a
// scope that confirms where it looked, see scopeConfirmed), can say what
// became of it: equal keys from another root, plugin or
// changed block may be another object (another Vault, another project),
// as for resolution. Plugins never qualify. Several matches with a
// compatible provider give the least certain status: uncertain, then
// managed, then ignored.
func seenAs(r model.Resource, seen *seenIndex, old, current map[[2]string]Listing) (Seen, bool) {
	k, ok := keyFinding(r)
	if !ok || r.ListAddress == "" || pluginSource.MatchString(r.Source) {
		return Seen{}, false
	}
	listing := [2]string{r.Source, r.ListAddress}
	before, ok1 := old[listing]
	now, ok2 := current[listing]
	if !ok1 || !ok2 || before.Fingerprint == "" || before.Fingerprint != now.Fingerprint || !scopeConfirmed(before.Scope) || !scopeConfirmed(now.Scope) || !maps.Equal(before.Scope, now.Scope) {
		return Seen{}, false
	}
	return seen.find(seenKey{k, r.Source, r.ListAddress}, r.ProviderSource)
}

type findingKey struct {
	typ, identity, scope string
}

func keyFinding(r model.Resource) (findingKey, bool) {
	var identity string
	switch {
	case len(r.Identity) > 0:
		b, err := json.Marshal(r.Identity)
		if err != nil {
			return findingKey{}, false
		}
		identity = string(b)
	case r.ImportID != "":
		b, _ := json.Marshal(r.ImportID)
		identity = string(b)
	default:
		return findingKey{}, false
	}
	// A -scan object carries its parent's ID in the identity (account_id,
	// zone_id) or is the parent; the scope name is only the label of that
	// parent, and renaming an account must not make every object new.
	scope := r.ScopeName
	if strings.HasPrefix(r.Source, "-scan ") {
		scope = ""
	}
	return findingKey{r.Type, identity, scope}, true
}

// findingProviders holds the (provider family, target) pairs seen for one
// key; repeated keys from a crafted report must not make each lookup scan a
// long list. A pair must match as a whole: provider P on server A and
// provider Q on server B do not confirm P on B. "" on either side of a pair
// is unknown (a plugin without provider_source, an older report or a source
// without target) and matches anything on that side.
type findingProviders struct {
	pairs    map[[2]string]bool
	families map[string]bool // any target
	targets  map[string]bool // any provider
}

type findingIndex map[findingKey]*findingProviders

func indexFindings(rs []model.Resource) findingIndex {
	idx := findingIndex{}
	for _, r := range rs {
		k, ok := keyFinding(r)
		if !ok {
			continue
		}
		p := idx[k]
		if p == nil {
			p = &findingProviders{pairs: map[[2]string]bool{}, families: map[string]bool{}, targets: map[string]bool{}}
			idx[k] = p
		}
		family := ""
		if r.ProviderSource != "" {
			family = model.ProviderFamily(r.ProviderSource)
		}
		p.pairs[[2]string{family, r.Target}] = true
		p.families[family] = true
		p.targets[r.Target] = true
	}
	return idx
}

// contains follows model.SameProvider: an unknown provider matches any. The
// same ID on another server is another object; a side that names no target
// (older report, source without one) cannot tell.
func (idx findingIndex) contains(r model.Resource) bool {
	k, ok := keyFinding(r)
	if !ok {
		return false
	}
	p := idx[k]
	if p == nil {
		return false
	}
	family := ""
	if r.ProviderSource != "" {
		family = model.ProviderFamily(r.ProviderSource)
	}
	switch {
	case family == "" && r.Target == "":
		return true
	case family == "":
		return p.targets[r.Target] || p.targets[""]
	case r.Target == "":
		return p.families[family] || p.families[""]
	}
	return p.pairs[[2]string{family, r.Target}] || p.pairs[[2]string{"", r.Target}] ||
		p.pairs[[2]string{family, ""}] || p.pairs[[2]string{"", ""}]
}

// targetsBySource are the targets the current run's objects came from,
// per source (plugin1, -scan proxmox).
func targetsBySource(current []model.Resource, seen []Seen) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	add := func(r model.Resource) {
		if r.Target == "" {
			return
		}
		if out[r.Source] == nil {
			out[r.Source] = map[string]bool{}
		}
		out[r.Source][r.Target] = true
	}
	for _, r := range current {
		add(r)
	}
	for _, s := range seen {
		add(s.Resource)
	}
	return out
}

type Baseline struct {
	New                int       `json:"new"`
	Known              int       `json:"known"`
	Resolved           int       `json:"resolved"`
	Unverified         int       `json:"unverified"`
	ResolvedFindings   []Finding `json:"resolved_findings"`
	UnverifiedFindings []Finding `json:"unverified_findings"`
	// EnvironmentChanged: the baseline has another -environment (or one
	// of the two has none).
	EnvironmentChanged bool `json:"environment_changed,omitempty"`
}

// environmentChanged is the reason of every missing finding when the
// baseline comes from another environment.
const environmentChanged = "environment changed"

// Compare marks current orphans and checks missing findings against listings.
// An object without an identity or import ID can never be matched or resolved.
func Compare(old, current []model.Resource, oldSummary, currentSummary Summary) ([]model.Resource, Baseline) {
	return compare(old, current, oldSummary, currentSummary, nil, nil, false)
}

// CompareRun is Compare during a run, which knows every live object: seen
// are those that are no orphans, and a missing finding among them says
// what became of it; one not among them was not found at all. filtered
// tells the types the run left out of its results (-types): a listing
// that still ran for them (a user's list block) says nothing of theirs.
func CompareRun(old, current []model.Resource, oldSummary, currentSummary Summary, seen []Seen, filtered func(typ string) bool) ([]model.Resource, Baseline) {
	return compare(old, current, oldSummary, currentSummary, seen, filtered, true)
}

func compare(old, current []model.Resource, oldSummary, currentSummary Summary, seen []Seen, filtered func(string) bool, live bool) ([]model.Resource, Baseline) {
	seenIdx := newSeenIndex(seen)
	before, now := indexFindings(old), indexFindings(current)
	marked := make([]model.Resource, len(current))
	b := Baseline{ResolvedFindings: []Finding{}, UnverifiedFindings: []Finding{}}
	// Objects of another environment can carry the same identities (the
	// same account under another label, or a copied setup): nothing there
	// makes a finding here known or a missing one resolved.
	b.EnvironmentChanged = oldSummary.Environment != currentSummary.Environment
	oldListings := indexListings(oldSummary.Listings)
	newListings := indexListings(currentSummary.Listings)
	// An identity without a location (a GCP project that is empty) says
	// nothing of where the object is: the same identity in another project
	// is another object, so it is known only when the listing that found
	// it has the scope of a listing that found it before.
	// The scopes of those listings per finding key: a set, so that a
	// crafted report with many equal findings costs one pass.
	oldScopes := map[findingKey]map[[sha256.Size]byte]bool{}
	// A listing's scope is reduced once to a fixed-size digest: the findings
	// of a listing share it, and a large scope in a crafted report costs one
	// pass, not one per finding.
	type digest struct {
		sum [sha256.Size]byte
		ok  bool
	}
	scopeDigest := func(cache map[[2]string]digest, idx map[[2]string]Listing, key [2]string) ([sha256.Size]byte, bool) {
		if d, ok := cache[key]; ok {
			return d.sum, d.ok
		}
		sc := idx[key].Scope
		d := digest{}
		if scopeConfirmed(sc) {
			d = digest{sha256.Sum256([]byte(ScopeText(sc))), true}
		}
		cache[key] = d // also an unconfirmed scope: it is judged once per listing
		return d.sum, d.ok
	}
	oldDigests := map[[2]string]digest{}
	newDigests := map[[2]string]digest{}
	for _, r := range old {
		k, ok := keyFinding(r)
		if !ok || !state.UnknownLocation(r.Identity) {
			continue
		}
		if d, ok := scopeDigest(oldDigests, oldListings, [2]string{r.Source, r.ListAddress}); ok {
			if oldScopes[k] == nil {
				oldScopes[k] = map[[sha256.Size]byte]bool{}
			}
			oldScopes[k][d] = true
		}
	}
	// The scopes of the listings that found each finding now: an old
	// finding without a location stays where it was only if one of them
	// has its scope.
	newScopes := map[findingKey]map[[sha256.Size]byte]bool{}
	for _, r := range current {
		k, ok := keyFinding(r)
		if !ok || !state.UnknownLocation(r.Identity) {
			continue
		}
		if d, ok := scopeDigest(newDigests, newListings, [2]string{r.Source, r.ListAddress}); ok {
			if newScopes[k] == nil {
				newScopes[k] = map[[sha256.Size]byte]bool{}
			}
			newScopes[k][d] = true
		}
	}
	oldScopeStays := func(r model.Resource) bool {
		k, _ := keyFinding(r)
		d, ok := scopeDigest(oldDigests, oldListings, [2]string{r.Source, r.ListAddress})
		return ok && newScopes[k][d]
	}
	sameLocation := func(r model.Resource) bool {
		if !state.UnknownLocation(r.Identity) {
			return true
		}
		k, _ := keyFinding(r)
		d, ok := scopeDigest(newDigests, newListings, [2]string{r.Source, r.ListAddress})
		return ok && oldScopes[k][d]
	}
	for i, r := range current {
		r.Baseline = "new"
		if !b.EnvironmentChanged && before.contains(r) && sameLocation(r) {
			r.Baseline = "known"
			b.Known++
		} else {
			b.New++
		}
		marked[i] = r
	}
	targets := targetsBySource(current, seen)
	for _, r := range old {
		if b.EnvironmentChanged {
			b.UnverifiedFindings = append(b.UnverifiedFindings, unverifiedFinding(r, environmentChanged, "environment_changed"))
			continue
		}
		if _, ok := keyFinding(r); !ok {
			b.UnverifiedFindings = append(b.UnverifiedFindings, unverifiedFinding(r, "identity and import_id missing", "no_identity"))
			continue
		}
		if now.contains(r) {
			// The same identity without a location, found in another
			// scope: that is another object, and the old one was not
			// looked at again.
			if state.UnknownLocation(r.Identity) && !oldScopeStays(r) {
				b.UnverifiedFindings = append(b.UnverifiedFindings, unverifiedFinding(r, "the identity has no location and is now found in another scope", "scope_changed"))
			}
			continue
		}
		// This source now reads another server: the object may well exist
		// on the old one, which this run did not look at.
		if t := targets[r.Source]; r.Target != "" && len(t) > 0 && !t[r.Target] {
			b.UnverifiedFindings = append(b.UnverifiedFindings, unverifiedFinding(r, "the source now reads another target ("+r.Target+" before)", "target_changed"))
			continue
		}
		if filtered != nil && filtered(r.Type) {
			b.UnverifiedFindings = append(b.UnverifiedFindings, unverifiedFinding(r, "its type is left out by -types or -exclude-types", "type_filtered"))
			continue
		}
		// Seen this run as something else: that is the answer, whatever
		// the listings say.
		if s, ok := seenAs(r, seenIdx, oldListings, newListings); ok {
			f := finding(r, "")
			switch s.Status {
			case "managed":
				f.Transition, f.StateAddress = BecameManaged, s.StateAddress
				b.ResolvedFindings = append(b.ResolvedFindings, f)
			case BecameIgnored:
				f.Transition, f.Rule = BecameIgnored, s.Rule
				b.ResolvedFindings = append(b.ResolvedFindings, f)
			default:
				f.Transition, f.StateAddress, f.Reason = BecameUnsure, s.StateAddress, "now uncertain"
				f.ReasonDetails = s.ReasonDetails
				if f.ReasonCode == "" {
					f.ReasonDetails = model.Reason("scope_unverified")
				}
				b.UnverifiedFindings = append(b.UnverifiedFindings, f)
			}
			continue
		}
		reason, code := missingReason(r, oldListings, newListings)
		if reason == "" {
			f := finding(r, "")
			if live {
				f.Transition = NoLongerFound
			}
			b.ResolvedFindings = append(b.ResolvedFindings, f)
		} else {
			b.UnverifiedFindings = append(b.UnverifiedFindings, unverifiedFinding(r, reason, code))
		}
	}
	b.Resolved, b.Unverified = len(b.ResolvedFindings), len(b.UnverifiedFindings)
	return marked, b
}

var pluginSource = regexp.MustCompile(`^plugin[0-9]+$`)

// Listing addresses include instance keys, so another instance cannot supply
// evidence for the listing that found an object.
func indexListings(listings []Listing) map[[2]string]Listing {
	out := map[[2]string]Listing{}
	for _, l := range listings {
		out[[2]string{l.Source, l.Address}] = l
	}
	return out
}

func missingReason(r model.Resource, old, current map[[2]string]Listing) (string, string) {
	if pluginSource.MatchString(r.Source) {
		return "plugin results cannot be verified", "plugin_unverifiable"
	}
	key := [2]string{r.Source, r.ListAddress}
	before, ok := old[key]
	if r.ListAddress == "" || !ok || before.Fingerprint == "" {
		return "no listing evidence", "listing_evidence_missing"
	}
	now, ok := current[key]
	if !ok {
		return "not listed this run", "listing_not_run"
	}
	if !model.SameProvider(before.Provider, now.Provider) {
		return "listed by another provider", "provider_changed"
	}
	if !now.Complete {
		return "listing incomplete", "listing_incomplete"
	}
	if now.Fingerprint != before.Fingerprint {
		return "listing configuration changed", "configuration_changed"
	}
	if !scopeConfirmed(before.Scope) || !scopeConfirmed(now.Scope) {
		return "listing scope not confirmed", "scope_unverified"
	}
	if !maps.Equal(before.Scope, now.Scope) {
		return "listing scope changed", "scope_changed"
	}
	return "", ""
}

func unverifiedFinding(r model.Resource, reason, code string) Finding {
	f := finding(r, reason)
	f.ReasonDetails = model.Reason(code)
	return f
}

// scopeConfirmed reports whether a listing's scope says where it looked. A
// scope whose values are all empty (the identity data source answered
// project "", region "", zone "") confirms nothing, and neither does one
// with an empty project: two such listings may look at different projects.
func scopeConfirmed(sc map[string]string) bool {
	if len(sc) == 0 {
		return false
	}
	if p, ok := sc["project"]; ok && p == "" {
		return false
	}
	for _, v := range sc {
		if v != "" {
			return true
		}
	}
	return false
}
