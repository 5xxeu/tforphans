package state

import (
	"testing"

	"github.com/5xxeu/tforphans/internal/model"
)

func TestAuditExplicitStateShape(t *testing.T) {
	for _, tc := range []struct {
		doc string
		ok  bool
	}{
		{`{"version":4,"resources":[]}`, true},
		{`{"version":4}`, false},
		{`{"version":4,"resources":null}`, false},
		{`{"version":4,"resources":[{"mode":"managed","type":"fake_thing","name":"owned"}]}`, false},
	} {
		_, err := ParseExplicit([]byte(tc.doc), "explicit.tfstate")
		if (err == nil) != tc.ok {
			t.Errorf("%s: valid=%t, want %t", tc.doc, err == nil, tc.ok)
		}
	}
	if _, err := ParseSnapshot(nil, "new-root"); err != nil {
		t.Errorf("empty pull from a new root: %v", err)
	}
}

// A policy test for an empty secondary location. A known conflict must
// remain a rejection, and an unknown location must never verify ownership.
func TestAuditEmptyStateLocation(t *testing.T) {
	for _, tc := range []struct {
		live, stored      string
		managed, verified bool
	}{
		{"p", "p", true, true},
		{"p", "q", false, false},
		{"", "p", true, false},
		{"p", "", true, false},
	} {
		ix := NewIndex()
		ix.Add([]Instance{{
			Type: "fake_thing", Address: "fake_thing.owned",
			Attributes: map[string]any{"name": "example", "project": tc.stored},
		}})
		r := model.Resource{
			Type: "fake_thing", RequiredKeys: []string{"name"},
			Identity: map[string]any{"name": "example", "project": tc.live},
		}
		if m := ix.Match(r); m.Managed != tc.managed || m.Verified != tc.verified {
			t.Errorf("live=%q state=%q: %+v", tc.live, tc.stored, m)
		}
	}
}
