package report

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/5xxeu/tforphans/internal/model"
)

func TestDiff(t *testing.T) {
	r := func(id, scope string) model.Resource {
		return model.Resource{Type: "thing", Identity: map[string]any{"id": id}, ScopeName: scope, Source: "infra", ListAddress: "list.thing." + scope}
	}
	old := Snapshot{
		Orphans: []model.Resource{r("known", "a"), r("resolved", "a"), r("unverified", "b")},
		Summary: Summary{Live: 4, Managed: 1, Uncertain: 2, Ignored: 3, Orphans: 3, States: 1, Queried: 2, Complete: true,
			Listings: []Listing{{Source: "infra", Address: "list.thing.a", Type: "thing", Complete: true, Fingerprint: "a", Scope: map[string]string{"account": "a"}}, {Source: "infra", Address: "list.thing.b", Type: "thing", Complete: true, Fingerprint: "b", Scope: map[string]string{"account": "a"}}},
			Coverage: []Coverage{{Type: "thing", Scope: "a", Status: Complete}, {Type: "thing", Scope: "b", Status: Complete}, {Type: "removed", Status: Skipped}}},
	}
	current := Snapshot{
		Orphans: []model.Resource{r("known", "a"), r("added", "a")},
		Summary: Summary{Live: 5, Managed: 1, Uncertain: 0, Ignored: 4, Orphans: 2, States: 2, Queried: 3,
			Listings: []Listing{{Source: "infra", Address: "list.thing.a", Type: "thing", Complete: true, Fingerprint: "a", Scope: map[string]string{"account": "a"}}, {Source: "infra", Address: "list.thing.b", Type: "thing", Fingerprint: "b", Scope: map[string]string{"account": "a"}}},
			Coverage: []Coverage{{Type: "thing", Scope: "a", Status: Complete}, {Type: "thing", Scope: "b", Status: Incomplete}, {Type: "introduced", Status: Complete}}},
	}
	d := CompareSnapshots(old, current)
	if len(d.Added) != 1 || d.Added[0].IdentityString() != "id=added" || len(d.Resolved) != 1 || d.Resolved[0].Identity["id"] != "resolved" ||
		len(d.Unverified) != 1 || d.Unverified[0].Reason != "listing incomplete" || d.Complete != (CompleteChange{true, false}) {
		t.Fatalf("findings: %+v", d)
	}
	wantCounts := map[string]CounterChange{
		"live": {4, 5}, "managed": {1, 1}, "uncertain": {2, 0}, "ignored": {3, 4}, "orphans": {3, 2}, "states": {1, 2}, "queried_types": {2, 3},
	}
	if !reflect.DeepEqual(d.Counters, wantCounts) {
		t.Fatalf("counters: %+v", d.Counters)
	}
	wantCoverage := []CoverageChange{{"introduced", "", "absent", Complete}, {"removed", "", Skipped, "absent"}, {"thing", "b", Complete, Incomplete}}
	if !reflect.DeepEqual(d.CoverageChanges, wantCoverage) {
		t.Fatalf("coverage: %+v", d.CoverageChanges)
	}
	var text, js bytes.Buffer
	if err := d.Text(&text, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"added (1):", "thing id=added (a)", "resolved (1):", "not verified (1):", "listing incomplete", "live: 4 to 5", "complete: true to false"} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("text missing %q: %s", want, text.String())
		}
	}
	if strings.Contains(text.String(), "managed: 1 to 1") {
		t.Fatal("text includes unchanged counter")
	}
	if err := d.JSON(&js); err != nil {
		t.Fatal(err)
	}
	var decoded Diff
	if err := model.DecodeJSON(js.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Counters) != 7 || !reflect.DeepEqual(decoded.CoverageChanges, wantCoverage) {
		t.Fatalf("JSON: %s", js.String())
	}
}

func TestDiffTextLimits(t *testing.T) {
	var old, current Snapshot
	for i := range 10 {
		typ := fmt.Sprintf("thing_%02d", i)
		l := Listing{Source: "infra", Address: "list." + typ + ".all", Type: typ, Complete: true, Fingerprint: typ, Scope: map[string]string{"account": "a"}}
		old.Summary.AddListing(l)
		current.Summary.AddListing(l)
		old.Orphans = append(old.Orphans, model.Resource{Type: typ, Identity: map[string]any{"id": "old"}, Source: l.Source, ListAddress: l.Address})
		current.Orphans = append(current.Orphans, model.Resource{Type: typ, Identity: map[string]any{"id": "new"}})
		current.Summary.Coverage = append(current.Summary.Coverage, Coverage{Type: typ, Status: Complete})
	}
	d := CompareSnapshots(old, current)
	if len(d.Added) != 10 || len(d.Resolved) != 10 || len(d.Unverified) != 0 {
		t.Fatalf("findings: %+v", d)
	}
	for _, verbose := range []bool{false, true} {
		var buf bytes.Buffer
		if err := d.Text(&buf, verbose); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(buf.String(), "thing_09") != verbose || strings.Contains(buf.String(), "and 2 more") == verbose {
			t.Fatalf("verbose=%t: %s", verbose, buf.String())
		}
	}
}

// TestDiffUncertainAndFilteredTypes: a finding that moved to `uncertain`,
// or whose type -types left out, is not resolved by diff.
func TestDiffUncertainAndFilteredTypes(t *testing.T) {
	r := func(id string) model.Resource {
		return model.Resource{Type: "thing", Identity: map[string]any{"id": id}, Source: "infra", ListAddress: "list.thing.a"}
	}
	listing := func(filtered bool) []Listing {
		return []Listing{{Source: "infra", Address: "list.thing.a", Type: "thing", Complete: true, Fingerprint: "a", Scope: map[string]string{"account": "a"}, TypeFiltered: filtered}}
	}
	old := Snapshot{Orphans: []model.Resource{r("moved"), r("gone")}, Summary: Summary{Listings: listing(false)}}
	current := Snapshot{
		Uncertain: []Uncertain{{Resource: r("moved"), StateAddress: "thing.x"}},
		Summary:   Summary{Listings: listing(false)},
	}
	d := CompareSnapshots(old, current)
	if len(d.Resolved) != 1 || d.Resolved[0].Identity["id"] != "gone" {
		t.Errorf("resolved: %+v", d.Resolved)
	}
	if len(d.Unverified) != 1 || d.Unverified[0].Identity["id"] != "moved" || d.Unverified[0].Reason != "now uncertain" || d.Unverified[0].Transition != "" {
		t.Errorf("unverified: %+v", d.Unverified)
	}
	// -exclude-types: the listing ran, the objects were dropped.
	current = Snapshot{Summary: Summary{Listings: listing(true)}}
	d = CompareSnapshots(old, current)
	if len(d.Resolved) != 0 || len(d.Unverified) != 2 || d.Unverified[0].ReasonCode != "type_filtered" {
		t.Errorf("filtered type: resolved %+v unverified %+v", d.Resolved, d.Unverified)
	}
}

// A report that repeats one uncertain object must not make diff quadratic.
func TestDiffRepeatedUncertainIsCheap(t *testing.T) {
	r := model.Resource{Type: "thing", Identity: map[string]any{"id": "x"}, Source: "infra", ListAddress: "list.thing.a"}
	l := []Listing{{Source: "infra", Address: "list.thing.a", Type: "thing", Complete: true, Fingerprint: "a", Scope: map[string]string{"account": "a"}}}
	const n = 100000
	old := Snapshot{Orphans: make([]model.Resource, n), Summary: Summary{Listings: l}}
	current := Snapshot{Uncertain: make([]Uncertain, n), Summary: Summary{Listings: l}}
	for i := range n {
		old.Orphans[i] = r
		current.Uncertain[i] = Uncertain{Resource: r, StateAddress: fmt.Sprintf("thing.x[%d]", i)}
	}
	start := time.Now()
	d := CompareSnapshots(old, current)
	if took := time.Since(start); took > 60*time.Second {
		t.Errorf("took %s", took)
	}
	if len(d.Resolved) != 0 || len(d.Unverified) != n {
		t.Errorf("resolved %d unverified %d", len(d.Resolved), len(d.Unverified))
	}
}

// Many uncertain entries that differ only in provider must not make diff
// quadratic either, and the provider rule stays: "" fits every provider,
// another family does not.
func TestDiffUncertainProviders(t *testing.T) {
	mk := func(provider string) model.Resource {
		return model.Resource{Type: "thing", Identity: map[string]any{"id": "x"}, Source: "infra", ListAddress: "list.thing.a", ProviderSource: provider}
	}
	l := []Listing{{Source: "infra", Address: "list.thing.a", Type: "thing", Complete: true, Fingerprint: "a", Scope: map[string]string{"account": "a"}}}
	const n = 100000
	old := Snapshot{Orphans: make([]model.Resource, n), Summary: Summary{Listings: l}}
	current := Snapshot{Uncertain: make([]Uncertain, n), Summary: Summary{Listings: l}}
	for i := range n {
		old.Orphans[i] = mk(fmt.Sprintf("registry.terraform.io/acme/p%d", i))
		current.Uncertain[i] = Uncertain{Resource: mk(fmt.Sprintf("registry.terraform.io/acme/p%d", i)), StateAddress: "thing.x"}
	}
	start := time.Now()
	d := CompareSnapshots(old, current)
	if took := time.Since(start); took > 60*time.Second {
		t.Errorf("took %s", took)
	}
	if len(d.Resolved) != 0 || len(d.Unverified) != n {
		t.Errorf("resolved %d unverified %d", len(d.Resolved), len(d.Unverified))
	}
	// Another provider family does not vouch for the finding.
	d = CompareSnapshots(Snapshot{Orphans: []model.Resource{mk("acme/a")}, Summary: Summary{Listings: l}},
		Snapshot{Uncertain: []Uncertain{{Resource: mk("acme/b")}}, Summary: Summary{Listings: l}})
	if len(d.Resolved) != 1 {
		t.Errorf("another provider: %+v", d)
	}
	d = CompareSnapshots(Snapshot{Orphans: []model.Resource{mk("acme/a")}, Summary: Summary{Listings: l}},
		Snapshot{Uncertain: []Uncertain{{Resource: mk("")}}, Summary: Summary{Listings: l}})
	if len(d.Unverified) != 1 {
		t.Errorf("unknown provider fits every one: %+v", d)
	}
}

func TestDiffJSONHasSchemaVersion(t *testing.T) {
	var buf bytes.Buffer
	if err := (Diff{}).JSON(&buf); err != nil {
		t.Fatal(err)
	}
	var got struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil || got.SchemaVersion != SchemaVersion {
		t.Errorf("%v %+v\n%s", err, got, &buf)
	}
}
