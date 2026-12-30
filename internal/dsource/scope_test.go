package dsource

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func zonesState(n int) []byte {
	items := make([]map[string]any, n)
	for i := range items {
		items[i] = map[string]any{"id": fmt.Sprintf("id%d", i), "name": fmt.Sprintf("zone%d.example", i)}
	}
	st := map[string]any{"resources": []any{map[string]any{
		"mode": "data", "type": "cloudflare_zones", "name": "all",
		"instances": []any{map[string]any{"attributes": map[string]any{"result": items}}},
	}}}
	data, _ := json.Marshal(st)
	return data
}

// -scan-scope values are looked up by ID or name, whatever their number;
// a value that names no parent is reported, and the state is read once.
func TestUnknownScopes(t *testing.T) {
	a := Adapter{Scopes: []Scope{{Arg: "zone_id", Parent: "cloudflare_zones"}}}
	blocks := []block{{dsType: "cloudflare_zones", label: "all"}}
	got, err := unknownScopes(mustState(t, zonesState(3)), blocks, a, map[string][]string{"zone_id": {"id1", "zone2.example", "typo", ""}})
	if err != nil || len(got) != 2 || got[0].Address != "-scan-scope zone_id=typo" || got[1].Address != "-scan-scope zone_id=" {
		t.Fatalf("got %+v, %v", got, err)
	}
	const n = 20000
	vals := make([]string, n)
	for i := range vals {
		vals[i] = fmt.Sprintf("id%d", i)
	}
	start := time.Now()
	got, err = unknownScopes(mustState(t, zonesState(n)), blocks, a, map[string][]string{"zone_id": vals})
	if err != nil || len(got) != 0 {
		t.Fatalf("got %d failures, %v", len(got), err)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("took %s", took)
	}
}

// mustState decodes a data source state for the steps that take the document.
func mustState(t testing.TB, raw []byte) *dataState {
	t.Helper()
	st, err := decodeDataState(raw)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestDecodeDataStateEmpty(t *testing.T) {
	if st, err := decodeDataState(nil); err != nil || len(st.Resources) != 0 {
		t.Fatalf("nil (no read ran): %v, %v", st, err)
	}
	if _, err := decodeDataState([]byte{}); err == nil {
		t.Fatal("a state file that was read but is empty must be an error")
	}
}

func TestReadStateEmptyFileIsNotNil(t *testing.T) {
	p := filepath.Join(t.TempDir(), "terraform.tfstate")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := readState(p, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeDataState(data); err == nil {
		t.Fatalf("an empty state file (%#v) was accepted", data)
	}
}
