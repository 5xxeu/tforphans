package cli

import (
	"testing"

	"github.com/5xxeu/tforphans/internal/model"
)

// Duplicates that disagree on the import ID give the same result in either
// order, and the import block says that the sources differ.
func TestDedupeImportIDConflictOrder(t *testing.T) {
	a := model.Resource{Type: "t", Identity: map[string]any{"id": "x"}, ImportID: "z/x", Source: "one"}
	b := model.Resource{Type: "t", Identity: map[string]any{"id": "x"}, ImportID: "a/x", Source: "two"}
	for _, in := range [][]model.Resource{{a, b}, {b, a}} {
		out, _ := dedupeMembers(in)
		if len(out) != 1 || out[0].ImportID != "a/x" || out[0].ImportNote == "" {
			t.Errorf("%+v", out)
		}
	}
}
