package report

import (
	"fmt"
	"io"
	"strconv"
	"testing"

	"github.com/5xxeu/tforphans/internal/model"
)

func TestAuditCloudflareScopeRename(t *testing.T) {
	old := model.Resource{
		Type: "cloudflare_workers_script", Source: "-scan cloudflare",
		ProviderSource: "registry.terraform.io/cloudflare/cloudflare",
		ListAddress:    `data.cloudflare_workers_scripts.by_account_id["A"]`,
		Identity:       map[string]any{"account_id": "A", "id": "api"},
		ScopeName:      "account staging",
	}
	s := Summary{Listings: []Listing{{
		Source: old.Source, Address: old.ListAddress, Type: old.Type, Provider: old.ProviderSource,
		Scope: map[string]string{"account_id": "A"}, Fingerprint: "same", Complete: true,
	}}}
	now := old
	now.ScopeName = "account platform"
	_, b := Compare([]model.Resource{old}, []model.Resource{now}, s, s)
	if b.Known != 1 || b.Resolved != 0 || b.New != 0 || b.Unverified != 0 {
		t.Errorf("same IDs after label change: %+v", b)
	}
	now.Identity = map[string]any{"account_id": "B", "id": "api"}
	now.ScopeName = old.ScopeName
	now.ListAddress = `data.cloudflare_workers_scripts.by_account_id["B"]`
	s2 := Summary{Listings: []Listing{{
		Source: now.Source, Address: now.ListAddress, Type: now.Type, Provider: now.ProviderSource,
		Scope: map[string]string{"account_id": "B"}, Fingerprint: "different", Complete: true,
	}}}
	_, b = Compare([]model.Resource{old}, []model.Resource{now}, s, s2)
	if b.Known != 0 || b.New != 1 || b.Unverified != 1 {
		t.Errorf("different accounts sharing a label: %+v", b)
	}
}

func TestAuditDiffDuplicateOrigins(t *testing.T) {
	// B reported the orphan. Both roots now see it, but only the
	// uncertain representative from A survived deduplication in JSON.
	r := model.Resource{
		Type: "fake_thing", Source: "root-b", ProviderSource: "registry.terraform.io/example/fake",
		ListAddress: "list.fake_thing.all", Identity: map[string]any{"account_id": "A", "id": "one"},
	}
	l := Listing{
		Source: r.Source, Address: r.ListAddress, Type: r.Type, Provider: r.ProviderSource,
		Scope: map[string]string{"account_id": "A"}, Fingerprint: "same", Complete: true,
	}
	old := Snapshot{Orphans: []model.Resource{r}, Summary: Summary{Listings: []Listing{l}}}
	a := l
	a.Source = "root-a"
	r.Source = a.Source
	now := Snapshot{
		Uncertain: []Uncertain{{Resource: r, StateAddress: "fake_thing.owned"}},
		Summary:   Summary{Listings: []Listing{a, l}},
	}
	d := CompareSnapshots(old, now)
	if len(d.Resolved) != 0 || len(d.Unverified) != 1 {
		t.Errorf("uncertain object reported resolved: %+v", d)
	}
}

func BenchmarkAuditImportSameBase(b *testing.B) {
	for _, n := range []int{100, 1000, 1750} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			rows := make([]model.Resource, n)
			for i := range rows {
				rows[i] = model.Resource{Type: "cloudflare_dns_record", DisplayName: "api.example.org", ImportID: "Z/" + strconv.Itoa(i)}
			}
			b.ReportAllocs()
			for b.Loop() {
				if written, err := Import(io.Discard, rows, nil); err != nil || written != n {
					b.Fatalf("written=%d err=%v", written, err)
				}
			}
		})
	}
}
