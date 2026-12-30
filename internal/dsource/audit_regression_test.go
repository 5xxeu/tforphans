package dsource

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/5xxeu/tforphans/internal/state"
)

// A list ID, the managed resource's state ID and its import path may differ.
// The last two cases guard the existing one-scope and two-scope conventions.
func TestAuditCloudflareContract(t *testing.T) {
	for _, tc := range []struct {
		typ, listedID, stateID, parent, importID string
		scope                                    int
		dual                                     bool
	}{
		{"cloudflare_pages_project", "uuid-1", "docs", "A", "A/docs", 0, false},
		{"cloudflare_workers_custom_domain", "D", "D", "A", "A/D", 0, true},
		{"cloudflare_origin_ca_certificate", "123", "123", "Z", "123", 1, false},
		{"cloudflare_dns_record", "R", "R", "Z", "Z/R", 1, false},
		{"cloudflare_ruleset", "R", "R", "A", "accounts/A/R", 0, true},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			sc := &Cloudflare.Scopes[tc.scope]
			var rs blockSchema
			rs.Block.Attributes = map[string]attr{"id": {}, sc.Arg: {}}
			if tc.dual {
				rs.Block.Attributes["zone_id"] = attr{}
			}
			s := &schema{Resources: map[string]blockSchema{tc.typ: rs}}
			b := block{
				dsType: tc.typ + "s", label: "by_" + sc.Arg, scope: sc,
				parent: "data." + sc.Parent + ".all", listings: []listing{{resourceType: tc.typ, scope: sc}},
			}
			item := map[string]any{"id": tc.listedID, "name": "docs"}
			raw, err := json.Marshal(map[string]any{"resources": []any{dataRes(b.dsType, b.label, tc.parent, []any{item})}})
			if err != nil {
				t.Fatal(err)
			}
			got, err := extract(mustState(t, raw), []block{b}, Cloudflare, s, nil)
			if err != nil || len(got) != 1 {
				t.Fatalf("extract: len=%d err=%v", len(got), err)
			}
			r := got[0]
			if r.ImportID != tc.importID {
				t.Errorf("import ID = %q, want %q", r.ImportID, tc.importID)
			}
			if r.Identity["id"] != tc.stateID || r.Identity[sc.Arg] != tc.parent {
				t.Errorf("unexpected identity: %v", r.Identity)
			}
			ix := state.NewIndex()
			ix.Add([]state.Instance{{
				Type: tc.typ, Provider: Cloudflare.Provider, Address: tc.typ + ".owned",
				Attributes: map[string]any{"id": tc.stateID, sc.Arg: tc.parent},
			}})
			if m := ix.Match(r); !m.Verified {
				t.Errorf("managed resource not verified: %+v", m)
			}
		})
	}
}

func TestAuditCloudflareDeleted(t *testing.T) {
	for _, typ := range []string{
		"cloudflare_zero_trust_tunnel_cloudflared",
		"cloudflare_zero_trust_tunnel_cloudflared_route",
		"cloudflare_zero_trust_tunnel_cloudflared_virtual_network",
		"cloudflare_zero_trust_tunnel_warp_connector",
	} {
		if cloudflareKeep(typ, map[string]any{"deleted_at": "2026-03-04T00:00:00Z"}) {
			t.Errorf("%s: retained deleted object", typ)
		}
		if !cloudflareKeep(typ, map[string]any{"deleted_at": nil, "status": "down"}) {
			t.Errorf("%s: dropped object without deletion timestamp", typ)
		}
	}
}

func TestAuditProxmoxLegacyClone(t *testing.T) {
	const typ = "proxmox_virtual_environment_cloned_vm"
	b := block{dsType: "proxmox_virtual_environment_vms", label: "all",
		listings: []listing{{resourceType: "proxmox_virtual_environment_vm"}}}
	raw := []byte(`{"resources":[{"mode":"data","type":"proxmox_virtual_environment_vms","name":"all",
		"instances":[{"attributes":{"vms":[{"vm_id":123,"node_name":"pve1"}]}}]}]}`)
	got, err := extract(mustState(t, raw), []block{b}, Proxmox, &schema{}, nil)
	if err != nil || len(got) != 1 {
		t.Fatalf("extract: len=%d err=%v", len(got), err)
	}
	proxmoxScope(got, map[string]map[string]any{"proxmox_virtual_environment_nodes": {"names": []any{"pve1"}}})
	for _, tc := range []struct {
		node                       string
		trusted, managed, verified bool
	}{
		{"pve1", false, true, false},
		{"pve1", true, true, true},
		{"elsewhere", true, false, false},
	} {
		ix := state.NewIndex()
		ix.Add([]state.Instance{{
			Type: typ, Provider: Proxmox.Provider, Address: typ + ".owned",
			Attributes: map[string]any{"id": json.Number("123"), "node_name": tc.node},
		}})
		got[0].Scope.Trusted = tc.trusted
		if m := ix.Match(got[0]); m.Managed != tc.managed || m.Verified != tc.verified {
			t.Errorf("node=%q trusted=%t: %+v", tc.node, tc.trusted, m)
		}
	}
}

// is_deleted = false is written only where the schema has the argument, and
// it is part of the block text (so of the listing fingerprint).
func TestFixedArgsRendered(t *testing.T) {
	typ := "cloudflare_zero_trust_tunnel_cloudflareds"
	with := &schema{DataSources: map[string]blockSchema{typ: {}}}
	bs := with.DataSources[typ]
	bs.Block.Attributes = map[string]attr{"is_deleted": {}}
	with.DataSources[typ] = bs
	without := &schema{DataSources: map[string]blockSchema{typ: {}}}
	for name, tc := range map[string]struct {
		s    *schema
		want bool
	}{"with": {with, true}, "without": {without, false}} {
		p := plan{schema: tc.s, fixed: Cloudflare.FixedArgs}
		p.listings = []listing{{resourceType: "cloudflare_zero_trust_tunnel_cloudflared"}}
		p.ds = map[string]string{"cloudflare_zero_trust_tunnel_cloudflared": typ}
		text := string(renderBlocks(p.blocks()))
		if got := strings.Contains(text, "is_deleted = false"); got != tc.want {
			t.Errorf("%s: is_deleted rendered = %t\n%s", name, got, text)
		}
	}
}
