package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/5xxeu/tforphans/internal/glob"
	"github.com/5xxeu/tforphans/internal/model"
	"github.com/5xxeu/tforphans/internal/report"
	"github.com/5xxeu/tforphans/internal/state"
	"github.com/5xxeu/tforphans/internal/tf"
)

func TestParseFlags(t *testing.T) {
	o, err := parseFlags([]string{"adopt", "infra", "-o", "imports.tf", "-v"}, io.Discard)
	if err != nil || o.adopt == nil || o.adopt.out != "imports.tf" || !o.verbose || len(o.src.roots) != 1 || o.src.roots[0] != "infra" {
		t.Fatalf("adopt: %+v, %v", o, err)
	}
	o, err = parseFlags([]string{"./adopt"}, io.Discard)
	if err != nil || o.adopt != nil || o.src.roots[0] != "./adopt" {
		t.Fatalf("./adopt as root: %+v, %v", o, err)
	}
	o, err = parseFlags([]string{"-arg", "region=a,b", "-arg", "zone=z", "-arg", "region=b,c", "-arg", "google_*:zone=y"}, io.Discard)
	if err != nil || fmt.Sprint(o.src.args) != "[{ region [a b c]} { zone [z]} {google_* zone [y]}]" {
		t.Errorf("repeated -arg names: %v, %v", o.src.args, err)
	}
	for _, argv := range [][]string{
		{"-format", "import"},
		{"adopt", "-format", "json"},
		{"-o", "x.tf"},
		{"-state", "-", "-state", "-"},
	} {
		if _, err := parseFlags(argv, io.Discard); err == nil {
			t.Errorf("%v: no error", argv)
		}
	}
}

func TestMaxStateSizeFlag(t *testing.T) {
	for value, want := range map[string]int64{
		"1": 1, "1024": 1024, "1K": 1 << 10, "512M": 512 << 20, "2G": 2 << 30,
		"1k": 1 << 10, "1m": 1 << 20, "1g": 1 << 30, "9223372036854775806": 1<<63 - 2,
	} {
		o, err := parseFlags([]string{"-no-config", "-max-state-size", value}, io.Discard)
		if err != nil || o.src.maxStateSize != want {
			t.Errorf("%s: %+v, %v", value, o, err)
		}
	}
	for _, value := range []string{"0", "-1", "0G", "-2M", "", "1.5G", "2GB", "1T", "bytes", "9223372036854775807", "9223372036854775808", "8589934592G"} {
		if _, err := parseFlags([]string{"-no-config", "-max-state-size", value}, io.Discard); err == nil || !strings.Contains(err.Error(), "max-state-size") {
			t.Errorf("%q: %v", value, err)
		}
	}
	if o, err := parseFlags([]string{"-no-config"}, io.Discard); err != nil || o.src.maxStateSize != state.DefaultMaxSize {
		t.Errorf("default: %+v, %v", o, err)
	}
}

func TestMaxStateSizeCallSites(t *testing.T) {
	dir := t.TempDir()
	data := `{"version":4}`
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-no-config", "-max-state-size", "1", "-state", path, "-no-query", "-plugin", `printf '%s\n' '{"done":true}'`}, &stdout, &stderr)
	if code != exitError || !strings.Contains(stderr.String(), "state is larger than 1 bytes; raise -max-state-size") {
		t.Errorf("extra state: exit %d, %s", code, &stderr)
	}
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper")
	}
	bin := filepath.Join(dir, "terraform")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s' '"+data+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	o := &options{src: sourceOptions{terraformBin: bin, currentWS: true, maxStateSize: 1}}
	if _, n, err := pullRoot(context.Background(), o, dir); err == nil || n != 0 || !strings.Contains(err.Error(), "raise -max-state-size") {
		t.Errorf("root state: %d, %v", n, err)
	}
	o.src.maxStateSize = int64(len(data))
	if _, n, err := pullRoot(context.Background(), o, dir); err != nil || n != 1 {
		t.Errorf("root state at boundary: %d, %v", n, err)
	}
}

func TestUserListProvider(t *testing.T) {
	var s tf.Schemas
	json.Unmarshal([]byte(`{"provider_schemas": {
	  "registry.terraform.io/hashicorp/aws": {"resource_identity_schemas": {}},
	  "registry.terraform.io/hashicorp/google-beta": {"resource_identity_schemas": {}}
	}}`), &s)
	declared := map[string]string{"registry.terraform.io/hashicorp/google-beta": "google"}
	for _, c := range []struct{ arg, typ, want string }{
		{"aws.prod", "aws_instance", "registry.terraform.io/hashicorp/aws"},
		{"", "aws_instance", "registry.terraform.io/hashicorp/aws"},
		{"google", "google_compute_network", "registry.terraform.io/hashicorp/google-beta"},
		{"", "acme_thing", ""},
	} {
		if got := userListProvider(c.arg, c.typ, declared, &s); got != c.want {
			t.Errorf("%q %s: got %q, want %q", c.arg, c.typ, got, c.want)
		}
	}
}

func TestHasImport(t *testing.T) {
	imports := []tf.Import{
		{Dir: "a", To: "vault_policy.ci", Type: "vault_policy", ID: "ci"},
		{Dir: "a", To: "fake_thing.a", Type: "fake_thing", Identity: map[string]string{"id": "x", "n": "5"}},
		{Dir: "a", To: "fake_thing.l", Type: "fake_thing", Identity: map[string]string{"ids": `["x",2]`}, IdentityComposite: map[string]bool{"ids": true}},
		{Dir: "a", Type: "vault_mount", ID: "kv"},                               // into module.app
		{Dir: "a", Type: "vault_secret", Provider: tf.ProviderUnknown, ID: "s"}, // module call passes providers
		{Dir: "a", To: "fake_thing.k", Type: "fake_thing", Identity: map[string]string{"a": "1", "c": ""}},
		{Dir: "a", To: "fake_thing.i", Type: "fake_thing", Identity: map[string]string{"id": "legacy"}},
		{Dir: "a", To: "vault_policy.ops", Type: "vault_policy", Provider: "vault.other", ID: "ops"},
	}
	for _, c := range []struct {
		r      model.Resource
		target string
		want   bool
	}{
		{model.Resource{Type: "vault_policy", ImportID: "ci"}, "", true},
		{model.Resource{Type: "vault_policy", ImportID: "ci", Source: "a"}, "a", true},
		// Another root imports with its own provider configuration.
		{model.Resource{Type: "vault_policy", ImportID: "ci", Source: "b"}, "b", false},
		{model.Resource{Type: "vault_policy", ImportID: "ops"}, "", false},
		{model.Resource{Type: "vault_policy", ImportID: "ops", Provider: "vault.other"}, "", true},
		{model.Resource{Type: "vault_policy", ImportID: "ci", Provider: "vault.other"}, "", false},
		{model.Resource{Type: "vault_mount", ImportID: "ci"}, "", false},
		{model.Resource{Type: "vault_secret", ImportID: "s"}, "", false},
		// A key the block does not state is not an empty value.
		{model.Resource{Type: "fake_thing", ImportID: "z", Identity: map[string]any{"a": "1", "b": ""}}, "", false},
		// A legacy import_id next to an identity the block states too.
		{model.Resource{Type: "fake_thing", ImportID: "legacy", Identity: map[string]any{"id": "legacy"}}, "", true},
		{model.Resource{Type: "vault_mount", ImportID: "kv"}, "", true},
		{model.Resource{Type: "fake_thing", Identity: map[string]any{"id": "x", "n": json.Number("5")}}, "", true},
		{model.Resource{Type: "fake_thing", Identity: map[string]any{"id": "x"}}, "", false},
		{model.Resource{Type: "fake_thing", Identity: map[string]any{"ids": []any{"x", json.Number("2")}}}, "", true},
		// A string holding the JSON of the list is another value.
		{model.Resource{Type: "fake_thing", Identity: map[string]any{"ids": `["x",2]`}}, "", false},
	} {
		if got := hasImport(c.r, imports, c.target); got != c.want {
			t.Errorf("%+v: got %v", c.r, got)
		}
	}
}

func TestDedupe(t *testing.T) {
	id := map[string]any{"id": "42"}
	got := dedupe([]model.Resource{
		{Type: "foo_thing", Identity: id, ProviderSource: "registry.terraform.io/acme/foo", Source: "a"},
		{Type: "foo_thing", Identity: id, ProviderSource: "registry.terraform.io/acme/foo", Source: "b"},
		{Type: "foo_thing", Identity: id, ProviderSource: "registry.terraform.io/other/foo", Source: "a"},
		{Type: "foo_thing", Identity: id, Source: "plugin1"},
	})
	// The result without a provider could be either object: it stays apart
	// rather than hide one of them.
	if len(got) != 3 || got[0].Source != "a" || got[1].ProviderSource != "registry.terraform.io/other/foo" || got[2].Source != "plugin1" {
		t.Errorf("got %+v", got)
	}
}

// TestDedupeProviderPermutations: the result does not depend on which
// source answered first.
func TestDedupeProviderPermutations(t *testing.T) {
	id := map[string]any{"id": "42"}
	acme := model.Resource{Type: "foo_thing", Identity: id, ProviderSource: "registry.terraform.io/acme/foo", Source: "a"}
	other := model.Resource{Type: "foo_thing", Identity: id, ProviderSource: "registry.terraform.io/other/foo", Source: "b"}
	unknown := model.Resource{Type: "foo_thing", Identity: id, Source: "plugin1", Attributes: map[string]any{"labels": "x"}}
	families := func(rs []model.Resource) []string {
		var out []string
		for _, r := range rs {
			out = append(out, r.ProviderSource)
		}
		slices.Sort(out)
		return out
	}
	perms := [][]model.Resource{
		{acme, other, unknown}, {acme, unknown, other}, {other, acme, unknown},
		{other, unknown, acme}, {unknown, acme, other}, {unknown, other, acme},
	}
	for _, p := range perms {
		got := families(dedupe(slices.Clone(p)))
		if want := []string{"", "registry.terraform.io/acme/foo", "registry.terraform.io/other/foo"}; !slices.Equal(got, want) {
			t.Errorf("%v: %v", families(p), got)
		}
	}
	// With one known provider the unknown result is the same object, in
	// either order, and the known copy is kept with what the other knew.
	for _, p := range [][]model.Resource{{acme, unknown}, {unknown, acme}} {
		got := dedupe(slices.Clone(p))
		if len(got) != 1 || got[0].ProviderSource != acme.ProviderSource || got[0].Attributes["labels"] != "x" {
			t.Errorf("one known provider: %+v", got)
		}
	}
	// Results without a provider merge with each other.
	if got := dedupe([]model.Resource{unknown, {Type: "foo_thing", Identity: id, Source: "plugin2"}}); len(got) != 1 {
		t.Errorf("two unknown: %+v", got)
	}
}

// TestPluginKeysAllRequired runs a plugin against a state file: every
// identity key the plugin gives must be found in state, so a policy of
// another namespace stays an orphan.
func TestPluginKeysAllRequired(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "vault.tfstate")
	plugin := `printf '%s\n' '{"type":"vault_policy","identity":{"id":"policy","namespace":"team-b"}}'`
	for _, c := range []struct {
		attrs string
		want  int
	}{
		{`{"id": "policy"}`, exitOrphans},
		{`{"id": "policy", "namespace": "team-a"}`, exitOrphans},
		{`{"id": "policy", "namespace": "team-b"}`, 0},
	} {
		if err := os.WriteFile(statePath, []byte(`{"version": 4, "resources": [{"mode": "managed", "type": "vault_policy", "name": "p",
  "provider": "provider[\"registry.terraform.io/hashicorp/vault\"]", "instances": [{"attributes": `+c.attrs+`}]}]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if code := run(context.Background(), []string{"-no-query", "-state", statePath, "-plugin", plugin, "-strict"}, &stdout, &stderr); code != c.want {
			t.Errorf("state %s: exit %d, want %d\n%s%s", c.attrs, code, c.want, stdout.String(), stderr.String())
		}
	}
	// A type that cannot be written as configuration is a plugin error.
	var stdout, stderr bytes.Buffer
	bad := `printf '%s\n' '{"type":"vault policy","identity":{"id":"x"}}'`
	if code := run(context.Background(), []string{"adopt", "-no-query", "-state", statePath, "-plugin", bad}, &stdout, &stderr); code != exitError || stdout.Len() > 0 {
		t.Errorf("invalid type: exit %d\n%s%s", code, stdout.String(), stderr.String())
	}
}

func TestDedupeKeepsAttributes(t *testing.T) {
	id := map[string]any{"id": "1"}
	withAttrs := model.Resource{Type: "t", Identity: id, Attributes: map[string]any{"labels": map[string]any{"a": "b"}}, TagName: "web"}
	plain := model.Resource{Type: "t", Identity: id}
	for _, order := range [][]model.Resource{{plain, withAttrs}, {withAttrs, plain}} {
		got := dedupe(slices.Clone(order))
		if len(got) != 1 || got[0].Attributes["labels"] == nil || got[0].TagName != "web" {
			t.Errorf("got %+v", got)
		}
	}
}

// TestDedupeJoinsScope: an unverified copy keeps the object unverified,
// whatever the order of the sources.
func TestDedupeJoinsScope(t *testing.T) {
	id := map[string]any{"id": "1"}
	plain := model.Resource{Type: "t", Identity: id}
	marked := model.Resource{Type: "t", Identity: id, Scope: &model.Scope{Unverifiable: true}}
	for _, order := range [][]model.Resource{{plain, marked}, {marked, plain}} {
		got := dedupe(slices.Clone(order))
		if len(got) != 1 || got[0].Scope == nil || !got[0].Scope.Unverifiable {
			t.Errorf("got %+v", got)
		}
	}
}

// TestDedupeUnknownLocation: objects with an empty project from two roots
// may be in two projects; they are not merged, nor are their attributes.
func TestDedupeUnknownLocation(t *testing.T) {
	id := map[string]any{"name": "node", "zone": "z1", "project": ""}
	a := model.Resource{Type: "google_compute_instance", Identity: id, Source: "a", ListAddress: "list.google_compute_instance.mine"}
	b := model.Resource{Type: "google_compute_instance", Identity: id, Source: "b", ListAddress: "list.google_compute_instance.tfo_google_google_compute_instance",
		Attributes: map[string]any{"labels": map[string]any{"goog-gke-node": ""}}}
	got := dedupe([]model.Resource{a, b})
	if len(got) != 2 || got[0].Attributes != nil {
		t.Errorf("got %+v", got)
	}
}

// A root that pins a provider -scan can list gets a hint, not a scan: the
// scan would use credentials from the environment.
func TestScanHints(t *testing.T) {
	root := t.TempDir()
	lock := `provider "registry.terraform.io/cloudflare/cloudflare" {
  version = "5.0.0"
  hashes  = ["h1:x"]
}
`
	if err := os.WriteFile(filepath.Join(root, ".terraform.lock.hcl"), []byte(lock), 0o644); err != nil {
		t.Fatal(err)
	}
	o := &options{src: sourceOptions{roots: []string{root}}}
	if h := scanHints(&o.src, nil); len(h) != 1 || !strings.Contains(h[0], "-scan cloudflare") {
		t.Errorf("hints %q", h)
	}
	o.src.scans = []string{"cloudflare"}
	if h := scanHints(&o.src, nil); len(h) != 0 {
		t.Errorf("hints while scanning %q", h)
	}
	if p := runPlan(o, []string{"a", "b"}); !strings.Contains(p, "terraform query in "+root) || !strings.Contains(p, "2 more root modules") || !strings.Contains(p, "whole account") {
		t.Errorf("plan %q", p)
	}
}

// -max-roots stops a -state-roots walk that found too much before terraform
// runs anywhere.
func TestMaxRoots(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"a", "b", "c"} {
		os.MkdirAll(filepath.Join(dir, d), 0o755)
		os.WriteFile(filepath.Join(dir, d, "main.tf"), []byte("terraform {\n  backend \"s3\" {}\n}\n"), 0o644)
	}
	var stderr bytes.Buffer
	code := run(context.Background(), []string{"-no-query", "-plugin", `printf '%s\n' '{"done":true}'`, "-state-roots", dir, "-max-roots", "2", "-terraform", "/nonexistent/terraform"}, io.Discard, &stderr)
	if code != exitError || !strings.Contains(stderr.String(), "more than -max-roots 2") {
		t.Errorf("exit %d\n%s", code, stderr.String())
	}
}

// A directory under -state-roots that cannot be read may hold a root that
// manages what was found: adopt writes nothing, like for an unread state.
func TestAdoptUnreadableDir(t *testing.T) {
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	os.MkdirAll(locked, 0o755)
	if err := os.Chmod(locked, 0); err != nil {
		t.Skip(err)
	}
	defer os.Chmod(locked, 0o755)
	if _, err := os.ReadDir(locked); err == nil {
		t.Skip("permissions are not enforced here (root)")
	}
	plugin := `echo '{"type": "vault_policy", "identity": {"id": "ci"}, "import_id": "ci"}'`
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"adopt", "-no-query", "-plugin", plugin, "-state-roots", dir}, &stdout, &stderr)
	if code != exitError || stdout.Len() != 0 || !strings.Contains(stderr.String(), "not writing import blocks") {
		t.Errorf("exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
}

// A Terragrunt unit whose terragrunt.hcl does not parse may manage what is
// found: adopt refuses, as with any unread state.
func TestAdoptBrokenTerragruntUnit(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "app"), 0o755)
	os.WriteFile(filepath.Join(dir, "app", "terragrunt.hcl"), []byte("include \"root\" {\n"), 0o644)
	plugin := `echo '{"type": "vault_policy", "identity": {"id": "ci"}, "import_id": "ci"}'`
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"adopt", "-no-query", "-plugin", plugin, "-state-roots", dir, "-terragrunt"}, &stdout, &stderr)
	if code != exitError || stdout.Len() != 0 || !strings.Contains(stderr.String(), "not writing import blocks") || !strings.Contains(stderr.String(), "could not be parsed") {
		t.Errorf("exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
}

// A unit given as a root argument would be queried with terraform and its
// .tf backend, not terragrunt's: refused with -terragrunt.
func TestTerragruntUnitAsRoot(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "app"), 0o755)
	os.WriteFile(filepath.Join(dir, "app", "terragrunt.hcl"), []byte("terraform {\n  source = \"../m\"\n}\n"), 0o644)
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-no-query", "-plugin", `printf '%s\n' '{"done":true}'`, "-state-roots", dir, "-terragrunt", filepath.Join(dir, "app")}, &stdout, &stderr)
	if code != exitError || !strings.Contains(stderr.String(), "is a Terragrunt unit") {
		t.Errorf("exit %d\n%s", code, stderr.String())
	}
}

// A generated unit that another unit includes is taken for shared
// configuration, with a note; -terragrunt-unit reads it as a unit.
func TestTerragruntUnitOverride(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake terragrunt is a shell script")
	}
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "terragrunt"), []byte("#!/bin/sh\necho '{\"version\":4,\"serial\":1,\"lineage\":\"x\",\"resources\":[]}'\n"), 0o755)
	// Only found in PATH: the fake terragrunt never runs it.
	os.WriteFile(filepath.Join(bin, "terraform"), []byte("#!/bin/sh\nexit 1\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "app", "db"), 0o755)
	os.WriteFile(filepath.Join(dir, "app", "terragrunt.hcl"), []byte("remote_state {\n  backend = \"s3\"\n}\ngenerate \"main\" {\n  path = \"main.tf\"\n  contents = \"\"\n}\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "app", "db", "terragrunt.hcl"), []byte("include \"app\" {\n  path = \"../terragrunt.hcl\"\n}\n"), 0o644)
	tool := func(args ...string) (int, string) {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), append([]string{"-no-query", "-plugin", `printf '%s\n' '{"done":true}'`, "-state-roots", dir, "-terragrunt"}, args...), &stdout, &stderr)
		return code, stderr.String()
	}
	if code, stderr := tool(); code != exitOK || !strings.Contains(stderr, "1 states read") || !strings.Contains(stderr, "note: 1 terragrunt.hcl taken for shared configuration") || !strings.Contains(stderr, filepath.Join(dir, "app")+" (by ") {
		t.Errorf("default: exit %d\n%s", code, stderr)
	}
	if code, stderr := tool("-terragrunt-unit", filepath.Join(dir, "app")); code != exitOK || !strings.Contains(stderr, "2 states read") || strings.Contains(stderr, "shared configuration") {
		t.Errorf("-terragrunt-unit: exit %d\n%s", code, stderr)
	}
	if code, stderr := tool("-terragrunt-unit", dir); code != exitError || !strings.Contains(stderr, "no terragrunt.hcl there") {
		t.Errorf("-terragrunt-unit without terragrunt.hcl: exit %d\n%s", code, stderr)
	}
	if _, err := parseFlags([]string{"-terragrunt-unit", "app"}, io.Discard); err == nil || !strings.Contains(err.Error(), "needs -terragrunt") {
		t.Errorf("without -terragrunt: %v", err)
	}
}

// TestImpliedNoQuery: -scan without ROOT_DIR in a directory without
// Terraform configuration runs no terraform query.
func TestImpliedNoQuery(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	o, err := parseFlags([]string{"-scan", "proxmox"}, io.Discard)
	if err != nil || !o.src.noQuery || !o.src.impliedNoQuery || len(o.src.roots) != 0 {
		t.Fatalf("no config: %+v, %v", o, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte("terraform {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	o, err = parseFlags([]string{"-scan", "proxmox"}, io.Discard)
	if err != nil || o.src.noQuery || !slices.Equal(o.src.roots, []string{"."}) {
		t.Fatalf("with config: %+v, %v", o, err)
	}
}

// TestImpliedNoRoot: a state source without ROOT_DIR in a directory
// without Terraform configuration does not make "." a root.
func TestImpliedNoRoot(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.Mkdir(filepath.Join(dir, "stacks"), 0o755); err != nil {
		t.Fatal(err)
	}
	o, err := parseFlags([]string{"-no-config", "-state-roots", "stacks"}, io.Discard)
	if err != nil || !o.src.impliedNoRoot || o.src.noQuery || len(o.src.roots) != 0 {
		t.Fatalf("no config: %+v, %v", o, err)
	}
	o, err = parseFlags([]string{"-no-config"}, io.Discard)
	if err != nil || o.src.impliedNoRoot || !slices.Equal(o.src.roots, []string{"."}) {
		t.Fatalf("no state source: %+v, %v", o, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte("terraform {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	o, err = parseFlags([]string{"-no-config", "-state-roots", "stacks"}, io.Discard)
	if err != nil || o.src.impliedNoRoot || !slices.Equal(o.src.roots, []string{"."}) {
		t.Fatalf("with config: %+v, %v", o, err)
	}
}

// TestTextSummaryFirst: in text output the summary and coverage come
// before the findings table, so that a long table does not hide them.
func TestTextSummaryFirst(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell plugin")
	}
	var b bytes.Buffer
	plugin := `printf '%s\n' '{"type":"vault_policy","identity":{"id":"ci"}}'`
	if code := run(context.Background(), []string{"-no-config", "-no-query", "-plugin", plugin}, &b, &b); code != exitOrphans {
		t.Fatalf("exit %d: %s", code, &b)
	}
	out := b.String()
	summary, coverage, table := strings.Index(out, "== Summary"), strings.Index(out, "coverage: "), strings.Index(out, "== Unmanaged resources (1)")
	if summary < 0 || coverage < summary || table < coverage {
		t.Fatalf("order: %s", out)
	}
	if !strings.Contains(out, "All found by plugin1.\n") || strings.Contains(out, "SOURCE") {
		t.Fatalf("source: %s", out)
	}
}

func TestIgnoreHints(t *testing.T) {
	var rs []model.Resource
	for i := range hintMin {
		rs = append(rs, model.Resource{Type: "cloudflare_certificate_pack", ScopeName: "zone example.com", RequiredKeys: []string{"id"},
			Identity: map[string]any{"id": fmt.Sprint(i), "zone_id": "z1"}})
	}
	rs = append(rs, model.Resource{Type: "cloudflare_dns_record", ScopeName: "zone example.com", Identity: map[string]any{"id": "r", "zone_id": "z1"}})
	hints := ignoreHints(rs)
	if len(hints) != 1 || !strings.HasSuffix(hints[0], ": cloudflare_certificate_pack zone_id=z1") || !strings.HasPrefix(hints[0], "20 unmanaged cloudflare_certificate_pack in zone example.com") {
		t.Fatalf("hints %q", hints)
	}
	// The suggested line parses and hides them.
	line := hints[0][strings.LastIndex(hints[0], ": ")+2:]
	ig, err := report.ParseIgnore(strings.NewReader(line + "\n"))
	if err != nil || !ig.Match(rs[0]) || ig.Match(rs[len(rs)-1]) {
		t.Errorf("line %q: %v", line, err)
	}
	// Packs of one kind: the line names it and leaves an uploaded pack in
	// the same zone alone.
	kinds := slices.Clone(rs)
	for i := range kinds {
		kinds[i].Attributes = map[string]any{"type": "advanced"}
	}
	upload := model.Resource{Type: "cloudflare_certificate_pack", ScopeName: "zone example.com", RequiredKeys: []string{"id"},
		Identity: map[string]any{"id": "u", "zone_id": "z1"}, Attributes: map[string]any{"type": "sni_custom"}}
	kinds = append(kinds, upload)
	hints = ignoreHints(kinds)
	if len(hints) != 1 || !strings.HasSuffix(hints[0], ": cloudflare_certificate_pack zone_id=z1 attr.type=advanced") || !strings.HasPrefix(hints[0], "20 unmanaged cloudflare_certificate_pack (type advanced) in zone example.com") {
		t.Fatalf("hints by kind %q", hints)
	}
	line = hints[0][strings.LastIndex(hints[0], ": ")+2:]
	if ig, err = report.ParseIgnore(strings.NewReader(line + "\n")); err != nil || !ig.Match(kinds[0]) || ig.Match(upload) {
		t.Errorf("line %q: %v", line, err)
	}
	// A kind that would not parse as one word, or would match as a glob,
	// gives no hint.
	for _, kind := range []string{"a b", "a\u00a0b", "a\nb", "a*"} {
		for i := range kinds {
			kinds[i].Attributes = map[string]any{"type": kind}
		}
		if hints := ignoreHints(kinds); len(hints) != 0 {
			t.Errorf("unsafe kind %q: %q", kind, hints)
		}
	}

	// Different zones under one name, or no scope: no hint.
	rs[0].Identity = map[string]any{"id": "0", "zone_id": "z2"}
	if hints := ignoreHints(rs); len(hints) != 0 {
		t.Errorf("mixed scope values: %q", hints)
	}
	for i := range rs {
		rs[i].ScopeName = ""
	}
	if hints := ignoreHints(rs); len(hints) != 0 {
		t.Errorf("no scope: %q", hints)
	}
}

// TestSortBaseName: guests sort by their own name, then import ID,
// whatever node the display name adds.
func TestSortBaseName(t *testing.T) {
	rs := []model.Resource{
		{Type: "vm", DisplayName: "tmpl (pve2)", BaseName: "tmpl", ImportID: "pve2/100"},
		{Type: "vm", DisplayName: "tmpl (pve1)", BaseName: "tmpl", ImportID: "pve1/200"},
		{Type: "vm", DisplayName: "app (pve3)", BaseName: "app", ImportID: "pve3/300"},
	}
	sortResources(rs)
	var got []string
	for _, r := range rs {
		got = append(got, r.ImportID)
	}
	if want := []string{"pve3/300", "pve1/200", "pve2/100"}; !slices.Equal(got, want) {
		t.Errorf("order %v, want %v", got, want)
	}
}

func TestSortImportStable(t *testing.T) {
	rs := []model.Resource{
		{Source: ".", Provider: "aws", ProviderSource: "registry.terraform.io/hashicorp/aws", Identity: map[string]any{"id": "a"}},
		{Source: ".", Provider: "aws", ProviderSource: "registry.terraform.io/hashicorp/aws", Identity: map[string]any{"id": "b"}},
		{Source: ".", Provider: "aws", ProviderSource: "registry.terraform.io/hashicorp/aws", Identity: map[string]any{"id": "a"}, ImportID: "i-a"},
		{Source: ".", Provider: "aws", ProviderSource: "registry.terraform.io/hashicorp/aws", Identity: map[string]any{"id": "a"}, ImportID: "i-b"},
		{Source: ".", Provider: "aws.prod", ProviderSource: "example.com/custom/aws", Identity: map[string]any{"id": "a"}},
		{Source: ".", Provider: "aws.prod", ProviderSource: "registry.terraform.io/hashicorp/aws", Identity: map[string]any{"id": "a"}},
		{Source: "plugin", Provider: "aws", Identity: map[string]any{"a": "b", "c": "d"}},
		{Source: "plugin", Provider: "aws", Identity: map[string]any{"a": "b, c=d"}},
		{Source: "root", Provider: "aws", Identity: map[string]any{"id": "a"}},
	}
	for i := range rs {
		rs[i].ScopeName = "account test"
		rs[i].Type = "aws_instance"
		rs[i].DisplayName = "web"
	}
	for i := 1; i < len(rs); i++ {
		if compareResources(rs[i-1], rs[i]) >= 0 {
			t.Fatalf("resources %d and %d are not in distinct ascending order", i-1, i)
		}
	}
	var want bytes.Buffer
	if n, err := report.Import(&want, rs, nil); err != nil || n != len(rs) {
		t.Fatalf("import: %d blocks, %v", n, err)
	}
	rng := rand.New(rand.NewSource(200))
	for i := range 200 {
		shuffled := slices.Clone(rs)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		sortResources(shuffled)
		if !reflect.DeepEqual(shuffled, rs) {
			t.Fatalf("permutation %d: resource order changed", i)
		}
		var got bytes.Buffer
		if n, err := report.Import(&got, shuffled, nil); err != nil || n != len(rs) {
			t.Fatalf("permutation %d: %d blocks, %v", i, n, err)
		}
		if !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Fatalf("permutation %d: import output changed:\n%s\nwant:\n%s", i, &got, &want)
		}
	}
}

func TestPrintFailedLongList(t *testing.T) {
	var failed []tf.Failure
	for i := range 12 {
		failed = append(failed, tf.Failure{Address: fmt.Sprintf("data.x.t%02d", i), Type: fmt.Sprintf("t%02d", i), Category: tf.FailDenied, Message: "403"})
	}
	failed = append(failed, tf.Failure{Address: "data.x.c", Type: "c", Category: tf.FailCrash, Message: "crashed"})
	var b strings.Builder
	printFailed(&b, &options{}, failed)
	out := b.String()
	if !strings.Contains(out, "permission denied (12): t00, t01, t02, t03, t04, t05, t06, t07, and 4 more\n") || !strings.Contains(out, "lack permission") || !strings.Contains(out, "crashed (1): c\n") {
		t.Errorf("output:\n%s", out)
	}
	b.Reset()
	printFailed(&b, &options{verbose: true}, failed)
	if !strings.Contains(b.String(), "t11\n") {
		t.Errorf("-v output:\n%s", b.String())
	}
}

// TestKeepAttrs: a list result keeps the attributes asked for and its kind
// for ignore hints; the output then drops the kind unless asked for.
func TestKeepAttrs(t *testing.T) {
	attrs := map[string]any{"labels": map[string]any{"a": "b"}, "type": "pd-ssd", "size": json.Number("10"), "nested": map[string]any{"type": "x"}}
	got := keepAttrs(attrs, []string{"labels"})
	if len(got) != 2 || got["type"] != "pd-ssd" || got["labels"] == nil {
		t.Errorf("kept %v", got)
	}
	if got := keepAttrs(map[string]any{"type": map[string]any{}}, nil); got != nil {
		t.Errorf("a type that is no scalar kept: %v", got)
	}
	r := model.Resource{Attributes: keepAttrs(attrs, []string{"labels"})}
	(&options{src: sourceOptions{includeAttrs: []string{"labels"}}}).trimAttrs(&r)
	if _, ok := r.Attributes["type"]; ok || r.Attributes["labels"] == nil {
		t.Errorf("output attributes %v", r.Attributes)
	}
}

func TestPresetHints(t *testing.T) {
	var rs []model.Resource
	for i := range presetHintMin {
		rs = append(rs, model.Resource{Type: "proxmox_virtual_environment_vm", Identity: map[string]any{"vm_id": json.Number(fmt.Sprint(9000 + i))}, Attributes: map[string]any{"template": true}})
	}
	hints := presetHints(rs, nil)
	if len(hints) != 1 || !strings.Contains(hints[0], "match -ignore-preset proxmox-templates") {
		t.Errorf("hints %q", hints)
	}
	if hints := presetHints(rs, []string{"proxmox-templates"}); len(hints) != 0 {
		t.Errorf("applied preset named: %q", hints)
	}
	if hints := presetHints(rs[1:], nil); len(hints) != 0 {
		t.Errorf("below the threshold: %q", hints)
	}
}

// TestDefaultPresets: the default presets exist and hide what they are
// for; -no-default-presets leaves them out.
func TestDefaultPresets(t *testing.T) {
	for _, name := range report.DefaultPresets {
		if _, err := report.Preset(name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	aws, err := report.Preset("aws-system")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []model.Resource{
		{Type: "aws_security_group", Identity: map[string]any{"id": "sg-1"}, Attributes: map[string]any{"name": "default"}},
		{Type: "aws_default_security_group", Identity: map[string]any{"id": "sg-1"}},
		{Type: "aws_kms_alias", Identity: map[string]any{"name": "alias/aws/ebs"}},
	} {
		if !aws.Match(r) {
			t.Errorf("%s %v not hidden", r.Type, r.Identity)
		}
	}
	for _, r := range []model.Resource{
		{Type: "aws_security_group", Identity: map[string]any{"id": "sg-2"}, Attributes: map[string]any{"name": "web"}},
		{Type: "aws_kms_alias", Identity: map[string]any{"name": "alias/app"}},
	} {
		if aws.Match(r) {
			t.Errorf("%s %v hidden", r.Type, r.Identity)
		}
	}
}

// TestLoadIgnoreDefaults: the default presets apply unless
// -no-default-presets, and a preset asked for applies either way.
func TestLoadIgnoreDefaults(t *testing.T) {
	t.Chdir(t.TempDir())
	sg := model.Resource{Type: "aws_default_security_group", Identity: map[string]any{"id": "sg-1"}}
	tmpl := model.Resource{Type: "proxmox_virtual_environment_vm", Identity: map[string]any{"vm_id": json.Number("9000")}, Attributes: map[string]any{"template": true}}
	for _, c := range []struct {
		args        []string
		sg, tmplHid bool
	}{
		{nil, true, false},
		{[]string{"-no-default-presets"}, false, false},
		{[]string{"-no-default-presets", "-ignore-preset", "aws-system,proxmox-templates"}, true, true},
		{[]string{"-ignore-preset", "proxmox-templates"}, true, true},
	} {
		o, err := parseFlags(append([]string{"-scan", "proxmox"}, c.args...), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		ig, err := loadIgnore(context.Background(), o.ignore)
		if err != nil {
			t.Fatal(err)
		}
		if ig.Match(sg) != c.sg || ig.Match(tmpl) != c.tmplHid {
			t.Errorf("%v: default SG hidden %v, template hidden %v", c.args, ig.Match(sg), ig.Match(tmpl))
		}
	}
}

func TestUnlistedTypes(t *testing.T) {
	counts := map[state.TypeKey]int{
		{Type: "aws_instance", Provider: "hashicorp/aws"}:                   3,
		{Type: "aws_iam_role_policy_attachment", Provider: "hashicorp/aws"}: 12,
		{Type: "aws_excluded_thing", Provider: "hashicorp/aws"}:             9,
		{Type: "google_project", Provider: "hashicorp/google"}:              1,
		{Type: "cloudflare_record", Provider: "cloudflare/cloudflare"}:      4,
		{Type: "cloudflare_page_rule", Provider: "cloudflare/cloudflare"}:   2,
		{Type: "acme_thing", Provider: "acme/acme"}:                         6,
		{Type: "acme_thing", Provider: "other/acme"}:                        7,
		{Type: "vault_policy", Provider: "hashicorp/vault"}:                 5,
		{Type: "vault_mount", Provider: "hashicorp/vault"}:                  1,
	}
	var sum report.Summary
	sum.AddListable("registry.terraform.io/hashicorp/aws", "aws_instance")
	// A scan that found nothing still asked its provider; the old name
	// cloudflare_record is covered through AltTypes, as is telmate's
	// proxmox_vm_qemu by the bpg scan while telmate's schema was read.
	sum.AddListable("cloudflare/cloudflare", "cloudflare_dns_record")
	sum.AddListable("bpg/proxmox", "proxmox_virtual_environment_vm")
	sum.AddListable("", "cloudflare_record", "proxmox_vm_qemu")
	sum.AddListable("registry.terraform.io/telmate/proxmox")
	// The same type name: only acme/acme can list it.
	sum.AddListable("registry.terraform.io/acme/acme", "acme_thing")
	sum.AddListable("registry.terraform.io/other/acme")
	// A plugin returned vault_policy objects.
	sum.AddListable("hashicorp/vault", "vault_policy")
	o := &options{src: sourceOptions{exclude: glob.CompileList([]string{"aws_excluded_*"})}}
	got := unlistedTypes(&o.src, counts, sum)
	want := []report.UnlistedType{
		{Type: "aws_iam_role_policy_attachment", Provider: "hashicorp/aws", Instances: 12},
		{Type: "acme_thing", Provider: "other/acme", Instances: 7},
		{Type: "cloudflare_page_rule", Provider: "cloudflare/cloudflare", Instances: 2},
		{Type: "vault_mount", Provider: "hashicorp/vault", Instances: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
	// -types narrows the run: other types are the user's choice.
	o = &options{src: sourceOptions{include: glob.CompileList([]string{"cloudflare_*"})}}
	if got := unlistedTypes(&o.src, counts, sum); len(got) != 1 || got[0].Type != "cloudflare_page_rule" {
		t.Errorf("with -types: %+v", got)
	}
	var many []report.UnlistedType
	for i := range 10 {
		many = append(many, report.UnlistedType{Type: fmt.Sprintf("t%d", i), Instances: 1})
	}
	if note := unlistedNote(many); !strings.Contains(note, "10 resource types") || !strings.Contains(note, "and 2 more") {
		t.Errorf("%s", note)
	}
}

// TestUnlistedTypesThroughPlugin: a plugin's provider counts as asked even
// when -types drops all of its results.
func TestUnlistedTypesThroughPlugin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell plugin")
	}
	statePath := filepath.Join(t.TempDir(), "s.tfstate")
	st := `{"version":4,"lineage":"l","serial":1,"resources":[
		{"mode":"managed","type":"vault_mount","name":"m","provider":"provider[\"registry.terraform.io/hashicorp/vault\"]","instances":[{"attributes":{"id":"kv"}}]},
		{"mode":"managed","type":"vault_policy","name":"p","provider":"provider[\"registry.terraform.io/hashicorp/vault\"]","instances":[{"attributes":{"id":"admin"}}]}]}`
	if err := os.WriteFile(statePath, []byte(st), 0o600); err != nil {
		t.Fatal(err)
	}
	plugin := `printf '%s\n' '{"type":"vault_policy","identity":{"id":"admin"},"provider_source":"hashicorp/vault"}'`
	// Without provider_source (vault.sh) the plugin's types count for any
	// provider, and so do alternative names.
	anon := `printf '%s\n' '{"type":"vault_policy","identity":{"id":"admin"},"alt_types":["vault_mount"]}' '{"type":"other_thing","identity":{"id":"x"},"provider_source":"hashicorp/vault"}'`
	for _, c := range []struct {
		plugin string
		args   []string
		want   string
	}{
		{plugin, nil, "vault_mount (1)"},
		{plugin, []string{"-types", "vault_mount"}, "vault_mount (1)"},
		{plugin, []string{"-types", "vault_policy"}, ""},
		{anon, nil, ""},
	} {
		args := append([]string{"-no-config", "-no-query", "-state", statePath, "-plugin", c.plugin}, c.args...)
		var stdout, stderr bytes.Buffer
		run(context.Background(), args, &stdout, &stderr)
		got := stderr.String()
		if c.want == "" && strings.Contains(got, "cannot be listed") || c.want != "" && !strings.Contains(got, "1 resource types in the states cannot be listed by their provider, so objects of them are never checked: "+c.want) {
			t.Errorf("%v:\n%s", c.args, got)
		}
	}
}

func TestNameTag(t *testing.T) {
	for _, c := range []struct {
		attrs map[string]any
		want  string
	}{
		{map[string]any{"tags": map[string]any{"Name": " web-1 "}}, "web-1"},
		{map[string]any{"tags": map[string]any{"name": "lower"}}, ""},
		{map[string]any{"tags": map[string]any{"Name": 5}}, ""},
		{map[string]any{"tags": nil}, ""},
		{nil, ""},
	} {
		if got := nameTag(c.attrs); got != c.want {
			t.Errorf("%v: %q", c.attrs, got)
		}
	}
}

func TestHasTags(t *testing.T) {
	var s tf.Schemas
	if err := json.Unmarshal([]byte(`{"provider_schemas":{"registry.terraform.io/hashicorp/aws":{"resource_schemas":{
		"aws_instance":{"block":{"attributes":{"tags":{"type":["map","string"]}}}},
		"aws_iam_role_policy":{"block":{"attributes":{"name":{"type":"string"}}}}}}}}`), &s); err != nil {
		t.Fatal(err)
	}
	if !hasTags(&s, "aws_instance") || hasTags(&s, "aws_iam_role_policy") || hasTags(&s, "aws_missing") {
		t.Error("tags attribute not recognised")
	}
}

func TestStateParallelismBounds(t *testing.T) {
	for _, v := range []string{"0", "65"} {
		if _, err := parseFlags([]string{"-no-config", "-state-parallelism", v}, io.Discard); err == nil {
			t.Errorf("-state-parallelism %s accepted", v)
		}
	}
	o, err := parseFlags([]string{"-no-config", "-state-parallelism", "16"}, io.Discard)
	if err != nil || o.src.stateParallelism != 16 {
		t.Fatalf("%v %+v", err, o)
	}
	if _, err := parseFlags([]string{"-no-config", "-names-from-tags"}, io.Discard); err == nil {
		t.Error("-names-from-tags accepted without adopt")
	}
}

// TestFailedSourceKeepsReport: a plugin that fails or runs out of time does
// not take the results of the others with it; the run exits 1 after the
// report.
func TestFailedSourceKeepsReport(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell plugin")
	}
	good := `printf '%s\n' '{"type":"vault_policy","identity":{"id":"kept"}}'`
	for _, c := range []struct {
		name, bad string
		args      []string
		want      string
	}{
		{"fails", "exit 3", nil, "plugin2 failed"},
		{"times out", "exec sleep 30", []string{"-source-timeout", "300ms"}, "gave up after 300ms (-source-timeout)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			args := append([]string{"-no-config", "-no-query", "-format", "json", "-plugin", good, "-plugin", c.bad}, c.args...)
			var stdout, stderr bytes.Buffer
			start := time.Now()
			if code := run(context.Background(), args, &stdout, &stderr); code != exitError {
				t.Fatalf("exit %d: %s", code, &stderr)
			}
			if time.Since(start) > 10*time.Second {
				t.Errorf("took %s", time.Since(start))
			}
			var out struct {
				Orphans []model.Resource `json:"orphans"`
				Summary struct {
					Complete      bool                  `json:"complete"`
					FailedSources []report.FailedSource `json:"failed_sources"`
				} `json:"summary"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
				t.Fatalf("%v: %s", err, &stdout)
			}
			if len(out.Orphans) != 1 || out.Orphans[0].Identity["id"] != "kept" || out.Summary.Complete ||
				len(out.Summary.FailedSources) != 1 || out.Summary.FailedSources[0].Source != "plugin2" {
				t.Errorf("report: %s", &stdout)
			}
			if !strings.Contains(stderr.String(), c.want) {
				t.Errorf("stderr: %s", &stderr)
			}
		})
	}
	// -timeout stops the whole run.
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"-no-config", "-no-query", "-plugin", "exec sleep 30", "-timeout", "300ms"}, &stdout, &stderr); code != exitError || !strings.Contains(stderr.String(), "stopped after 300ms (-timeout)") {
		t.Errorf("-timeout: exit %d: %s", code, &stderr)
	}
}

// TestSourceTimeoutKeepsCause: a root whose query timed out after its
// state was read is still told apart from an unread state.
func TestSourceTimeoutKeepsCause(t *testing.T) {
	o := &options{src: sourceOptions{sourceTimeout: 50 * time.Millisecond}}
	_, err := withSource(context.Background(), o, func(ctx context.Context) (struct{}, error) {
		<-ctx.Done()
		return struct{}{}, queryError{ctx.Err()}
	})
	var qe queryError
	if !errors.As(err, &qe) || !strings.Contains(err.Error(), "gave up after 50ms (-source-timeout)") {
		t.Errorf("%v", err)
	}
}

// TestSourceTimeoutAfterSuccess: a source that returns no error after its
// deadline still timed out.
func TestSourceTimeoutAfterSuccess(t *testing.T) {
	o := &options{src: sourceOptions{sourceTimeout: 50 * time.Millisecond}}
	_, err := withSource(context.Background(), o, func(ctx context.Context) (int, error) {
		<-ctx.Done()
		return 1, nil
	})
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "gave up after 50ms (-source-timeout)") {
		t.Errorf("%v", err)
	}
}

// TestRootStateFailures: with a terraform that hangs, -source-timeout makes
// the root a failed source (not "not initialized"); with one workspace that
// cannot be read, the other one still counts.
func TestRootStateFailures(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell terraform")
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	if err := os.MkdirAll(filepath.Join(root, ".terraform"), 0o755); err != nil {
		t.Fatal(err)
	}
	st := `{"version":4,"lineage":"l","serial":1,"resources":[{"mode":"managed","type":"vault_policy","name":"p","provider":"provider[\"registry.terraform.io/hashicorp/vault\"]","instances":[{"identity":{"id":"kept"},"attributes":{"id":"kept"}}]}]}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(st), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(dir, "terraform")
	script := `#!/bin/sh
case "$1" in
workspace) printf '* default\n  bad\n' ;;
state) [ "$TF_WORKSPACE" = bad ] && { echo "Error: access denied" >&2; exit 1; }; cat "` + filepath.Join(dir, "state.json") + `" ;;
esac
`
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	plugin := `printf '%s\n' '{"type":"vault_policy","identity":{"id":"kept"}}'`
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"-no-config", "-no-query", "-terraform", fake, "-plugin", plugin, "-format", "json", root}, &stdout, &stderr)
	var out struct {
		Orphans []model.Resource `json:"orphans"`
		Summary struct {
			Managed      int                  `json:"managed"`
			UnreadStates []report.UnreadState `json:"unread_states"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || code != exitOK || out.Summary.Managed != 1 || len(out.Orphans) != 0 ||
		len(out.Summary.UnreadStates) != 1 || !strings.Contains(out.Summary.UnreadStates[0].Error, "workspace bad") {
		t.Errorf("one workspace unread: exit %d, %v\n%s\n%s", code, err, &stdout, &stderr)
	}

	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, ".terraform")); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), []string{"-no-config", "-no-query", "-terraform", fake, "-plugin", plugin, "-source-timeout", "300ms", root}, &stdout, &stderr)
	if code != exitError || !strings.Contains(stderr.String(), "gave up after 300ms (-source-timeout)") || strings.Contains(stderr.String(), "not initialized") {
		t.Errorf("hanging terraform: exit %d\n%s", code, &stderr)
	}
}

// TestSharedDataDir: roots that share a data directory share a backend
// cache, so one could read the other's state; the run stops before
// terraform starts.
func TestSharedDataDir(t *testing.T) {
	dir := t.TempDir()
	tree := filepath.Join(dir, "tree")
	for _, d := range []string{"a", "b"} {
		if err := os.MkdirAll(filepath.Join(tree, d), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tree, d, "main.tf"), []byte("terraform {\n  backend \"s3\" {}\n}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	read := func(roots ...string) error {
		o := &options{src: sourceOptions{stateRoots: roots, stateParallelism: 1, terraformBin: "/nonexistent/terraform"}}
		var sum report.Summary
		_, err := readStateRoots(context.Background(), o, state.NewIndex(), &sum)
		return err
	}
	shared := func(err error) bool { return err != nil && strings.Contains(err.Error(), "share the data directory") }
	for _, c := range []struct {
		dataDir string
		roots   []string
		want    bool
	}{
		{filepath.Join(dir, "data"), []string{tree}, true},
		{"../shared", []string{tree}, true},
		{"../../tree/shared", []string{tree}, true},
		// One root has the directory to itself.
		{filepath.Join(dir, "data"), []string{filepath.Join(tree, "a")}, false},
		{".tfdata", []string{tree}, false},
		{"", []string{tree}, false},
	} {
		t.Setenv("TF_DATA_DIR", c.dataDir)
		if err := read(c.roots...); shared(err) != c.want {
			t.Errorf("TF_DATA_DIR=%q %v: got %v", c.dataDir, c.roots, err)
		}
	}
}

func TestClassify(t *testing.T) {
	idx := state.NewIndex()
	idx.Add([]state.Instance{
		{Type: "x_thing", Address: "x_thing.managed", Identity: map[string]any{"id": "managed"}},
		{Type: "x_thing", Address: "x_thing.unsure", Identity: map[string]any{"id": "unsure"}},
		{Type: "x_thing", Address: "x_thing.unsure_ignored", Identity: map[string]any{"id": "unsure-ignored"}},
		{Type: "x_thing", Address: "x_thing.managed_ignored", Identity: map[string]any{"id": "managed-ignored"}},
	})
	ignore, err := report.ParseIgnore(strings.NewReader("x_thing id=*-ignored\ny_thing\n"))
	if err != nil {
		t.Fatal(err)
	}
	unsure := &model.Scope{Unverifiable: true}
	res := func(typ, id, project string, sc *model.Scope) model.Resource {
		r := model.Resource{Type: typ, Identity: map[string]any{"id": id}, Scope: sc, Source: "root"}
		if project != "" {
			r.Identity["project"] = project
		}
		return r
	}
	live := []model.Resource{
		res("x_thing", "managed", "", nil),
		res("x_thing", "unsure", "", unsure),
		// An ignore rule wins over an uncertain match, not over a
		// confirmed one.
		res("x_thing", "unsure-ignored", "", unsure),
		res("x_thing", "managed-ignored", "", nil),
		res("y_thing", "ignored", "p1", nil),
		res("x_thing", "orphan", "p1", nil),
		res("x_thing", "other-orphan", "p2", nil),
	}
	origins := map[string][]model.Resource{}
	for _, r := range live {
		origins[originKey(r)] = append(origins[originKey(r)], r)
	}
	o := &options{run: runState{ignore: ignore}}
	var sum report.Summary
	c := classify(o, idx, live, origins, &sum)

	ids := func(rs []model.Resource) []string {
		var out []string
		for _, r := range rs {
			out = append(out, r.Identity["id"].(string))
		}
		return out
	}
	if got := ids(c.orphans); !slices.Equal(got, []string{"orphan", "other-orphan"}) {
		t.Errorf("orphans %v", got)
	}
	if len(c.uncertain) != 1 || c.uncertain[0].StateAddress != "x_thing.unsure" {
		t.Errorf("uncertain %+v", c.uncertain)
	}
	if sum.Managed != 2 || sum.ManagedByIdentity != 2 || sum.Ignored != 2 || sum.Uncertain != 1 {
		t.Errorf("summary %+v", sum)
	}
	if x := sum.ByType["x_thing"]; x == nil || *x != (report.TypeCount{Live: 6, Managed: 2, Uncertain: 1, Ignored: 1, Orphans: 2}) {
		t.Errorf("x_thing %+v", x)
	}
	if p := sum.ByScope["project p1"]; p == nil || p.Live != 2 || p.Orphans != 1 || p.Ignored != 1 || sum.ByScope["unknown"].Live != 4 {
		t.Errorf("by scope %+v", sum.ByScope)
	}
	if tc := c.byTypeScope[[2]string{"x_thing", "project p2"}]; tc == nil || tc.Orphans != 1 {
		t.Errorf("by type and scope %+v", c.byTypeScope)
	}
	if live[5].ScopeName != "project p1" {
		t.Errorf("scope name not filled in: %q", live[5].ScopeName)
	}
	var statuses []string
	for _, s := range c.seen {
		statuses = append(statuses, s.Status+" "+s.Resource.Identity["id"].(string))
	}
	want := []string{"managed managed", report.BecameUnsure + " unsure", report.BecameIgnored + " unsure-ignored", "managed managed-ignored", report.BecameIgnored + " ignored"}
	if !slices.Equal(statuses, want) {
		t.Errorf("seen %v, want %v", statuses, want)
	}
	// Every object of unknown place: no breakdown.
	sum = report.Summary{}
	classify(o, idx, live[:2], origins, &sum)
	if sum.ByScope != nil {
		t.Errorf("unknown scope only: %+v", sum.ByScope)
	}
}

func TestCoverageInputs(t *testing.T) {
	apiOff := tf.Failure{Type: "google_x", Root: "r", Provider: "google", Category: tf.FailAPIOff}
	other := tf.Failure{Type: "google_y", Root: "r", Category: "permission"}
	firebase := tf.Failure{Type: "google_firebase_app", Root: "r", Category: "permission"}
	needsArg := tf.Skip{Type: "google_firebase_web_app", Reason: "needs argument project", Root: "r"}
	for _, c := range []struct {
		name         string
		strictAPI    bool
		strictIgnore []string
		counting     []string
		skipped      []string
		checks       int
		apiOff       int
		ignored      int
	}{
		{name: "defaults", strictAPI: true, counting: []string{"google_x", "google_y", "google_firebase_app"}, skipped: []string{"google_firebase_web_app"}, apiOff: 1},
		{name: "-strict-api=false", counting: []string{"google_y", "google_firebase_app"}, skipped: []string{"google_firebase_web_app", "google_x"}, checks: 1, apiOff: 1},
		{name: "-strict-ignore", strictAPI: true, strictIgnore: []string{"google_firebase_*"}, counting: []string{"google_x", "google_y"}, skipped: []string{"google_firebase_web_app", "google_firebase_app"}, apiOff: 1, ignored: 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			sum := report.Summary{Failed: []tf.Failure{apiOff, other, firebase}, Skipped: []tf.Skip{needsArg}}
			o := &options{audit: auditOptions{strictAPI: c.strictAPI, strictIgnore: glob.CompileList(c.strictIgnore)}}
			counting, skipped, checks := coverageInputs(o.audit, &sum)
			var got []string
			for _, f := range counting {
				got = append(got, f.Type)
			}
			if !slices.Equal(got, c.counting) {
				t.Errorf("counting %v, want %v", got, c.counting)
			}
			got = nil
			for _, s := range skipped {
				got = append(got, s.Type)
				if s.Type != "google_firebase_web_app" && !s.Excluded {
					t.Errorf("%s not excluded", s.Type)
				}
			}
			if !slices.Equal(got, c.skipped) {
				t.Errorf("skipped %v, want %v", got, c.skipped)
			}
			if len(checks) != c.checks || c.checks > 0 && (checks[0].Type != "google_x" || checks[0].Root != "r") {
				t.Errorf("checks %+v", checks)
			}
			if sum.APIOff != c.apiOff || sum.StrictIgnored != c.ignored {
				t.Errorf("api off %d, strict ignored %d", sum.APIOff, sum.StrictIgnored)
			}
			// A skip -strict-ignore lets pass says so in skipped_types.
			if c.ignored > 0 && (!sum.Skipped[0].Excluded || !strings.HasPrefix(sum.Skipped[0].Reason, report.StrictIgnored)) {
				t.Errorf("skipped_types %+v", sum.Skipped)
			}
			if c.ignored == 0 && sum.Skipped[0].Excluded {
				t.Error("skip excluded without -strict-ignore")
			}
		})
	}
}

func TestPluginEmptyCoverage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell plugin")
	}
	resource := `printf '%s\n' '{"type":"vault_policy","identity":{"id":"ci"}}'`
	for _, c := range []struct {
		name, command string
		args          []string
		code          int
		complete      bool
		failed        bool
	}{
		{"empty", "true", nil, exitError, false, true},
		{"empty strict", "true", []string{"-strict"}, exitError, false, true},
		{"blank", "printf ' \\n\\n'", nil, exitError, false, true},
		{"done", `printf '%s\n' '{"done":true}'`, nil, exitOK, true, false},
		{"done strict", `printf '%s\n' '{"done":true}'`, []string{"-strict"}, exitOK, true, false},
		{"resource", resource, []string{"-strict"}, exitOrphans, true, false},
		{"filtered resource", resource, []string{"-strict", "-types", "vault_mount"}, exitOK, true, false},
		{"warning", `printf '%s\n' '{"error":"denied"}'`, []string{"-strict"}, exitError, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			args := append([]string{"-no-config", "-no-query", "-format", "json", "-plugin", c.command}, c.args...)
			var stdout, stderr bytes.Buffer
			if code := run(context.Background(), args, &stdout, &stderr); code != c.code {
				t.Fatalf("exit %d, want %d: %s", code, c.code, &stderr)
			}
			var out struct {
				Summary report.Summary `json:"summary"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
				t.Fatalf("%v: %s", err, &stdout)
			}
			if out.Summary.Complete != c.complete || out.Summary.DiscoveryComplete != c.complete {
				t.Errorf("coverage: %s", &stdout)
			}
			if c.failed {
				if len(out.Summary.FailedSources) != 1 || out.Summary.FailedSources[0].Source != "plugin1" ||
					!strings.Contains(out.Summary.FailedSources[0].Error, `print {"done": true}`) {
					t.Errorf("failed sources: %+v", out.Summary.FailedSources)
				}
			} else if len(out.Summary.FailedSources) != 0 {
				t.Errorf("failed sources: %+v", out.Summary.FailedSources)
			}
		})
	}
}

// TestDedupeTarget: the same ID on two servers is two objects, in either
// order of the sources.
func TestDedupeTarget(t *testing.T) {
	id := map[string]any{"id": "ci"}
	a := model.Resource{Type: "vault_policy", Identity: id, Source: "plugin1", Target: "vault-a:8200"}
	b := model.Resource{Type: "vault_policy", Identity: id, Source: "plugin2", Target: "vault-b:8200"}
	for _, rs := range [][]model.Resource{{a, b}, {b, a}, {a, b, a}} {
		got := dedupe(rs)
		if len(got) != 2 || got[0].Target == got[1].Target {
			t.Errorf("%v: got %+v", rs, got)
		}
	}
	if got := dedupe([]model.Resource{a, a}); len(got) != 1 {
		t.Errorf("same server twice: %+v", got)
	}
}

func TestMergeScopesOverflow(t *testing.T) {
	var a, b []map[string]string
	for i := 0; i < report.MaxExpected; i++ {
		a = append(a, map[string]string{"project": fmt.Sprint(i)})
	}
	b = append(b, map[string]string{"project": "0"}, map[string]string{"project": "extra"})
	got, dropped := mergeScopes(a, b)
	if len(got) != report.MaxExpected || dropped != 1 {
		t.Errorf("got %d scopes, dropped %d", len(got), dropped)
	}
}

// TestEmptyStateFileIsError: a zero byte -state is what a failed export
// leaves; it must not read as a state without resources.
func TestEmptyStateFileIsError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.tfstate")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	plugin := `printf '%s\n' '{"type":"x_y","identity":{"id":"a"}}' '{"done":true}'`
	for _, argv := range [][]string{
		{"-no-config", "-no-query", "-state", path, "-plugin", plugin},
		{"adopt", "-no-config", "-no-query", "-state", path, "-plugin", plugin},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := run(context.Background(), argv, &stdout, &stderr); code != exitError || !strings.Contains(stderr.String(), "state is empty") || stdout.Len() > 0 {
			t.Errorf("%v: exit %d\nstdout: %s\nstderr: %s", argv, code, stdout.String(), stderr.String())
		}
	}
}
