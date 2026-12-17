package dsource

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/5xxeu/tforphans/internal/report"
	"github.com/5xxeu/tforphans/internal/tf"
)

// scanListings records successful state instances and failed data reads.
// Recovery restrictions remain in the text of the block that finally ran.
func scanListings(a Adapter, blocks, all []block, instances map[string][]string, failures []tf.Failure, scope map[string][]string) []report.Listing {
	var out []report.Listing
	seen := map[[2]string]bool{}
	// The text of a block, and the part of its fingerprint that does not
	// depend on the instance, are computed once per block: a block over
	// many parents has one instance each.
	type rendered struct {
		text string
		base *report.FingerprintBase
	}
	cache := map[[2]int]*rendered{}
	add := func(id [2]int, b block, address, key, typ string, complete bool) {
		if b.hidden {
			return
		}
		k := [2]string{address, typ}
		if seen[k] {
			return
		}
		seen[k] = true
		for _, f := range failures {
			if f.Type == typ && (f.Address == address || f.Address == b.addr()) {
				complete = false
			}
		}
		r := cache[id]
		if r == nil {
			text := strings.TrimSpace(string(renderBlocks([]block{b})))
			r = &rendered{text, report.NewFingerprintBase(text)}
			cache[id] = r
		}
		scopeKey, _ := json.Marshal(struct {
			Instance string              `json:"instance"`
			Scope    map[string][]string `json:"scope"`
		}{key, scope})
		var confirmed map[string]string
		if b.scope != nil && key != "" {
			confirmed = map[string]string{b.scope.Arg: b.scopeID(key)}
		}
		provider, _, _ := strings.Cut(b.dsType, "_")
		out = append(out, report.Listing{Source: "-scan " + a.Name, Address: address,
			Provider: a.Provider, Type: typ, Complete: complete, Scope: confirmed,
			Fingerprint: r.base.Sum(string(scopeKey), provider, a.Name, "")})
	}
	for bi, b := range blocks {
		for _, key := range instances[b.addr()] {
			for _, l := range b.listings {
				address := b.addr()
				if b.scope != nil {
					address += "[" + strconv.Quote(key) + "]"
				}
				add([2]int{0, bi}, b, address, key, l.resourceType, true)
			}
		}
	}
	for _, f := range failures {
		if strings.HasPrefix(f.Message, "parent ") {
			continue
		}
		address, rawKey, _ := strings.Cut(f.Address, "[")
		key, _ := strconv.Unquote(strings.TrimSuffix(rawKey, "]"))
		for bi, b := range all {
			if b.addr() == address {
				for _, l := range b.listings {
					if l.resourceType == f.Type {
						add([2]int{1, bi}, b, f.Address, key, l.resourceType, false)
					}
				}
			}
		}
	}
	return out
}
