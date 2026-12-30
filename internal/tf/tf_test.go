package tf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/5xxeu/tforphans/internal/glob"
	"github.com/5xxeu/tforphans/internal/model"
	"github.com/5xxeu/tforphans/internal/proc"
	"github.com/5xxeu/tforphans/internal/state"
	"github.com/hashicorp/hcl/v2/hclparse"
)

const schemaJSON = `{"provider_schemas": {
  "registry.terraform.io/hashicorp/aws": {
    "list_resource_schemas": {
      "aws_instance": {"block": {"attributes": {"region": {"type": "string", "optional": true}}}},
      "aws_api_gateway_stage": {"block": {"attributes": {"rest_api_id": {"type": "string", "required": true}, "region": {"type": "string", "optional": true}}}},
      "aws_s3_bucket": {"block": {"attributes": {"region": {"type": "string", "optional": true}}}}
    },
    "resource_identity_schemas": {
      "aws_instance": {"attributes": {"id": {"required_for_import": true}, "region": {"optional_for_import": true}}},
      "azurerm_thing": {"attributes": {"name": {"required_for_import": true}, "subscription_id": {"required_for_import": true}}}
    },
    "resource_schemas": {
      "aws_instance": {"block": {"attributes": {"id": {}, "region": {}}}},
      "azurerm_thing": {"block": {"attributes": {"id": {}, "name": {}}}}
    }
  },
  "registry.terraform.io/acme/thing": {
    "list_resource_schemas": {"thing_x": {"block": {"block_types": {"filter": {"min_items": 1}}}}}
  },
  "registry.terraform.io/other/widget": {
    "list_resource_schemas": {"widget_y": {"block": {}}}
  }
}}`

func schemas(t *testing.T) *Schemas {
	t.Helper()
	var s Schemas
	if err := json.Unmarshal([]byte(schemaJSON), &s); err != nil {
		t.Fatal(err)
	}
	return &s
}

func TestBuildPlan(t *testing.T) {
	declared := map[string]string{"registry.terraform.io/acme/thing": "acme"}
	region, _ := ParseArg("region=eu-north-1, us-east-1")
	p := BuildPlan(schemas(t), declared, PlanOptions{
		Args:    []Arg{region},
		Exclude: glob.CompileList([]string{"aws_s3_*"}),
	})
	var queried []string
	for _, q := range p.Queries {
		queried = append(queried, q.Provider+":"+q.Type)
	}
	if got := strings.Join(queried, " "); got != "aws:aws_instance tfo-other-widget:widget_y" {
		t.Errorf("queries = %s", got)
	}
	skipped := map[string]string{}
	for _, s := range p.Skipped {
		skipped[s.Type] = s.Reason
	}
	for typ, want := range map[string]string{
		"aws_api_gateway_stage": "requires rest_api_id",
		"thing_x":               "requires filter {}",
	} {
		if !strings.Contains(skipped[typ], want) {
			t.Errorf("skip reason for %s = %q, want it to mention %q", typ, skipped[typ], want)
		}
	}
	if _, ok := skipped["aws_s3_bucket"]; ok {
		t.Error("excluded type reported as skipped")
	}

	if got := string(p.ProvidersHCL()); !strings.Contains(got, `tfo-other-widget = { source = "registry.terraform.io/other/widget" }`) {
		t.Errorf("providers HCL:\n%s", got)
	}

	hcl := string(p.HCL(500))
	for _, want := range []string{
		`list "aws_instance" "tfo_aws_aws_instance" {`,
		`provider = aws`,
		`limit    = 500`,
		`"region=us-east-1" = { region = "us-east-1" }`,
		`region = each.value.region`,
	} {
		if !strings.Contains(hcl, want) {
			t.Errorf("HCL lacks %q:\n%s", want, hcl)
		}
	}
}

// Instance keys end up in reports (listing addresses): a secret value is
// told apart by its position instead.
func TestQueryHCLSecretArgKeys(t *testing.T) {
	token, _ := ParseArg("api_token=s3cret-1,s3cret-2")
	region, _ := ParseArg("region=eu")
	zone, _ := ParseArg("zone=auto")
	static := Query{Type: "aws_instance", Provider: "aws", Args: []Arg{token, region}}
	auto := Query{Type: "google_compute_instance", Provider: "google", Source: "registry.terraform.io/hashicorp/google", Args: []Arg{zone, token}}
	for q, wants := range map[*Query][]string{
		&static: {`"api_token=#1,region=eu" = { api_token = "s3cret-1", region = "eu" }`, `"api_token=#2,region=eu" =`},
		&auto:   {`"zone=${c[0]},api_token=#${index(["s3cret-1", "s3cret-2"], c[1]) + 1}"`},
	} {
		hcl := string(q.HCL(10))
		for _, want := range wants {
			if !strings.Contains(hcl, want) {
				t.Errorf("HCL lacks %q:\n%s", want, hcl)
			}
		}
		if strings.Contains(hcl, `api_token=s3cret`) || strings.Contains(hcl, `api_token=${c`) {
			t.Errorf("secret value in a key:\n%s", hcl)
		}
	}
}

// A URL may carry credentials (user info, a token in the query): it is
// keyed by position too, and the key still reads back.
func TestQueryHCLURLArgKeys(t *testing.T) {
	endpoint, _ := ParseArg("endpoint=https://u:pw@host/x?token=t,plain")
	q := Query{Type: "aws_instance", Provider: "aws", Args: []Arg{endpoint}}
	hcl := string(q.HCL(10))
	if !strings.Contains(hcl, `"endpoint=#1" = { endpoint = "https://u:pw@host/x?token=t" }`) || !strings.Contains(hcl, `"endpoint=#2" =`) {
		t.Errorf("HCL:\n%s", hcl)
	}
	if values, ok := q.KeyArgs("endpoint=#1"); !ok || len(values) != 0 {
		t.Errorf("key args %v %v", values, ok)
	}
}

func TestBuildPlanArgSatisfiesRequired(t *testing.T) {
	a, _ := ParseArg("rest_api_id=abc")
	p := BuildPlan(schemas(t), nil, PlanOptions{Args: []Arg{a}, Include: glob.CompileList([]string{"aws_api_gateway_stage"})})
	if len(p.Queries) != 1 || len(p.Skipped) != 0 {
		t.Fatalf("queries=%v skipped=%v", p.Queries, p.Skipped)
	}
}

func TestIdentityKeys(t *testing.T) {
	k := schemas(t).IdentityKeys()
	if got := k.Required["aws_instance"]; len(got) != 1 || got[0] != "id" {
		t.Errorf("required %v", got)
	}
	// subscription_id is never an attribute, so state without identity
	// cannot be checked against it.
	if got := strings.Join(k.Required["azurerm_thing"], ","); got != "name,subscription_id" {
		t.Errorf("required %s", got)
	}
	if got := strings.Join(k.Attribute["azurerm_thing"], ","); got != "name" {
		t.Errorf("attribute %s", got)
	}
}

func noKeys(string, string) ([]string, []string) { return nil, nil }

// google and google-beta can define one type with different identities.
func TestIdentityKeysPerProvider(t *testing.T) {
	var s Schemas
	json.Unmarshal([]byte(`{"provider_schemas": {
	  "registry.terraform.io/acme/a": {"resource_identity_schemas": {"x_thing": {"attributes": {"id": {"required_for_import": true}}}},
	    "resource_schemas": {"x_thing": {"block": {"attributes": {"id": {}}}}}},
	  "registry.terraform.io/acme/b": {"resource_identity_schemas": {"x_thing": {"attributes": {"name": {"required_for_import": true}}}},
	    "resource_schemas": {"x_thing": {"block": {"attributes": {"id": {}}}}}}
	}}`), &s)
	k := s.IdentityKeys()
	if r, a := k.For("registry.terraform.io/acme/a", "x_thing"); strings.Join(r, ",") != "id" || strings.Join(a, ",") != "id" {
		t.Errorf("a: %v %v", r, a)
	}
	if r, a := k.For("registry.terraform.io/acme/b", "x_thing"); strings.Join(r, ",") != "name" || a == nil || len(a) != 0 {
		t.Errorf("b: %v %#v", r, a)
	}
	// Unknown provider: the union, so that no object is matched on fewer keys.
	if r, _ := k.For("", "x_thing"); strings.Join(r, ",") != "id,name" {
		t.Errorf("union: %v", r)
	}
}

func TestHCLString(t *testing.T) {
	if got := HCLString("a\"b${c}%{d}\\"); got != `"a\"b$${c}%%{d}\\"` {
		t.Errorf("got %s", got)
	}
}

// Captured from terraform 1.16 with a provider whose fake_broken list fails.
const stream = `{"@level":"info","@message":"Terraform 1.16.4","type":"version","terraform":"1.16.4","ui":"1.3"}
{"@level":"warn","diagnostic":{"severity":"warning","summary":"Provider development overrides are in effect"},"type":"diagnostic"}
{"list_start":{"address":"list.fake_broken.b","resource_type":"fake_broken"},"type":"list_start"}
{"list_start":{"address":"list.fake_thing.t","resource_type":"fake_thing"},"type":"list_start"}
{"list_resource_found":{"address":"list.fake_thing.t","display_name":"managed-a","identity":{"id":"managed-a","n":12345678901234567890},"identity_version":0,"resource_type":"fake_thing"},"type":"list_resource_found"}
{"list_complete":{"address":"list.fake_thing.t","resource_type":"fake_thing","total":1},"type":"list_complete"}
{"@level":"error","diagnostic":{"severity":"error","summary":"access denied","detail":"fake_broken always fails to list","address":"list.fake_broken.b"},"type":"diagnostic"}
`

func TestParseQueryStream(t *testing.T) {
	res, fatal, err := ParseQueryStream([]byte(stream), "root", func(string, string) ([]string, []string) { return []string{"id"}, nil }, func(string) int { return 100 })
	if err != nil || len(fatal) != 0 {
		t.Fatalf("err=%v fatal=%v", err, fatal)
	}
	if len(res.Found) != 1 || res.Found[0].DisplayName != "managed-a" || res.Found[0].RequiredKeys[0] != "id" {
		t.Fatalf("found = %+v", res.Found)
	}
	if got := res.Found[0].IdentityString(); got != "id=managed-a, n=12345678901234567890" {
		t.Errorf("identity = %s (large numbers must stay exact)", got)
	}
	if len(res.Failed) != 1 || res.Failed[0].Type != "fake_broken" {
		t.Errorf("failed = %+v", res.Failed)
	}
	if res.Started != 2 || res.Complete != 1 || len(res.Unfinished) != 0 {
		t.Errorf("started=%d complete=%d unfinished=%v", res.Started, res.Complete, res.Unfinished)
	}
}

// A block that started and neither finished nor failed on its own (the
// provider crashed) is unfinished; an error on the block covers its instances.
func TestParseQueryStreamUnfinished(t *testing.T) {
	in := `{"list_start":{"address":"list.fake_thing.t","resource_type":"fake_thing"},"type":"list_start"}
{"list_start":{"address":"list.fake_broken.b[\"k\"]","resource_type":"fake_broken"},"type":"list_start"}
{"list_start":{"address":"list.fake_zoned.z","resource_type":"fake_zoned"},"type":"list_start"}
` + foundRows("list.fake_zoned.z", "fake_zoned", 100) + `{"list_complete":{"address":"list.fake_zoned.z","resource_type":"fake_zoned","total":100},"type":"list_complete"}
{"diagnostic":{"severity":"error","summary":"access denied","address":"list.fake_broken.b"},"type":"diagnostic"}`
	res, fatal, err := ParseQueryStream([]byte(in), "root", noKeys, func(string) int { return 100 })
	if err != nil || len(fatal) != 0 {
		t.Fatalf("err=%v fatal=%v", err, fatal)
	}
	if strings.Join(res.Unfinished, ",") != "list.fake_thing.t" || res.explained() {
		t.Errorf("unfinished = %v", res.Unfinished)
	}
	// A limit warning alone does not explain a failed run.
	limitOnly := `{"list_start":{"address":"list.fake_zoned.z","resource_type":"fake_zoned"},"type":"list_start"}
` + foundRows("list.fake_zoned.z", "fake_zoned", 100) + `{"list_complete":{"address":"list.fake_zoned.z","resource_type":"fake_zoned","total":100},"type":"list_complete"}`
	if res, _, _ := ParseQueryStream([]byte(limitOnly), "root", noKeys, func(string) int { return 100 }); len(res.Failed) != 1 || res.explained() {
		t.Errorf("limit only: failed=%v explained=%v", res.Failed, res.explained())
	}
	// Terraform's default limit gets a hint where to raise it.
	if res, _, _ := ParseQueryStream([]byte(limitOnly), "root", noKeys, func(string) int { return 100 }); len(res.Failed) != 1 || !strings.Contains(res.Failed[0].Message, "add limit = N to it") {
		t.Errorf("default limit: %+v", res.Failed)
	}
	if res, _, _ := ParseQueryStream([]byte(strings.ReplaceAll(strings.Replace(limitOnly, foundRows("list.fake_zoned.z", "fake_zoned", 100), foundRows("list.fake_zoned.z", "fake_zoned", 50), 1), `"total":100`, `"total":50`)), "root", noKeys, func(string) int { return 50 }); len(res.Failed) != 1 || !strings.Contains(res.Failed[0].Message, "raise limit in the list block") {
		t.Errorf("own limit: %+v", res.Failed)
	}
	if res, _, _ := ParseQueryStream([]byte(stream), "root", noKeys, func(string) int { return 100 }); !res.explained() {
		t.Error("a block with its own error explains a failed run")
	}
}

// TestQueryNotStarted: after a failed run that one block explains, the
// planned blocks that never started are failures, not passed checks.
func TestQueryNotStarted(t *testing.T) {
	in := `{"list_start":{"address":"list.fake_broken.b[\"k\"]","resource_type":"fake_broken"},"type":"list_start"}
{"diagnostic":{"severity":"error","summary":"access denied","address":"list.fake_broken.b"},"type":"diagnostic"}
{"list_start":{"address":"list.fake_zoned.z","resource_type":"fake_zoned"},"type":"list_start"}
` + foundRows("list.fake_zoned.z", "fake_zoned", 1) + `{"list_complete":{"address":"list.fake_zoned.z","resource_type":"fake_zoned","total":1},"type":"list_complete"}`
	res, _, err := ParseQueryStream([]byte(in), "root", noKeys, func(string) int { return 100 })
	if err != nil || !res.explained() {
		t.Fatalf("err=%v explained=%v", err, res.explained())
	}
	res.notStarted([]string{"list.fake_broken.b", "list.fake_zoned.z", "list.fake_thing.t", "list.fake_thing.t"})
	var got []string
	for _, f := range res.Failed {
		got = append(got, f.Address+" "+f.Type+": "+f.Message)
	}
	want := []string{`list.fake_broken.b fake_broken: access denied`, "list.fake_thing.t fake_thing: did not start: terraform query failed before it"}
	if !slices.Equal(got, want) {
		t.Errorf("failed = %q", got)
	}
}

func TestParseQueryStreamConfigError(t *testing.T) {
	in := `{"diagnostic":{"severity":"error","summary":"Missing config block","address":"list.fake_zoned.z"},"type":"diagnostic"}`
	_, fatal, err := ParseQueryStream([]byte(in), "root", noKeys, func(string) int { return 100 })
	if err != nil || len(fatal) != 1 {
		t.Fatalf("an error before any list started must be fatal: err=%v fatal=%v", err, fatal)
	}
}

func TestEnviron(t *testing.T) {
	env := []string{"PATH=/bin", "TF_CLI_ARGS=-no-color", "TF_CLI_ARGS_apply=-state-out=/prod.tfstate", "TF_DATA_DIR=/x", "TF_WORKSPACE=prod", "TF_CLI_CONFIG_FILE=/rc", "TF_CLI_ARGSX=keep"}
	if got := strings.Join(Environ(env, false), " "); got != "PATH=/bin TF_DATA_DIR=/x TF_WORKSPACE=prod TF_CLI_CONFIG_FILE=/rc TF_CLI_ARGSX=keep" {
		t.Errorf("user root: %s", got)
	}
	if got := strings.Join(Environ(env, true), " "); got != "PATH=/bin TF_CLI_CONFIG_FILE=/rc TF_CLI_ARGSX=keep" {
		t.Errorf("isolated root: %s", got)
	}
}

func TestParseQueryStreamLimit(t *testing.T) {
	in := `{"list_start":{"address":"list.fake_thing.t","resource_type":"fake_thing"},"type":"list_start"}
` + foundRows("list.fake_thing.t", "fake_thing", 2) + `{"list_complete":{"address":"list.fake_thing.t","resource_type":"fake_thing","total":2},"type":"list_complete"}`
	limit := func(n int) func(string) int { return func(string) int { return n } }
	res, _, err := ParseQueryStream([]byte(in), "root", noKeys, limit(2))
	if err != nil || len(res.Failed) != 1 || !strings.Contains(res.Failed[0].Message, "its limit") || res.Failed[0].Type != "fake_thing" {
		t.Errorf("truncated list not reported: %+v %v", res, err)
	}
	if res, _, _ := ParseQueryStream([]byte(in), "root", noKeys, limit(3)); len(res.Failed) != 0 {
		t.Errorf("complete list reported: %+v", res.Failed)
	}
	if res, _, _ := ParseQueryStream([]byte(in), "root", noKeys, limit(0)); len(res.Failed) != 1 || !strings.Contains(res.Failed[0].Message, "not a constant") {
		t.Errorf("unknown limit not reported: %+v", res.Failed)
	}
}

// A provider the root configures only with aliases is listed through each
// alias, never with its empty default configuration.
func TestPlanAliasOnly(t *testing.T) {
	p := BuildPlan(schemas(t), nil, PlanOptions{Configs: map[string]SourceConfigs{"registry.terraform.io/hashicorp/aws": {Aliases: []ConfigRef{{"aws", "prod"}}}}})
	aliased := 0
	for _, q := range p.Queries {
		if q.Provider != "aws" {
			continue
		}
		if q.Alias != "prod" {
			t.Errorf("aws queried with the default configuration: %+v", q)
		}
		aliased++
	}
	if aliased == 0 || len(p.Notes) != 1 || !strings.Contains(p.Notes[0], "queried through aws.prod") {
		t.Errorf("%d aliased queries, notes %v", aliased, p.Notes)
	}
	// -no-aliases: nothing of aws is queried, the empty default neither,
	// and every type is a gap of aws.prod.
	p = BuildPlan(schemas(t), nil, PlanOptions{Configs: map[string]SourceConfigs{"registry.terraform.io/hashicorp/aws": {Aliases: []ConfigRef{{"aws", "prod"}}}}, NoAliases: true})
	for _, q := range p.Queries {
		if q.Provider == "aws" {
			t.Errorf("aws queried with -no-aliases: %+v", q)
		}
	}
	gaps := 0
	for _, sk := range p.Skipped {
		if sk.Provider == "aws.prod" && !sk.Excluded {
			gaps++
		}
	}
	if gaps == 0 || len(p.Notes) != 1 || !strings.Contains(p.Notes[0], "-no-aliases leaves them out") {
		t.Errorf("%d gaps, notes %v", gaps, p.Notes)
	}
}

// The default configuration and each alias are listed, each its own block:
// default in dev, alias in prod.
func TestPlanAliases(t *testing.T) {
	p := BuildPlan(schemas(t), nil, PlanOptions{Configs: map[string]SourceConfigs{"registry.terraform.io/hashicorp/aws": {Plain: true, Aliases: []ConfigRef{{"aws", "prod"}}}}})
	refs := map[string]int{}
	labels := map[string]bool{}
	for _, q := range p.Queries {
		if q.Provider != "aws" {
			continue
		}
		refs[q.Ref()]++
		if labels[q.Label()] {
			t.Errorf("label used twice: %s", q.Label())
		}
		labels[q.Label()] = true
		if q.Alias == "prod" && (!strings.Contains(string(q.HCL(100)), "provider = aws.prod\n") || !strings.HasPrefix(q.Label(), "tfo_aws_prod_aws_")) {
			t.Errorf("aliased block:\n%s", q.HCL(100))
		}
	}
	if refs["aws"] == 0 || refs["aws"] != refs["aws.prod"] || len(p.Notes) != 0 {
		t.Errorf("queries per configuration %v, notes %v", refs, p.Notes)
	}
	// A type skipped for both configurations keeps the kind of reason
	// first (missing argument), so that hints still recognize it.
	defaults := map[string]string{}
	for _, sk := range p.Skipped {
		if sk.Provider == "aws" {
			defaults[sk.Type] = sk.Reason
		}
	}
	checked := 0
	for _, sk := range p.Skipped {
		if sk.Provider == "aws.prod" {
			checked++
			if sk.Reason != defaults[sk.Type]+" (provider aws.prod)" {
				t.Errorf("alias skip %q, default %q", sk.Reason, defaults[sk.Type])
			}
		}
	}
	if checked == 0 || !slices.ContainsFunc(p.Skipped, func(sk Skip) bool { return strings.HasPrefix(sk.Reason, MissingArgs) && sk.Provider == "aws.prod" }) {
		t.Errorf("no missing-argument skip for aws.prod: %+v", p.Skipped)
	}
	// -no-aliases: the default only, each alias type a gap.
	p = BuildPlan(schemas(t), nil, PlanOptions{Configs: map[string]SourceConfigs{"registry.terraform.io/hashicorp/aws": {Plain: true, Aliases: []ConfigRef{{"aws", "prod"}}}}, NoAliases: true})
	for _, q := range p.Queries {
		if q.Alias != "" {
			t.Errorf("alias queried with -no-aliases: %+v", q)
		}
	}
	if !slices.ContainsFunc(p.Skipped, func(sk Skip) bool { return sk.Provider == "aws.prod" && !sk.Excluded }) {
		t.Errorf("no gap for aws.prod: %+v", p.Skipped)
	}
}

func TestPlanSameTypeTwoProviders(t *testing.T) {
	var s Schemas
	json.Unmarshal([]byte(`{"provider_schemas": {
	  "registry.terraform.io/hashicorp/google": {"list_resource_schemas": {"google_compute_network": {"block": {}}}},
	  "registry.terraform.io/hashicorp/google-beta": {"list_resource_schemas": {"google_compute_network": {"block": {}}}}
	}}`), &s)
	// Both list the same objects: one query, through google.
	p := BuildPlan(&s, nil, PlanOptions{})
	if len(p.Queries) != 1 || p.Queries[0].Provider != "google" {
		t.Fatalf("queries %+v", p.Queries)
	}
	if len(p.Skipped) != 1 || !strings.Contains(p.Skipped[0].Reason, "listed through google") {
		t.Errorf("skipped %+v", p.Skipped)
	}
	if hcl := string(p.HCL(10)); !strings.Contains(hcl, `"tfo_google_google_compute_network"`) {
		t.Errorf("HCL:\n%s", hcl)
	}
	// Configured for different projects, both are queried.
	p = BuildPlan(&s, nil, PlanOptions{ProviderConfigs: map[string]string{"google": `project = "a"`, "google-beta": `project = "b"`}})
	if len(p.Queries) != 2 {
		t.Errorf("different configurations: %+v", p.Queries)
	}
	p = BuildPlan(&s, nil, PlanOptions{ProviderConfigs: map[string]string{"google": `project = var.p`, "google-beta": `project = var.p`}})
	if len(p.Queries) != 1 {
		t.Errorf("equal configurations: %+v", p.Queries)
	}
	// Aliases: an equal pair lists once, through google; an alias of its
	// own (no known text) is never a twin of the default.
	aliases := map[string]SourceConfigs{"registry.terraform.io/hashicorp/google": {Plain: true, Aliases: []ConfigRef{{"google", "prod"}}}, "registry.terraform.io/hashicorp/google-beta": {Plain: true, Aliases: []ConfigRef{{"google-beta", "prod"}}}}
	p = BuildPlan(&s, nil, PlanOptions{Configs: aliases, ProviderConfigs: map[string]string{
		"google": `project = "a"`, "google-beta": `project = "a"`, "google.prod": `project = "b"`, "google-beta.prod": `project = "b"`}})
	var refs []string
	for _, q := range p.Queries {
		refs = append(refs, q.Ref())
	}
	if slices.Sort(refs); !slices.Equal(refs, []string{"google", "google.prod"}) {
		t.Errorf("aliased twins: %v", refs)
	}
	p = BuildPlan(&s, nil, PlanOptions{Configs: map[string]SourceConfigs{"registry.terraform.io/hashicorp/google": {Plain: true, Aliases: []ConfigRef{{"google", "prod"}}}}})
	if len(p.Queries) != 2 {
		t.Errorf("alias without known text dropped: %+v", p.Queries)
	}
	// Only google-beta takes the project argument: both are queried.
	var s3 Schemas
	json.Unmarshal([]byte(`{"provider_schemas": {
	  "registry.terraform.io/hashicorp/google": {"list_resource_schemas": {"google_compute_network": {"block": {}}}},
	  "registry.terraform.io/hashicorp/google-beta": {"list_resource_schemas": {"google_compute_network": {"block": {"attributes": {"project": {"type": "string", "optional": true}}}}}}
	}}`), &s3)
	project, _ := ParseArg("project=p2")
	if p := BuildPlan(&s3, nil, PlanOptions{Args: []Arg{project}}); len(p.Queries) != 2 {
		t.Errorf("different arguments: %+v", p.Queries)
	}
	// Two providers of different families both list the type.
	var s2 Schemas
	json.Unmarshal([]byte(`{"provider_schemas": {
	  "registry.terraform.io/acme/foo": {"list_resource_schemas": {"foo_thing": {"block": {}}}},
	  "registry.terraform.io/other/foo": {"list_resource_schemas": {"foo_thing": {"block": {}}}}
	}}`), &s2)
	if p := BuildPlan(&s2, nil, PlanOptions{}); len(p.Queries) != 2 {
		t.Errorf("different providers: %+v", p.Queries)
	}
}

func TestTemporaryNamesUnique(t *testing.T) {
	var s Schemas
	json.Unmarshal([]byte(`{"provider_schemas": {
	  "registry.terraform.io/ns1/foo": {"list_resource_schemas": {"foo_a": {"block": {}}}},
	  "registry.terraform.io/ns2/foo": {"list_resource_schemas": {"foo_a": {"block": {}}}},
	  "example.com/x/y": {"list_resource_schemas": {"y_b": {"block": {}}}}
	}}`), &s)
	declared := map[string]string{"registry.terraform.io/other/z": "tfo-ns1-foo"}
	p := BuildPlan(&s, declared, PlanOptions{})
	got := map[string]string{}
	for n, addr := range p.Declare {
		got[addr] = n
	}
	if got["registry.terraform.io/ns1/foo"] != "tfo-ns1-foo-2" || got["registry.terraform.io/ns2/foo"] != "tfo-ns2-foo" || got["example.com/x/y"] != "tfo-x-y" {
		t.Errorf("names %v", got)
	}
	if len(p.Queries) != 3 || p.Queries[0].Address() == p.Queries[1].Address() {
		t.Errorf("queries %+v", p.Queries)
	}
}

func TestImplicitNameTaken(t *testing.T) {
	var s Schemas
	json.Unmarshal([]byte(`{"provider_schemas": {
	  "registry.terraform.io/hashicorp/google": {"list_resource_schemas": {"google_compute_network": {"block": {}}}},
	  "registry.terraform.io/hashicorp/google-beta": {"list_resource_schemas": {"google_compute_network": {"block": {}}}}
	}}`), &s)
	// The root calls google-beta "google"; hashicorp/google is only used
	// by a child module.
	p := BuildPlan(&s, map[string]string{"registry.terraform.io/hashicorp/google-beta": "google"}, PlanOptions{})
	got := map[string]string{}
	for _, q := range p.Queries {
		got[q.Provider] = q.Type
	}
	if _, ok := got["google"]; !ok || len(p.Queries) != 1 {
		t.Errorf("google-beta lost its declared name: %+v", p.Queries)
	}
	// hashicorp/google lists the same objects through a temporary name
	// only; the root's own provider is queried instead.
	if len(p.Declare) != 0 {
		t.Errorf("temporary names %v", p.Declare)
	}
}

// A wrapper given with -terraform may run terraform as its child; cancelling
// has to stop both, or the run waits for the child to close stdout.
func TestRunCancelWrapper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process groups")
	}
	wrapper := filepath.Join(t.TempDir(), "terraform")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nsleep 30 | cat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, _, err := (Runner{Bin: wrapper, Dir: t.TempDir()}).run(ctx, "version"); err == nil {
		t.Error("no error after cancellation")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("returned after %v", d)
	}
}

func TestPlanOptIn(t *testing.T) {
	var s Schemas
	json.Unmarshal([]byte(`{"provider_schemas": {
	  "registry.terraform.io/hashicorp/google": {"list_resource_schemas": {"google_project": {"block": {}}, "google_compute_network": {"block": {}}}}
	}}`), &s)
	types := func(p Plan) []string {
		var out []string
		for _, q := range p.Queries {
			out = append(out, q.Type)
		}
		return out
	}
	p := BuildPlan(&s, nil, PlanOptions{})
	if got := types(p); !slices.Equal(got, []string{"google_compute_network"}) || len(p.Skipped) != 1 || !strings.Contains(p.Skipped[0].Reason, "-types") {
		t.Errorf("default: %v, skipped %+v", got, p.Skipped)
	}
	if got := types(BuildPlan(&s, nil, PlanOptions{Include: glob.CompileList([]string{"google_*"})})); !slices.Equal(got, []string{"google_compute_network"}) {
		t.Errorf("a wildcard is no opt-in: %v", got)
	}
	if got := types(BuildPlan(&s, nil, PlanOptions{Include: glob.CompileList([]string{"google_project"})})); !slices.Equal(got, []string{"google_project"}) {
		t.Errorf("named: %v", got)
	}
	// With only aliased configurations an opt-in type stays left out on
	// purpose; the others are listed through the alias.
	p = BuildPlan(&s, nil, PlanOptions{Configs: map[string]SourceConfigs{"registry.terraform.io/hashicorp/google": {Aliases: []ConfigRef{{"google", "prod"}}}}})
	if got := types(p); !slices.Equal(got, []string{"google_compute_network"}) || p.Queries[0].Ref() != "google.prod" || len(p.Skipped) != 1 || !p.Skipped[0].Excluded {
		t.Errorf("alias-only: queries %v, skipped %+v", got, p.Skipped)
	}
}

func TestScopedArg(t *testing.T) {
	a, err := ParseArg("google_compute_*:zone=z1,z2")
	if err != nil || a.Types != "google_compute_*" || a.Name != "zone" || len(a.Values) != 2 {
		t.Fatalf("%+v %v", a, err)
	}
	for _, bad := range []string{":zone=a", "zone", "x:=a"} {
		if _, err := ParseArg(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
	var s Schemas
	json.Unmarshal([]byte(`{"provider_schemas": {"registry.terraform.io/hashicorp/google": {"list_resource_schemas": {
	  "google_compute_disk": {"block": {"attributes": {"zone": {"type": "string", "optional": true}, "location": {"type": "string", "optional": true}}}},
	  "google_storage_bucket": {"block": {"attributes": {"zone": {"type": "string", "optional": true}, "location": {"type": "string", "optional": true}}}}
	}}}}`), &s)
	global, _ := ParseArg("zone=all-z")
	loc, _ := ParseArg("location=eu")
	p := BuildPlan(&s, nil, PlanOptions{Args: []Arg{global, a, loc}})
	got := map[string]string{}
	for _, q := range p.Queries {
		var parts []string
		for _, arg := range q.Args {
			parts = append(parts, arg.Name+"="+strings.Join(arg.Values, ","))
		}
		got[q.Type] = strings.Join(parts, " ")
	}
	if got["google_compute_disk"] != "zone=z1,z2 location=eu" || got["google_storage_bucket"] != "zone=all-z location=eu" {
		t.Errorf("args %v", got)
	}
	// Two scoped arguments for one type: their values are combined.
	disk, _ := ParseArg("google_compute_disk:zone=z3,z1")
	p = BuildPlan(&s, nil, PlanOptions{Args: []Arg{a, disk}})
	for _, q := range p.Queries {
		if q.Type == "google_compute_disk" && (len(q.Args) != 1 || strings.Join(q.Args[0].Values, ",") != "z1,z2,z3") {
			t.Errorf("overlapping args %+v", q.Args)
		}
	}
	if a.Values[0] != "z1" || len(a.Values) != 2 {
		t.Errorf("argument changed in place: %+v", a)
	}
}

func TestClassify(t *testing.T) {
	for _, c := range []struct{ msg, cat string }{
		{"Error: API Error: googleapi: Error 403: Cloud Run Admin API has not been used in project 123 before or it is disabled. Enable it by visiting https://console.developers.google.com/apis/api/run.googleapis.com/overview?project=123 then retry.\nDetails:\n[\n  {\n    \"@type\": \"type.googleapis.com/google.rpc.ErrorInfo\",\n    \"reason\": \"SERVICE_DISABLED\"\n  }\n]", FailAPIOff},
		{"API Error: Cannot determine zone: set in this resource, or set provider-level zone.", FailMissingArg},
		{"googleapi: Error 403: Required 'compute.disks.list' permission for 'projects/p', forbidden", FailDenied},
		{"operation error EC2: DescribeInstances, StatusCode: 403, api error UnauthorizedOperation", FailDenied},
		{"returned 100 results, its limit; there may be more", FailTruncated},
		{"googleapi: Error 404: Requested entity was not found.", FailNotFound},
		{"did not finish", FailOther},
		{"crashed: panic: inconsistent list element types", FailCrash},
		{`failed to make http request: GET "https://api.cloudflare.com/client/v4/user/tokens": 403 Forbidden`, FailDenied},
		{`failed to make http request: GET "https://api.cloudflare.com/client/v4/zones/z/filters": 410 Gone { "result": null, "success": false, "errors": [ { "code": 10020, "message": "filters.api.deprecated" } ] }`, FailRetired},
		{"unexpected resource configure type: Expected *cloudflare.Client, got: *cloudflare.Client. Please report this issue to the provider developers.", FailProvider},
		{"RFC3339 ValueRFC3339Time Error: RFC3339 string value is null", FailProvider},
		{`failed to make http request: GET "https://api.cloudflare.com/client/v4/zones/z/custom_certificates": 400 Bad Request`, FailRejected},
		// Products the account does not have: 403 with a body that says so.
		{"failed to make http request: GET \"https://api.cloudflare.com/client/v4/accounts/a/custom_csrs\": 403 Forbidden {\n \"errors\": [ { \"code\": 1404, \"message\": \"Access to CSRs has not been granted for this zone. Advanced Certificate Manager or Custom CSR with SSL for SaaS entitlement is\n required.\" } ] }", FailRejected},
		{`failed to make http request: GET "https://api.cloudflare.com/client/v4/zones/z/custom_hostnames": 403 Forbidden { "errors": [ { "code": 1404, "message": "No quota has been allocated for this zone or for this account." } ] }`, FailRejected},
		{`failed to make http request: GET "https://api.cloudflare.com/client/v4/accounts/a/magic/sites": 403 Forbidden { "errors": [ { "code": 1101, "message": "forbidden: feature not enabled" } ] }`, FailRejected},
		{`failed to make http request: GET "https://api.cloudflare.com/client/v4/accounts/a/dls/regional_services/prefix_bindings": 403 Forbidden { "errors": [ { "code": 1101, "message": "forbidden: account not entitled for regional services for BYOIP" } ] }`, FailRejected},
		{`failed to make http request: GET "https://api.cloudflare.com/client/v4/accounts/a/workers/dispatch/namespaces": 403 Forbidden { "errors": [ { "code": 10121, "message": "You do not have access to dispatch namespaces. You can purchase it within the Cloudflare dashboard" } ] }`, FailRejected},
		{`failed to make http request: GET "https://api.cloudflare.com/client/v4/accounts/a/dex/devices/dex_tests": 403 Forbidden { "errors": [ { "code": 11007, "message": "dex.api.entitlements.missing" } ] }`, FailRejected},
		// Bodies that do not name the product stay denied.
		{`failed to make http request: GET "https://api.cloudflare.com/client/v4/zones/z/addressing/regional_hostnames": 403 Forbidden { "errors": [ { "code": 1002, "message": "forbidden" } ] }`, FailDenied},
		{`failed to make http request: GET "https://api.cloudflare.com/client/v4/zones/z/spectrum/apps": 403 Forbidden { "errors": [ { "code": 10007, "message": "Forbidden." } ] }`, FailDenied},
		{"permission denied: missing permission entitlements.list", FailDenied},
	} {
		f := Failure{Message: c.msg}
		f.Classify()
		if f.Category != c.cat {
			t.Errorf("%.60q: category %q, want %q", c.msg, f.Category, c.cat)
		}
		if strings.Contains(f.Message, "\n") || strings.Contains(f.Message, "@type") || len(f.Message) > 303 {
			t.Errorf("message not shortened: %q", f.Message)
		}
	}
	if got := OneLine(strings.Repeat("ж", 200), 11); got != "жжжжж..." {
		t.Errorf("cut %q", got)
	}
}

func TestProviderConfigs(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "providers.tf"), []byte(`
provider "google" {
  project = var.project
  region  = "europe-west1"
}
provider "google-beta" {
  project =   var.project
  region  = "europe-west1"
}
provider "google" {
  alias   = "other"
  project = "x"
}
provider "aws" {}
`), 0o644)
	os.WriteFile(filepath.Join(dir, "x.tf.json"), []byte(`{"provider": {"azurerm": {"features": {}}}}`), 0o644)
	got, err := ProviderConfigs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got["google"] == "" || got["google"] != got["google-beta"] || got["aws"] != "" || got["azurerm"] == "" {
		t.Errorf("configs %q", got)
	}
	if _, ok := got["aws"]; !ok {
		t.Error("empty block missing")
	}

	// Spaces inside strings count; an override file makes a block unequal.
	dir = t.TempDir()
	os.WriteFile(filepath.Join(dir, "providers.tf"), []byte(`
provider "google" {
  project = trimspace(file("project  id.txt")) # two spaces
}
provider "google-beta" {
  project = trimspace(file("project id.txt"))
}
provider "aws" {
  region = "a"
}
provider "awsx" {
  region = "a"
}
`), 0o644)
	os.WriteFile(filepath.Join(dir, "x_override.tf"), []byte(`provider "awsx" { profile = "other" }`), 0o644)
	// Terraform skips hidden files and backups; so does the comparison.
	os.WriteFile(filepath.Join(dir, ".backup.tf"), []byte(`provider "hidden" { project = "b" }`), 0o644)
	os.WriteFile(filepath.Join(dir, "#auto.tf#"), []byte(`provider "backup" { project = "b" }`), 0o644)
	got, _ = ProviderConfigs(dir)
	if got["google"] == got["google-beta"] {
		t.Errorf("string contents ignored: %q", got)
	}
	if got["aws"] == got["awsx"] {
		t.Errorf("override ignored: %q", got)
	}
	if _, ok := got["hidden"]; ok {
		t.Errorf("hidden file read: %q", got)
	}
	if _, ok := got["backup"]; ok {
		t.Errorf("backup file read: %q", got)
	}
}

func TestLaterOverrides(t *testing.T) {
	dir := t.TempDir()
	// zzzz_override.json is not configuration (only .tf.json is).
	for _, n := range []string{"main.tf", "aa_override.tf", "zzz_override.tf", "zzzz_override.json", "zzzz_override.tf.json", "override.tf.json", "zz_tforphans_1_override.tf"} {
		os.WriteFile(filepath.Join(dir, n), nil, 0o644)
	}
	got := laterOverrides(dir, "zz_tforphans_9_version_override.tf")
	if !slices.Equal(got, []string{"zzz_override.tf", "zzzz_override.tf.json"}) {
		t.Errorf("got %v", got)
	}
}

func TestRemoveStale(t *testing.T) {
	dir := t.TempDir()
	// A process that cannot exist (beyond any pid_max) left files.
	gone := filepath.Join(dir, "zz_tforphans_99999999.tfquery.hcl")
	goneOverride := filepath.Join(dir, "zz_tforphans_99999999_override.tf")
	os.WriteFile(gone, []byte(tempMarker), 0o644)
	os.WriteFile(goneOverride, []byte(tempMarker), 0o644)
	if proc.Alive(99999999) {
		// The platform cannot tell a dead process: nothing is removed.
		if err := RemoveStale(dir); err == nil {
			t.Error("files of a process that may be running removed")
		}
		if _, err := os.Stat(gone); err != nil {
			t.Error(err)
		}
		return
	}
	if err := RemoveStale(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(gone); err == nil {
		t.Error("file of a dead run kept")
	}
	if _, err := os.Stat(goneOverride); err == nil {
		t.Error("override of a dead run kept")
	}
	// The parent process (the test runner) is alive: its files stay.
	busy := filepath.Join(dir, fmt.Sprintf("zz_tforphans_%d.tfquery.hcl", os.Getppid()))
	os.WriteFile(busy, []byte(tempMarker), 0o644)
	if err := RemoveStale(dir); err == nil {
		t.Error("files of a running process removed")
	}
	if _, err := os.Stat(busy); err != nil {
		t.Error(err)
	}
}

func TestRemoveStaleOnlyMarkedRegularFiles(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"zz_tforphans_99999999_notes.tf", "zz_tforphans_99999999.tf.json", "zz_tforphans_99999999_override.tf.bak",
		"zz_tforphans_99999999_extra_auto.tf", "zz_tforphans_x.tfquery.hcl", "zz_tforphans_-1.tfquery.hcl",
		"zz_tforphans_+1.tfquery.hcl", "zz_tforphans_0.tfquery.hcl", "zz_tforphans_99999999999999999999999.tfquery.hcl",
		fmt.Sprintf("zz_tforphans_%d_notes.tf", os.Getppid()),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(tempMarker), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Neither live nor dead names belong to us without the first-line marker.
	for i, content := range []string{"", "# user configuration\n", "\n" + tempMarker, "# tforphans temporary file"} {
		name := fmt.Sprintf("zz_tforphans_%d%s", os.Getppid(), tempSuffixes[i])
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "zz_tforphans_99999999_override.tf"), []byte("# user configuration\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "zz_tforphans_99999999_auto.tf"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "user.tf")
	if err := os.WriteFile(target, []byte(tempMarker), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, pid := range []int{99999999, os.Getppid()} {
		link := filepath.Join(dir, fmt.Sprintf("zz_tforphans_%d.tfquery.hcl", pid))
		if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := RemoveStale(dir); err != nil {
		t.Fatalf("user files reported as busy: %v", err)
	}
	after, err := os.ReadDir(dir)
	if err != nil || len(before) != len(after) {
		t.Fatalf("user files removed: %d before, %d after, %v", len(before), len(after), err)
	}
	for _, e := range before {
		if _, err := os.Lstat(filepath.Join(dir, e.Name())); err != nil {
			t.Error(err)
		}
	}
}

func TestTempFiles(t *testing.T) {
	dir := t.TempDir()
	for _, suffix := range tempSuffixes {
		path := filepath.Join(dir, tempName(suffix))
		if err := writeTemp(path, []byte(versionOverride)); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Errorf("mode of %s: %v, %v", suffix, info, err)
		}
		data, err := os.ReadFile(path)
		if err != nil || string(data) != tempMarker+versionOverride || !strings.HasPrefix(string(data), tempMarkerPrefix) {
			t.Fatalf("marker in %s: %q, %v", suffix, data, err)
		}
		if _, diags := hclparse.NewParser().ParseHCL(data, path); diags.HasErrors() {
			t.Errorf("marker is invalid HCL: %v", diags)
		}
		if pid, ok := tempPID(filepath.Base(path)); !ok || pid != os.Getpid() {
			t.Errorf("writer name rejected: %s", path)
		}
		if err := writeTemp(path, []byte("replacement")); err == nil {
			t.Error("existing file overwritten")
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != string(data) {
			t.Errorf("existing file changed: %q, %v", got, err)
		}
	}
	if err := RemoveStale(dir); err == nil {
		t.Error("own marked files not reported as busy")
	}
	for _, suffix := range tempSuffixes {
		if _, err := os.Stat(filepath.Join(dir, tempName(suffix))); err != nil {
			t.Error(err)
		}
	}
	if proc.Alive(99999999) {
		t.Skip("platform cannot identify dead processes")
	}
	dir = t.TempDir()
	for _, suffix := range tempSuffixes {
		if err := writeTemp(filepath.Join(dir, "zz_tforphans_99999999"+suffix), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveStale(dir); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("known stale suffixes left: %v, %v", entries, err)
	}
}

func TestStateOutputLimits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "terraform")
	data := `{"version":4}`
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s' '"+data+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"pull", "refresh", "terragrunt"} {
		t.Run(operation, func(t *testing.T) {
			for _, limit := range []int64{1, int64(len(data)), int64(len(data)) + 1, 0} {
				r := Runner{Bin: bin, Dir: dir, MaxStateSize: limit}
				var out []byte
				var err error
				switch operation {
				case "pull":
					out, err = r.StatePull(context.Background())
				case "refresh":
					out, err = r.RefreshedState(context.Background())
				case "terragrunt":
					out, err = TerragruntStatePull(context.Background(), bin, bin, dir, limit)
				}
				if limit == 1 {
					if out != nil || err == nil || !strings.Contains(err.Error(), "state is larger than 1 bytes; raise -max-state-size") {
						t.Errorf("oversized output: %q, %v", out, err)
					}
				} else if err != nil || string(out) != data {
					t.Errorf("limit %d: %q, %v", limit, out, err)
				}
			}
		})
	}
	if got := (Runner{}).stateSize(); got != state.DefaultMaxSize {
		t.Errorf("default size: %d", got)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 30 & child=$!; printf 'oversized'; wait $child\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if _, err := (Runner{Bin: bin, Dir: dir, MaxStateSize: 1}).StatePull(ctx); err == nil || !strings.Contains(err.Error(), "raise -max-state-size") {
		t.Errorf("limit should stop wrapper: %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("wrapper did not stop promptly: %v", time.Since(start))
	}
}

func TestStateOutputWaitDelay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "terraform")
	pidFile := filepath.Join(dir, "pid")
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			t.Error(err)
			return
		}
		var pid int
		if _, err := fmt.Sscan(string(data), &pid); err != nil {
			t.Error(err)
			return
		}
		if child, err := os.FindProcess(pid); err == nil {
			child.Kill()
		}
	})
	data := `{"version":4}`
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s' '%s'\nsleep 30 & echo $! > '%s'; exit 0\n", data, pidFile)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	start := time.Now()
	out, stderr, err := (Runner{Bin: bin, Dir: dir}).runLimited(ctx, int64(len(data)), "state", "pull")
	if !errors.Is(err, exec.ErrWaitDelay) || string(out) != data || len(stderr) != 0 {
		t.Errorf("inherited stdout: %q, %q, %v", out, stderr, err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("returned after %v", d)
	}
}

func TestRunLimitedStderrTail(t *testing.T) {
	for _, limit := range []int64{0, 16} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		r := Runner{Bin: os.Args[0], Env: []string{"TFORPHANS_TF_STDERR_HELPER=1", "GORACE=" + os.Getenv("GORACE") + " atexit_sleep_ms=0"}}
		_, stderr, err := r.runLimited(ctx, limit, "-test.run=^TestStderrTailHelperProcess$")
		cancel()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Errorf("limit %d: %v", limit, err)
		}
		if len(stderr) != 1<<20 || !strings.HasSuffix(string(stderr), "last diagnostic\n") || strings.Contains(string(stderr), "discarded diagnostic") {
			t.Errorf("limit %d: stderr tail has %d bytes", limit, len(stderr))
		}
		if err != nil && !strings.Contains(cmdError([]string{"state", "pull"}, stderr, err).Error(), "last diagnostic") {
			t.Errorf("limit %d: error lost stderr tail", limit)
		}
	}
}

func TestStderrTailHelperProcess(t *testing.T) {
	if os.Getenv("TFORPHANS_TF_STDERR_HELPER") != "1" {
		return
	}
	fmt.Fprintln(os.Stderr, "discarded diagnostic")
	fmt.Fprint(os.Stderr, strings.Repeat("x", 2<<20))
	fmt.Fprintln(os.Stderr, "last diagnostic")
	os.Exit(1)
}

func TestMajorMinor(t *testing.T) {
	for v, want := range map[string][2]int{"1.13.5": {1, 13}, "1.14.0-beta1": {1, 14}, "1.16": {1, 16}, "2.0.0": {2, 0}} {
		if ma, mi, ok := majorMinor(v); !ok || ma != want[0] || mi != want[1] {
			t.Errorf("%s: %d.%d %v", v, ma, mi, ok)
		}
	}
	for _, v := range []string{"", "1", "x.y"} {
		if _, _, ok := majorMinor(v); ok {
			t.Errorf("%q read as a version", v)
		}
	}
}

func TestCmdErrorRequiredVersion(t *testing.T) {
	err := cmdError([]string{"state", "pull"}, []byte("Error: Unsupported Terraform Core version\n\n  on main.tf line 2"), errors.New("exit status 1"))
	if !strings.Contains(err.Error(), "-ignore-required-version") {
		t.Errorf("%v", err)
	}
}

func TestAutoArg(t *testing.T) {
	if _, err := ParseArg("zone=auto,z1"); err == nil {
		t.Error("auto with other values: no error")
	}
	var s Schemas
	json.Unmarshal([]byte(`{"provider_schemas": {
	  "registry.terraform.io/hashicorp/google-beta": {"list_resource_schemas": {
	    "google_compute_instance": {"block": {"attributes": {"zone": {"type": "string", "required": true}, "location": {"type": "string", "optional": true}}}}
	  }},
	  "registry.terraform.io/hashicorp/aws": {"list_resource_schemas": {
	    "aws_instance": {"block": {"attributes": {"region": {"type": "string", "optional": true}}}}
	  }}
	}}`), &s)
	auto, _ := ParseArg("zone=auto")
	region, _ := ParseArg("region=auto")
	loc, _ := ParseArg("location=global,eu")
	z1, _ := ParseArg("google_compute_*:zone=z1")
	// A scoped zone=z1 wins over zone=auto for the type; auto for the
	// same type absorbs it.
	scopedAuto, _ := ParseArg("google_compute_*:zone=auto")
	p := BuildPlan(&s, nil, PlanOptions{Args: []Arg{auto, region, loc, z1, scopedAuto}})
	var reasons []string
	for _, sk := range p.Skipped {
		reasons = append(reasons, sk.Type+": "+sk.Reason)
	}
	if len(p.Queries) != 1 || p.Queries[0].Type != "google_compute_instance" {
		t.Fatalf("queries %+v, skipped %v", p.Queries, reasons)
	}
	if len(reasons) != 1 || !strings.Contains(reasons[0], "aws_instance: -arg region=auto works only for region and zone of google") {
		t.Errorf("skipped %v", reasons)
	}
	hcl := string(p.HCL(10))
	for _, want := range []string{
		`for_each = { for c in setproduct(flatten([for r in data.google_compute_zones.tfo_auto_google-beta : r.names]), ["global", "eu"]) : "zone=${c[0]},location=${c[1]}" => { zone = c[0], location = c[1] } }`,
		`zone = each.value.zone`,
	} {
		if !strings.Contains(hcl, want) {
			t.Errorf("HCL lacks %q:\n%s", want, hcl)
		}
	}
	data := string(p.AutoHCL())
	for _, want := range []string{
		"data \"google_compute_regions\" \"tfo_auto_google-beta\" {\n  provider = google-beta\n}",
		"for_each = toset(data.google_compute_regions.tfo_auto_google-beta.names)\n  region = each.key",
	} {
		if !strings.Contains(data, want) {
			t.Errorf("auto HCL lacks %q:\n%s", want, data)
		}
	}
	if deps, ok := p.AutoDependents(`data.google_compute_zones.tfo_auto_google-beta["europe-west1"]`); !ok || len(deps) != 1 {
		t.Errorf("zones dependents = %v, %v", deps, ok)
	}
	for _, addr := range []string{"data.google_compute_zones.mine", "data.google_compute_zones.tfo_auto_custom", "data.google_compute_regions.tfo_auto_google"} {
		if _, ok := p.AutoDependents(addr); ok {
			t.Errorf("%s taken for a data source of the plan", addr)
		}
	}
	// region=auto alone needs no zones; a zones error concerns only the
	// queries with zone=auto.
	regional := Query{Type: "google_compute_subnetwork", Provider: "google", Source: "registry.terraform.io/hashicorp/google", Args: []Arg{{Name: "region", Values: []string{Auto}}}}
	zonal := Query{Type: "google_compute_instance", Provider: "google", Source: "registry.terraform.io/hashicorp/google", Args: []Arg{{Name: "zone", Values: []string{Auto}}}}
	if got := string((Plan{Queries: []Query{regional}}).AutoHCL()); strings.Contains(got, "google_compute_zones") || !strings.Contains(got, "google_compute_regions") {
		t.Errorf("region=auto alone:\n%s", got)
	}
	both := Plan{Queries: []Query{regional, zonal}}
	if deps, _ := both.AutoDependents(`data.google_compute_zones.tfo_auto_google["r"]`); len(deps) != 1 || deps[0].Type != "google_compute_instance" {
		t.Errorf("zones dependents %v", deps)
	}
	if deps, _ := both.AutoDependents("data.google_compute_regions.tfo_auto_google"); len(deps) != 2 {
		t.Errorf("regions dependents %v", deps)
	}
	// Each provider configuration reads its own zones: the alias's data
	// sources use the alias, and their errors concern only its queries.
	prod := zonal
	prod.Alias = "prod"
	aliased := Plan{Queries: []Query{zonal, prod}}
	data = string(aliased.AutoHCL())
	for _, want := range []string{
		"data \"google_compute_regions\" \"tfo_auto_google\" {\n  provider = google\n}",
		"data \"google_compute_regions\" \"tfo_auto_google_prod\" {\n  provider = google.prod\n}",
		"data \"google_compute_zones\" \"tfo_auto_google_prod\" {\n  provider = google.prod\n",
	} {
		if !strings.Contains(data, want) {
			t.Errorf("aliased auto HCL lacks %q:\n%s", want, data)
		}
	}
	if !strings.Contains(string(prod.HCL(10)), "data.google_compute_zones.tfo_auto_google_prod") {
		t.Errorf("aliased query reads another configuration's zones:\n%s", prod.HCL(10))
	}
	if deps, _ := aliased.AutoDependents(`data.google_compute_zones.tfo_auto_google["r"]`); len(deps) != 1 || deps[0].Alias != "" {
		t.Errorf("default zones dependents %+v", deps)
	}
	if deps, _ := aliased.AutoDependents(`data.google_compute_zones.tfo_auto_google_prod["r"]`); len(deps) != 1 || deps[0].Alias != "prod" {
		t.Errorf("alias zones dependents %+v", deps)
	}
	if only := (Plan{Queries: []Query{prod}}).AutoHCL(); strings.Contains(string(only), "provider = google\n") {
		t.Errorf("alias-only plan reads zones through the default:\n%s", only)
	}
	if got := (Plan{}).AutoHCL(); got != nil {
		t.Errorf("no auto arguments: %q", got)
	}
}

func TestClassifyElsewhere(t *testing.T) {
	off := "reading the values of -arg ...=auto: Compute Engine API has not been used in project p before or it is disabled"
	f := Failure{Message: off}
	if f.Classify(); f.Category != FailAPIOff {
		t.Errorf("category %q", f.Category)
	}
	f = Failure{Message: off, Elsewhere: true}
	if f.Classify(); f.Category != FailOther {
		t.Errorf("API off in the provider's project, query in another: %q", f.Category)
	}
}

func TestParseQueryReaderLimitsAndTrim(t *testing.T) {
	found := `{"list_resource_found":{"address":"list.fake_thing.t","display_name":"%d","identity":{"id":"%d"},"resource_type":"fake_thing","resource_object":{"id":"%d","secret":"x","labels":{"a":"b"}}},"type":"list_resource_found"}` + "\n"
	var in strings.Builder
	in.WriteString("Error: some text terraform printed\n")
	for i := range 3 {
		fmt.Fprintf(&in, found, i, i, i)
	}
	// The callback sees each object as it is read and may drop attributes.
	seen := 0
	res, _, err := ParseQueryReader(strings.NewReader(in.String()), "root", noKeys, func(string) int { return 100 }, func(r *model.Resource) {
		seen++
		r.Attributes = map[string]any{"labels": r.Attributes["labels"]}
	})
	if err != nil || seen != 3 || len(res.Found) != 3 || res.Found[0].Attributes["secret"] != nil || res.Found[0].Attributes["labels"] == nil {
		t.Fatalf("err=%v seen=%d found=%+v", err, seen, res.Found)
	}
	if !strings.Contains(res.Text, "some text terraform printed") {
		t.Errorf("text: %q", res.Text)
	}
	old := maxQueryObjects
	maxQueryObjects = 2
	defer func() { maxQueryObjects = old }()
	if _, _, err := ParseQueryReader(strings.NewReader(in.String()), "root", noKeys, func(string) int { return 100 }, nil); err == nil || !strings.Contains(err.Error(), "more than 2 objects") {
		t.Errorf("object limit: %v", err)
	}
}

func TestSizeLimit(t *testing.T) {
	data := strings.Repeat("{}\n", 100) // 300 bytes
	if _, _, err := ParseQueryReader(&sizeLimit{r: strings.NewReader(data), left: 299}, "root", noKeys, func(string) int { return 100 }, nil); err == nil || !strings.Contains(err.Error(), "larger than 299 bytes") {
		t.Errorf("over the limit: %v", err)
	}
	if _, _, err := ParseQueryReader(&sizeLimit{r: strings.NewReader(data), left: 300}, "root", noKeys, func(string) int { return 100 }, nil); err != nil {
		t.Errorf("at the limit: %v", err)
	}
}

// TestQueryStartFailure: a terraform that cannot start is an error, not a
// panic over a result that was never read.
func TestQueryStartFailure(t *testing.T) {
	r := Runner{Bin: filepath.Join(t.TempDir(), "missing-terraform"), Dir: t.TempDir()}
	_, err := r.Query(context.Background(), Plan{}, func(string) int { return 100 }, noKeys, nil)
	if err == nil {
		t.Fatal("no error")
	}
}

// TestPlanTwoLocalNames: terraform resolves the provider blocks of two
// local names of one source unreliably, so none of its types is queried:
// each is a gap, and a note says why.
func TestPlanTwoLocalNames(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(`
terraform {
  required_providers {
    aws   = { source = "hashicorp/aws" }
    awseu = { source = "hashicorp/aws" }
  }
}
provider "awseu" {
  alias = "x"
}
provider "google" {
  alias = "other"
}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	declared, err := LocalNames(dir)
	if err != nil || declared["registry.terraform.io/hashicorp/aws"] != "aws" {
		t.Fatalf("local names %v %v", declared, err)
	}
	configs, err := ProviderSourceConfigs(dir)
	if err != nil || !reflect.DeepEqual(configs["registry.terraform.io/hashicorp/aws"], SourceConfigs{Aliases: []ConfigRef{{"awseu", "x"}}, LocalNames: []string{"aws", "awseu"}}) ||
		!reflect.DeepEqual(configs["registry.terraform.io/hashicorp/google"], SourceConfigs{Aliases: []ConfigRef{{"google", "other"}}, LocalNames: []string{"google"}}) {
		t.Fatalf("configs %+v %v", configs, err)
	}
	p := BuildPlan(schemas(t), declared, PlanOptions{Configs: configs})
	for _, q := range p.Queries {
		if q.Source == "registry.terraform.io/hashicorp/aws" {
			t.Errorf("aws queried: %+v", q)
		}
	}
	gaps := 0
	for _, sk := range p.Skipped {
		if !sk.Excluded && strings.Contains(sk.Reason, "several local names (aws, awseu)") {
			gaps++
		}
	}
	if gaps == 0 || !slices.ContainsFunc(p.Notes, func(n string) bool { return strings.Contains(n, "give it one local name") }) {
		t.Errorf("%d gaps, notes %v", gaps, p.Notes)
	}
}

// Each configuration of a source with several local names is a gap of its
// own, and an entry without source counts as the implicit hashicorp/<name>.
func TestPlanTwoLocalNamesConfigs(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(`
terraform {
  required_providers {
    aws   = { version = "~> 6.0" }
    awseu = { source = "hashicorp/aws" }
  }
}
provider "aws" {}
provider "awseu" {
  alias = "prod"
}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	declared, err := LocalNames(dir)
	if err != nil {
		t.Fatal(err)
	}
	configs, err := ProviderSourceConfigs(dir)
	if err != nil || !reflect.DeepEqual(configs["registry.terraform.io/hashicorp/aws"], SourceConfigs{Plain: true, Aliases: []ConfigRef{{"awseu", "prod"}}, LocalNames: []string{"aws", "awseu"}}) {
		t.Fatalf("configs %+v %v", configs, err)
	}
	p := BuildPlan(schemas(t), declared, PlanOptions{Configs: configs})
	byRef := map[string]int{}
	for _, sk := range p.Skipped {
		if !sk.Excluded && strings.Contains(sk.Reason, "several local names (aws, awseu)") {
			byRef[sk.Provider]++
		}
	}
	if n := byRef["awseu.prod"]; n == 0 || byRef["aws"] != n || byRef["awseu"] != n || len(byRef) != 3 {
		t.Fatalf("gaps by configuration %v", byRef)
	}
	for _, q := range p.Queries {
		if q.Source == "registry.terraform.io/hashicorp/aws" {
			t.Errorf("aws queried: %+v", q)
		}
	}
}

func TestOutputTooLargeErrorFixed(t *testing.T) {
	fixed := (&OutputTooLargeError{Command: "providers", Max: 10, Fixed: true}).Error()
	flag := (&OutputTooLargeError{Command: "apply", Max: 10}).Error()
	if strings.Contains(fixed, "-max-query-size") || !strings.Contains(flag, "-max-query-size") {
		t.Errorf("%q / %q", fixed, flag)
	}
}

// foundRows is n list_resource_found lines for a list instance, so that a
// synthetic stream agrees with the total of its list_complete.
func foundRows(address, typ string, n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, `{"list_resource_found":{"address":%q,"resource_type":%q,"identity":{"id":"%d"}},"type":"list_resource_found"}`+"\n", address, typ, i)
	}
	return b.String()
}
