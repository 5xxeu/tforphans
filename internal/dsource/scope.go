package dsource

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/5xxeu/tforphans/internal/model"
	"github.com/5xxeu/tforphans/internal/tf"
)

// dataState is the part of a data source state the scope helpers read.
type dataState struct {
	Resources []struct {
		Mode      string `json:"mode"`
		Type      string `json:"type"`
		Name      string `json:"name"`
		Instances []struct {
			Attributes map[string]any `json:"attributes"`
		} `json:"instances"`
	} `json:"resources"`
}

func decodeDataState(stateData []byte) (*dataState, error) {
	var st dataState
	if err := model.DecodeJSON(stateData, &st); err != nil {
		return nil, fmt.Errorf("decode data source state: %w", err)
	}
	return &st, nil
}

// parentIDs returns the IDs a parent block listed (its for_each keys),
// only those with an ID or name in only when it is set.
func parentIDs(stateData []byte, addr string, only []string) ([]string, error) {
	st, err := decodeDataState(stateData)
	if err != nil {
		return nil, err
	}
	return st.parentIDs(addr, only), nil
}

func (st *dataState) parentIDs(addr string, only []string) []string {
	var want map[string]bool
	if len(only) > 0 {
		want = make(map[string]bool, len(only))
		for _, v := range only {
			want[v] = true
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, r := range st.Resources {
		if r.Mode != "data" || "data."+r.Type+"."+r.Name != addr {
			continue
		}
		for _, in := range r.Instances {
			for _, it := range listItems(in.Attributes, ListSpec{Items: "result"}) {
				id, _ := it["id"].(string)
				name, _ := it["name"].(string)
				if id == "" || seen[id] || want != nil && !want[id] && (name == "" || !want[name]) {
					continue
				}
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

// unknownScopes reports -scan-scope values that name no parent the scan
// read: a typo would otherwise look like a zone without objects. The state
// is decoded once, however many zones are named.
func unknownScopes(stateData []byte, blocks []block, a Adapter, limit map[string][]string) ([]tf.Failure, error) {
	var out []tf.Failure
	var st *dataState
	for _, sc := range a.Scopes {
		vals := limit[sc.Arg]
		addr := "data." + sc.Parent + ".all"
		if len(vals) == 0 || !slices.ContainsFunc(blocks, func(b block) bool { return b.addr() == addr }) {
			continue
		}
		if st == nil {
			var err error
			if st, err = decodeDataState(stateData); err != nil {
				return nil, err
			}
		}
		// One pass for all names: ids and names that were listed.
		all := st.parentIDs(addr, nil)
		known := map[string]bool{}
		for _, r := range st.Resources {
			if r.Mode != "data" || "data."+r.Type+"."+r.Name != addr {
				continue
			}
			for _, in := range r.Instances {
				for _, it := range listItems(in.Attributes, ListSpec{Items: "result"}) {
					if id, _ := it["id"].(string); id != "" {
						known[id] = true
						if name, _ := it["name"].(string); name != "" {
							known[name] = true
						}
					}
				}
			}
		}
		for _, v := range vals {
			if !known[v] {
				out = append(out, tf.Failure{Address: "-scan-scope " + sc.Arg + "=" + v, Type: strings.TrimSuffix(sc.Parent, "s"),
					Message: fmt.Sprintf("not found: no %s with this ID or name among the %d %s listed", strings.TrimSuffix(sc.Arg, "_id"), len(all), addr)})
			}
		}
	}
	return out, nil
}

// parentNames returns the names of the parents (zones, accounts) by ID, by
// parent block address.
func parentNames(stateData []byte) (map[string]map[string]string, error) {
	names := map[string]map[string]string{}
	if stateData == nil {
		return names, nil
	}
	var st struct {
		Resources []struct {
			Mode      string `json:"mode"`
			Type      string `json:"type"`
			Name      string `json:"name"`
			Instances []struct {
				Attributes map[string]any `json:"attributes"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err := model.DecodeJSON(stateData, &st); err != nil {
		return nil, fmt.Errorf("decode data source state: %w", err)
	}
	for _, r := range st.Resources {
		addr := "data." + r.Type + "." + r.Name
		if r.Mode != "data" || r.Name != "all" {
			continue
		}
		for _, in := range r.Instances {
			for _, it := range listItems(in.Attributes, ListSpec{Items: "result"}) {
				id, _ := it["id"].(string)
				name, _ := it["name"].(string)
				if id != "" {
					if names[addr] == nil {
						names[addr] = map[string]string{}
					}
					names[addr][id] = name
				}
			}
		}
	}
	return names, nil
}

// failureScopes names the scope of failures of one instance of a scoped
// block (one zone); a failure of a whole block concerns every scope.
func failureScopes(failed []tf.Failure, all []block, names map[string]map[string]string) {
	byAddr := map[string]block{}
	for _, b := range all {
		byAddr[b.addr()] = b
	}
	for i := range failed {
		f := &failed[i]
		addr, key, ok := strings.Cut(f.Address, "[")
		b, known := byAddr[addr]
		// A hidden block reads one scope only to tell objects of the other
		// apart (see block.hidden): its failure concerns every scope.
		if !ok || !known || b.scope == nil || b.hidden {
			continue
		}
		if id, err := strconv.Unquote(strings.TrimSuffix(key, "]")); err == nil {
			id = b.scopeID(id)
			f.Scope = scopeLabel(b.scope, id, names[b.parent][id])
		}
	}
}

// scopeLabel names a parent for people: "zone example.com", or the ID
// when the parent has no name.
func scopeLabel(sc *Scope, id, name string) string {
	if name == "" {
		name = id
	}
	return strings.TrimSuffix(sc.Arg, "_id") + " " + name
}

// limitScope applies -scan-scope: blocks iterating over a limited scope
// read only the parents given, and a scope given with no values is not read
// at all (its types are reported as skipped).
func limitScope(blocks []block, limit map[string][]string) ([]block, []tf.Skip) {
	if len(limit) == 0 {
		return blocks, nil
	}
	scopes := map[string]int{} // data source -> scoped blocks
	for _, b := range blocks {
		if b.scope != nil {
			scopes[b.dsType]++
		}
	}
	var out []block
	var skipped []tf.Skip
	for _, b := range blocks {
		if b.scope != nil {
			if vals, ok := limit[b.scope.Arg]; ok {
				if len(vals) == 0 && scopes[b.dsType] > 1 {
					// The other scope's listing may return these objects
					// too; reading them lets collapse drop those.
					b.hidden = true
					out = append(out, b)
					continue
				}
				if len(vals) == 0 {
					for _, l := range b.listings {
						skipped = append(skipped, tf.Skip{ReasonDetails: model.Reason("scope_excluded"), Type: l.resourceType, Reason: "-scan-scope names no " + b.scope.Arg, Excluded: true})
					}
					continue
				}
				b.only = vals
			}
		}
		out = append(out, b)
	}
	return out, skipped
}
