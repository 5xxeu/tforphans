package dsource

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/5xxeu/tforphans/internal/tf"
)

func TestCrashed(t *testing.T) {
	if !crashed(nil, nil, nil) {
		t.Error("a failed run without diagnostics is a crash")
	}
	if crashed(nil, []diagErr{{block: "data.x.all", message: "403"}}, nil) {
		t.Error("an error of one data source is not a crash")
	}
	errs := []diagErr{{block: "data.x.all", message: "Plugin did not respond: The plugin encountered an error, and failed to respond to the plugin.(*GRPCProvider).ReadDataSource call."}}
	if !crashed(nil, errs, nil) {
		t.Error("a plugin crash names the blocks in flight, it is still a crash")
	}
	stderr := []byte("Stack trace from the terraform binary:\npanic: inconsistent list element types (cty.Object(...) then cty.Object(...))\n")
	if got := crashText(stderr, nil, nil); !strings.HasPrefix(got, "Stack trace") && !strings.HasPrefix(got, "panic:") {
		t.Errorf("crash text %q", got)
	}
}

// TestIsolate covers a crash in one zone of one block and a block that
// crashes as a whole; the other blocks and zones keep going.
func TestIsolate(t *testing.T) {
	zones, accounts := &Cloudflare.Scopes[1], &Cloudflare.Scopes[0]
	blocks := []block{
		{dsType: "cloudflare_zones", label: "all"},
		{dsType: "cloudflare_accounts", label: "all"},
		{dsType: "cloudflare_dns_records", label: "by_zone_id", scope: zones, parent: "data.cloudflare_zones.all"},
		{dsType: "cloudflare_rulesets", label: "by_zone_id", scope: zones, parent: "data.cloudflare_zones.all"},
		{dsType: "cloudflare_images", label: "all"},
		{dsType: "cloudflare_lists", label: "by_account_id", scope: accounts, parent: "data.cloudflare_accounts.all"},
	}
	zoneIDs := []string{"z1", "z2", "bad", "z4", "z5"}
	var state strings.Builder
	state.WriteString(`{"resources": [{"mode": "data", "type": "cloudflare_zones", "name": "all", "instances": [{"attributes": {"result": [`)
	for i, z := range zoneIDs {
		if i > 0 {
			state.WriteString(",")
		}
		fmt.Fprintf(&state, `{"id": %q}`, z)
	}
	state.WriteString(`]}}]}]}`)

	runs := 0
	probe := func(set []block) (bool, []byte, error) {
		runs++
		for _, b := range set {
			if b.parent != "" && !slices.ContainsFunc(set, func(p block) bool { return p.addr() == b.parent }) {
				t.Errorf("%s probed without its parent", b.addr())
			}
			switch b.addr() {
			case "data.cloudflare_images.all":
				return true, nil, nil
			case "data.cloudflare_dns_records.by_zone_id":
				if !slices.Contains(b.exclude, "bad") && (b.only == nil || slices.Contains(b.only, "bad")) {
					return true, nil, nil
				}
			}
		}
		return false, []byte(state.String()), nil
	}
	keep, failed, err := isolate(blocks, "crashed: panic", probe)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, b := range keep {
		kept = append(kept, b.addr()+fmt.Sprint(b.exclude)+fmt.Sprint(b.only))
	}
	want := "data.cloudflare_zones.all[][] data.cloudflare_accounts.all[][] data.cloudflare_dns_records.by_zone_id[bad][] data.cloudflare_rulesets.by_zone_id[][] data.cloudflare_lists.by_account_id[][]"
	if got := strings.Join(kept, " "); got != want {
		t.Errorf("kept\n%s\nwant\n%s", got, want)
	}
	var addrs []string
	for _, f := range failed {
		addrs = append(addrs, f.address+": "+f.message)
	}
	slices.Sort(addrs)
	if got := strings.Join(addrs, "\n"); got != "data.cloudflare_dns_records.by_zone_id[\"bad\"]: crashed: panic\ndata.cloudflare_images.all: crashed: panic" {
		t.Errorf("failed:\n%s", got)
	}
	if runs > 20 {
		t.Errorf("%d probe runs", runs)
	}
}

func TestIsolateParent(t *testing.T) {
	blocks := []block{
		{dsType: "cloudflare_zones", label: "all"},
		{dsType: "cloudflare_dns_records", label: "by_zone_id", scope: &Cloudflare.Scopes[1], parent: "data.cloudflare_zones.all"},
		{dsType: "cloudflare_images", label: "all"},
	}
	probe := func(set []block) (bool, []byte, error) {
		return slices.ContainsFunc(set, func(b block) bool { return b.dsType == "cloudflare_zones" }), nil, nil
	}
	keep, failed, err := isolate(blocks, "", probe)
	if err != nil {
		t.Fatal(err)
	}
	if len(keep) != 1 || keep[0].dsType != "cloudflare_images" || len(failed) != 2 || !strings.HasPrefix(failed[1].message, "parent data.cloudflare_zones.all crashed") {
		t.Errorf("keep %v failed %v", keep, failed)
	}
}

// TestIsolateNotReproduced: a crash that does not happen again keeps every
// block for another full read; one that always comes back on the full set
// ends, through the budget, with the suspects reported.
func TestIsolateNotReproduced(t *testing.T) {
	blocks := []block{{dsType: "cloudflare_zones", label: "all"}, {dsType: "cloudflare_images", label: "all"}}
	keep, failed, err := isolate(blocks, "", func([]block) (bool, []byte, error) { return false, nil, nil })
	if err != nil || len(keep) != 2 || len(failed) != 0 {
		t.Errorf("keep %v failed %v err %v", keep, failed, err)
	}
	n := 0
	probe := budget(func(set []block) (bool, []byte, error) { return len(set) == 2, nil, nil }, &n, 6, nil)
	for range 10 {
		keep, failed, err = isolate(blocks, "", probe)
		if err != nil {
			t.Fatal(err)
		}
		if len(failed) > 0 {
			break
		}
	}
	if len(keep) != 0 || len(failed) != 2 {
		t.Errorf("after the budget: keep %v failed %v", keep, failed)
	}
}

func TestRenderOnly(t *testing.T) {
	hcl := string(renderBlocks([]block{{dsType: "cloudflare_dns_records", label: "by_zone_id", scope: &Cloudflare.Scopes[1], parent: "data.cloudflare_zones.all", only: []string{"example.com"}, exclude: []string{"z2"}}}))
	if !strings.Contains(hcl, `o.id => o.id if (contains(["example.com"], o.id) || contains(["example.com"], try(o.name, ""))) && !contains(["z2"], o.id) }`) {
		t.Errorf("render:\n%s", hcl)
	}
}

// TestLimitScopeHidden: a scope given with no value is still read for data
// sources that also take the other scope, only to drop the objects that
// both scopes list; it reports nothing of its own.
func TestLimitScopeHidden(t *testing.T) {
	zones, accounts := &Cloudflare.Scopes[1], &Cloudflare.Scopes[0]
	blocks := []block{
		{dsType: "cloudflare_accounts", label: "all"},
		{dsType: "cloudflare_zones", label: "all"},
		{dsType: "cloudflare_rulesets", label: "by_account_id", scope: accounts, parent: "data.cloudflare_accounts.all", listings: []listing{{resourceType: "cloudflare_ruleset", scope: accounts}}},
		{dsType: "cloudflare_rulesets", label: "by_zone_id", scope: zones, parent: "data.cloudflare_zones.all", listings: []listing{{resourceType: "cloudflare_ruleset", scope: zones}}},
		{dsType: "cloudflare_images", label: "by_account_id", scope: accounts, parent: "data.cloudflare_accounts.all", listings: []listing{{resourceType: "cloudflare_image", scope: accounts}}},
	}
	got, skipped := limitScope(blocks, map[string][]string{"account_id": {}})
	var addrs []string
	for _, b := range got {
		addrs = append(addrs, fmt.Sprintf("%s hidden=%v", b.addr(), b.hidden))
	}
	want := "data.cloudflare_accounts.all hidden=false data.cloudflare_zones.all hidden=false data.cloudflare_rulesets.by_account_id hidden=true data.cloudflare_rulesets.by_zone_id hidden=false"
	if strings.Join(addrs, " ") != want {
		t.Errorf("blocks:\n%s", strings.Join(addrs, "\n"))
	}
	if len(skipped) != 1 || skipped[0].Type != "cloudflare_image" {
		t.Errorf("skipped %v", skipped)
	}

	res := func(id, arg string, hidden bool) scoped {
		r := scoped{id: id, scopeArg: arg, hidden: hidden}
		r.res.Type = "cloudflare_ruleset"
		r.res.Identity = map[string]any{"id": id, arg: "x"}
		return r
	}
	out := collapse([]scoped{res("acct", "account_id", true), res("acct", "zone_id", false), res("zoned", "zone_id", false)})
	if len(out) != 1 || out[0].Identity["id"] != "zoned" {
		t.Errorf("collapse %v", out)
	}
}

// TestIsolateBudget: a block crashing in every one of 40 zones needs more
// runs than allowed; it is reported as crashed and the scan goes on.
func TestIsolateBudget(t *testing.T) {
	zones := &Cloudflare.Scopes[1]
	blocks := []block{
		{dsType: "cloudflare_zones", label: "all"},
		{dsType: "cloudflare_dns_records", label: "by_zone_id", scope: zones, parent: "data.cloudflare_zones.all"},
		{dsType: "cloudflare_rulesets", label: "by_zone_id", scope: zones, parent: "data.cloudflare_zones.all"},
	}
	var state strings.Builder
	state.WriteString(`{"resources": [{"mode": "data", "type": "cloudflare_zones", "name": "all", "instances": [{"attributes": {"result": [`)
	for i := range 40 {
		if i > 0 {
			state.WriteString(",")
		}
		fmt.Fprintf(&state, `{"id": "z%d"}`, i)
	}
	state.WriteString(`]}}]}]}`)
	exhausted, spent := 0, 0
	probe := budget(func(set []block) (bool, []byte, error) {
		for _, b := range set {
			if b.dsType == "cloudflare_dns_records" {
				return true, nil, nil
			}
		}
		return false, []byte(state.String()), nil
	}, &spent, 10, func() { exhausted++ })
	keep, failed, err := isolate(blocks, "", probe)
	if err != nil {
		t.Fatal(err)
	}
	if exhausted != 1 {
		t.Errorf("exhausted %d times", exhausted)
	}
	var kept []string
	for _, b := range keep {
		kept = append(kept, b.addr())
	}
	if strings.Join(kept, " ") != "data.cloudflare_zones.all data.cloudflare_rulesets.by_zone_id" {
		t.Errorf("kept %v", kept)
	}
	if len(failed) != 1 || failed[0].address != "data.cloudflare_dns_records.by_zone_id" {
		t.Errorf("failed %v", failed)
	}
	f := tf.Failure{Message: failed[0].message}
	f.Classify()
	if f.Category != tf.FailCrash {
		t.Errorf("a crash without a message: category %q (%s)", f.Category, f.Message)
	}
}

// TestReportHiddenFailure: a hidden listing that failed is a gap of the
// type it lists, since account objects in zone listings can no longer be
// told apart; an error meaning "wrong scope" is still dropped.
func TestReportHiddenFailure(t *testing.T) {
	zones, accounts := &Cloudflare.Scopes[1], &Cloudflare.Scopes[0]
	all := []block{
		{dsType: "cloudflare_rulesets", label: "by_account_id", scope: accounts, parent: "data.cloudflare_accounts.all", hidden: true, listings: []listing{{resourceType: "cloudflare_ruleset", scope: accounts}}},
		{dsType: "cloudflare_rulesets", label: "by_zone_id", scope: zones, parent: "data.cloudflare_zones.all", listings: []listing{{resourceType: "cloudflare_ruleset", scope: zones}}},
	}
	listed := map[string]bool{"cloudflare_ruleset": true}
	got := reportFailures([]failure{{block: "data.cloudflare_rulesets.by_account_id", address: `data.cloudflare_rulesets.by_account_id["a1"]`, message: "403 Forbidden"}}, all, listed, Cloudflare, &Result{})
	if len(got) != 1 || got[0].Type != "cloudflare_ruleset" || !strings.HasPrefix(got[0].Message, hiddenNote) {
		t.Errorf("got %+v", got)
	}
	if got := reportFailures([]failure{{block: "data.cloudflare_rulesets.by_account_id", message: "missing required account_id parameter"}}, all, listed, Cloudflare, &Result{}); len(got) != 0 {
		t.Errorf("not applicable reported: %+v", got)
	}
}

// A failure of one zone names the zone; one of a whole block or of an
// unscoped block concerns every scope.
func TestFailureScopes(t *testing.T) {
	zones := &Scope{Arg: "zone_id", Parent: "cloudflare_zones"}
	all := []block{
		{dsType: "cloudflare_zones", label: "all"},
		{dsType: "cloudflare_dns_records", label: "z", scope: zones, parent: "data.cloudflare_zones.all"},
		// Read only to tell account objects from zone ones (account_id=).
		{dsType: "cloudflare_rulesets", label: "a", scope: &Scope{Arg: "account_id", Parent: "cloudflare_accounts"}, parent: "data.cloudflare_accounts.all", hidden: true},
	}
	names := map[string]map[string]string{"data.cloudflare_zones.all": {"z1": "example.com"}}
	failed := []tf.Failure{
		{Address: `data.cloudflare_dns_records.z["z1"]`},
		{Address: `data.cloudflare_dns_records.z["z2"]`},
		{Address: `data.cloudflare_dns_records.z`},
		{Address: `data.cloudflare_zones.all`},
		{Address: "-scan-scope zone_id=nope"},
		{Address: `data.cloudflare_rulesets.a["acc"]`},
	}
	failureScopes(failed, all, names)
	var got []string
	for _, f := range failed {
		got = append(got, f.Scope)
	}
	if want := []string{"zone example.com", "zone z2", "", "", "", ""}; !slices.Equal(got, want) {
		t.Errorf("scopes %q, want %q", got, want)
	}
}

func TestAvailableValues(t *testing.T) {
	desc := "Record type.\nAvailable values: \"A\", \"AAAA\", \"CAA\".\nMore text."
	if got := availableValues(desc); !slices.Equal(got, []string{"A", "AAAA", "CAA"}) {
		t.Errorf("values %q", got)
	}
	for _, d := range []string{"Record type.", "Available values: A, B.", `Available values: "a/b".`, `Available values: "".`} {
		if got := availableValues(d); got != nil {
			t.Errorf("%q: values %q, want none", d, got)
		}
	}
}

// TestSplitCrashed replaces crashed zones of a splittable block by a split
// block, merges later rounds into it, and leaves other failures alone.
func TestSplitCrashed(t *testing.T) {
	sc := &Scope{Arg: "zone_id", Parent: "x_zones"}
	sp := &split{attr: "type", values: []string{"A", "CAA"}}
	splits := map[string]*split{"x_records": sp}
	recs := block{dsType: "x_records", label: "by_zone_id", scope: sc, parent: "data.x_zones.all", exclude: []string{"z1"}}
	other := block{dsType: "x_rules", label: "by_zone_id", scope: sc, parent: "data.x_zones.all"}
	blocks := []block{recs, other}
	why := "crashed: panic"
	failed := []failure{
		{block: recs.addr(), address: recs.addr() + `["z2"]`, message: why},
		{block: recs.addr(), address: recs.addr() + `["z3"]`, message: why},
		{block: other.addr(), address: other.addr() + `["z2"]`, message: why},
		{block: recs.addr(), address: recs.addr() + `["z4"]`, message: "parent crashed"},
	}
	keep, rest, parts := splitCrashed(blocks, blocks, failed, why, splits)
	if len(parts) != 1 || parts[0].label != "by_zone_id_by_type" || !slices.Equal(parts[0].only, []string{"z2", "z3"}) || parts[0].exclude != nil || parts[0].split != sp {
		t.Fatalf("parts %+v", parts)
	}
	if len(keep) != 3 || len(rest) != 2 {
		t.Errorf("keep %d, rest %+v", len(keep), rest)
	}
	// A later round adds a zone to the split block.
	keep, _, parts = splitCrashed(keep, keep, []failure{{block: recs.addr(), address: recs.addr() + `["z5"]`, message: why}}, why, splits)
	if len(parts) != 1 || !slices.Equal(parts[0].only, []string{"z2", "z3", "z5"}) || len(keep) != 3 {
		t.Errorf("merged %+v, keep %d", parts, len(keep))
	}
	// A whole crash takes the block's own parents, and a later zone does
	// not narrow that.
	whole := []failure{{block: recs.addr(), address: recs.addr(), message: why}}
	keep, _, parts = splitCrashed(blocks, []block{other}, whole, why, splits)
	if len(parts) != 1 || parts[0].only != nil || !slices.Equal(parts[0].exclude, []string{"z1"}) {
		t.Fatalf("whole %+v", parts)
	}
	_, _, parts = splitCrashed(blocks, keep, []failure{{block: recs.addr(), address: recs.addr() + `["z5"]`, message: why}}, why, splits)
	if len(parts) != 1 || parts[0].only != nil {
		t.Errorf("whole then zone %+v", parts)
	}
	// A zone split first, then the rest of the block crashing as a whole:
	// the split keeps that zone and what failed in it.
	rest1 := recs
	rest1.exclude = []string{"z1", "z2"}
	first := recs
	first.label += "_by_type"
	first.split, first.only, first.exclude = sp, []string{"z2"}, []string{"z2/CAA"}
	_, _, parts = splitCrashed([]block{rest1, first}, []block{first}, whole, why, splits)
	if len(parts) != 1 || parts[0].only != nil || !slices.Equal(parts[0].exclude, []string{"z2/CAA", "z1"}) {
		t.Errorf("zone then whole %+v", parts)
	}
	rest1.only = []string{"z2", "z3"}
	_, _, parts = splitCrashed([]block{rest1, first}, []block{first}, whole, why, splits)
	if len(parts) != 1 || !slices.Equal(parts[0].only, []string{"z2", "z3"}) || !slices.Equal(parts[0].exclude, []string{"z2/CAA", "z1"}) {
		t.Errorf("zone then whole, limited %+v", parts)
	}
	// A failure of the split block itself stays.
	split := parts[0]
	_, rest, parts = splitCrashed([]block{split}, nil, []failure{{block: split.addr(), address: split.addr() + `["z2/CAA"]`, message: why}}, why, splits)
	if len(parts) != 0 || len(rest) != 1 {
		t.Errorf("split failure: parts %+v, rest %+v", parts, rest)
	}
}

func TestRenderSplit(t *testing.T) {
	b := block{dsType: "x_records", label: "by_zone_id_by_type", scope: &Scope{Arg: "zone_id"}, parent: "data.x_zones.all",
		split: &split{attr: "type", values: []string{"A", "CAA"}}, only: []string{"z2"}, exclude: []string{"z2/A"}, pairs: []string{"z2/A", "z2/CAA"}}
	got := string(renderBlocks([]block{b}))
	for _, want := range []string{
		`for p in setproduct([for o in (data.x_zones.all.result == null ? [] : data.x_zones.all.result) : o.id if (contains(["z2"], o.id) || contains(["z2"], try(o.name, ""))) && !contains(["z2/A"], o.id)], ["A", "CAA"]) : "${p[0]}/${p[1]}" => p if contains(["z2/A", "z2/CAA"], "${p[0]}/${p[1]}") && !contains(["z2/A"], "${p[0]}/${p[1]}") }`,
		"zone_id = each.value[0]", "type = each.value[1]",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	if b.scopeID("z2/CAA") != "z2" || (block{}).scopeID("z2/CAA") != "z2/CAA" {
		t.Error("scopeID")
	}
}

// TestEnvCrash covers a crash of unrelated blocks read on their own, which
// points at the environment, against a crash of one block or one parent.
func TestEnvCrash(t *testing.T) {
	zones, accounts := &Cloudflare.Scopes[1], &Cloudflare.Scopes[0]
	blocks := []block{
		{dsType: "cloudflare_zones", label: "all"},
		{dsType: "cloudflare_dns_records", label: "by_zone_id", scope: zones, parent: "data.cloudflare_zones.all"},
		{dsType: "cloudflare_rulesets", label: "by_zone_id", scope: zones, parent: "data.cloudflare_zones.all"},
		{dsType: "cloudflare_accounts", label: "all"},
		{dsType: "cloudflare_lists", label: "by_account_id", scope: accounts, parent: "data.cloudflare_accounts.all"},
		{dsType: "cloudflare_images", label: "all"},
		{dsType: "cloudflare_r2_buckets", label: "all"},
	}
	for _, c := range []struct {
		name   string
		blocks []block
		crash  func(set []block) bool
		want   bool
		runs   int
	}{
		{"every read crashes", blocks, func([]block) bool { return true }, true, 3},
		{"one parent crashes", blocks, func(set []block) bool {
			return slices.ContainsFunc(set, func(b block) bool { return b.dsType == "cloudflare_zones" })
		}, false, 2},
		{"one block crashes", blocks, func(set []block) bool {
			return slices.ContainsFunc(set, func(b block) bool { return b.dsType == "cloudflare_images" })
		}, false, 1},
		{"blocks under one parent are one", blocks[:3], func([]block) bool { return true }, false, 0},
		{"two unrelated blocks are too few", blocks[:5], func([]block) bool { return true }, false, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			runs := 0
			probe := func(set []block) (bool, []byte, error) {
				runs++
				for _, b := range set {
					if b.parent != "" && !slices.ContainsFunc(set, func(p block) bool { return p.addr() == b.parent }) {
						t.Errorf("%s probed without its parent", b.addr())
					}
				}
				if len(set) > 2 {
					t.Errorf("probed %d blocks at once", len(set))
				}
				return c.crash(set), nil, nil
			}
			got, err := envCrash(c.blocks, probe)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want || runs != c.runs {
				t.Errorf("envCrash %v in %d runs, want %v in %d", got, runs, c.want, c.runs)
			}
		})
	}
}

// A listing the provider rejects for an argument the scan cannot give is a
// skipped type, not a failed request; a zone listing of an account-level
// type is dropped when the account listing of the type exists.
func TestReportMissingParameter(t *testing.T) {
	zones, accounts := &Cloudflare.Scopes[1], &Cloudflare.Scopes[0]
	all := []block{
		{dsType: "cloudflare_account_dns_settings_internal_views", label: "by_account_id", scope: accounts, parent: "data.cloudflare_accounts.all", listings: []listing{{resourceType: "cloudflare_account_dns_settings_internal_view", scope: accounts}}},
		{dsType: "cloudflare_account_dns_settings_internal_views", label: "by_zone_id", scope: zones, parent: "data.cloudflare_zones.all", listings: []listing{{resourceType: "cloudflare_account_dns_settings_internal_view", scope: zones}}},
		{dsType: "cloudflare_ai_search_instances", label: "by_account_id", scope: accounts, parent: "data.cloudflare_accounts.all", listings: []listing{{resourceType: "cloudflare_ai_search_instance", scope: accounts}}},
	}
	res := &Result{}
	got := reportFailures([]failure{
		{block: "data.cloudflare_account_dns_settings_internal_views.by_zone_id", message: "failed to make http request: missing required account_id parameter"},
		{block: "data.cloudflare_ai_search_instances.by_account_id", message: "failed to make http request: missing required namespace parameter"},
	}, all, map[string]bool{}, Cloudflare, res)
	if len(got) != 0 {
		t.Errorf("reported as failures: %+v", got)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].Type != "cloudflare_ai_search_instance" || res.Skipped[0].Reason != "cloudflare_ai_search_instances requires namespace" {
		t.Errorf("skipped: %+v", res.Skipped)
	}
}

// Two blocks that each fail for the scope of the other do not vouch for
// each other: nothing read the type, and that is not silent.
func TestReportMissingParameterNotMutual(t *testing.T) {
	zones, accounts := &Cloudflare.Scopes[1], &Cloudflare.Scopes[0]
	all := []block{
		{dsType: "cloudflare_x", label: "by_account_id", scope: accounts, parent: "data.cloudflare_accounts.all", listings: []listing{{resourceType: "cloudflare_x_item", scope: accounts}}},
		{dsType: "cloudflare_x", label: "by_zone_id", scope: zones, parent: "data.cloudflare_zones.all", listings: []listing{{resourceType: "cloudflare_x_item", scope: zones}}},
	}
	res := &Result{}
	got := reportFailures([]failure{
		{block: "data.cloudflare_x.by_account_id", message: "missing required zone_id parameter"},
		{block: "data.cloudflare_x.by_zone_id", message: "missing required account_id parameter"},
	}, all, map[string]bool{}, Cloudflare, res)
	if len(got) == 0 && len(res.Skipped) == 0 {
		t.Error("both failures disappeared: the type is silently complete")
	}
}
