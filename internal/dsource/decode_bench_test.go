package dsource

import (
	"encoding/json"
	"fmt"
	"testing"
)

// syntheticState builds the state of a read with zones parents and per-zone
// records of a DNS-like list (about 12 attributes each).
func syntheticState(zones, records int) []byte {
	type inst struct {
		IndexKey   any            `json:"index_key,omitempty"`
		Attributes map[string]any `json:"attributes"`
	}
	type res struct {
		Mode      string `json:"mode"`
		Type      string `json:"type"`
		Name      string `json:"name"`
		Instances []inst `json:"instances"`
	}
	var parents []any
	var insts []inst
	for z := range zones {
		id := fmt.Sprintf("zone%06d", z)
		parents = append(parents, map[string]any{"id": id, "name": id + ".example.com"})
		var items []any
		for r := range records {
			items = append(items, map[string]any{
				"id": fmt.Sprintf("rec%d-%d", z, r), "zone_id": id, "name": fmt.Sprintf("host%d.%s.example.com", r, id),
				"type": "A", "content": "192.0.2.1", "ttl": 300, "proxied": false, "comment": "managed elsewhere",
				"tags": []any{"a", "b"}, "created_on": "2026-01-01T00:00:00Z", "modified_on": "2026-01-01T00:00:00Z",
				"settings": map[string]any{"ipv4_only": false, "ipv6_only": false},
			})
		}
		insts = append(insts, inst{IndexKey: id, Attributes: map[string]any{"zone_id": id, "result": items, "max_items": 100000}})
	}
	st := map[string]any{"version": 4, "resources": []res{
		{Mode: "data", Type: "cloudflare_zones", Name: "all", Instances: []inst{{Attributes: map[string]any{"result": parents}}}},
		{Mode: "data", Type: "cloudflare_dns_records", Name: "all", Instances: insts},
	}}
	b, err := json.Marshal(st)
	if err != nil {
		panic(err)
	}
	return b
}

// BenchmarkDecodePasses measures the steps after reading a data source state
// (before: each decoded the state on its own, 6x the cost of one decode).
func BenchmarkDecodePasses(b *testing.B) {
	for _, size := range []struct{ zones, records int }{{20, 500}, {100, 1000}} {
		data := syntheticState(size.zones, size.records)
		name := fmt.Sprintf("%dMB", len(data)>>20)
		b.Run(name+"/read-path", func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				st, err := decodeDataState(data)
				if err != nil {
					b.Fatal(err)
				}
				instanceKeys(st)
				parentNames(st)
				_, _ = truncated(st, nil, Adapter{})
				_, _ = extract(st, nil, Adapter{}, nil, nil)
				_, _ = contextAttrs(st, nil)
			}
		})
	}
}
