package report

import (
	"encoding/hex"
	"reflect"
	"strings"
	"testing"
)

func TestListingInstances(t *testing.T) {
	var s Summary
	a := Listing{Source: "root-b", Address: `list.thing.all["Z1"]`, Provider: "registry.terraform.io/hashicorp/google-beta", Type: "thing", Complete: true, Fingerprint: "a"}
	b := a
	b.Address, b.Complete, b.Fingerprint = `list.thing.all["Z2"]`, false, "b"
	s.AddListing(b)
	s.AddListing(a)
	a.Provider = "hashicorp/google"
	b.Provider = a.Provider
	s.SortListings()
	if !reflect.DeepEqual(s.Listings, []Listing{a, b}) {
		t.Fatalf("instances merged: %+v", s.Listings)
	}
}

func TestListingFingerprint(t *testing.T) {
	base := ListingFingerprint("block text", `"Z1"`, "aws.other", "", "")
	decoded, err := hex.DecodeString(base)
	if err != nil || len(decoded) != 32 || base != ListingFingerprint("block text", `"Z1"`, "aws.other", "", "") {
		t.Fatalf("unstable sha256: %s", base)
	}
	for _, args := range [][5]string{
		{"block text ", `"Z1"`, "aws.other", "", ""},
		{"block text", `"Z2"`, "aws.other", "", ""},
		{"block text", `"Z1"`, "aws", "", ""},
		{"block text", `"Z1"`, "aws.other", "scan", ""},
		{"block text", `"Z1"`, "aws.other", "", "other"},
	} {
		if base == ListingFingerprint(args[0], args[1], args[2], args[3], args[4]) {
			t.Fatalf("configuration ignored: %v", args)
		}
	}
}

// FingerprintBase must give the fingerprints ListingFingerprint gives: they
// are stored in baselines.
func TestFingerprintBaseEqualsListingFingerprint(t *testing.T) {
	configs := []string{"", "list \"x\" \"y\" {\n  provider = aws\n}", "<tag> & \"quote\"   \x00 é世", strings.Repeat("a", 100000)}
	keys := []string{"", "project=prod", "k=<&>\"\\", " "}
	for _, c := range configs {
		b := NewFingerprintBase(c)
		for _, k := range keys {
			for _, ws := range []string{"", "prod"} {
				for _, scan := range []string{"", "cloudflare"} {
					if got, want := b.Sum(k, "aws", scan, ws), ListingFingerprint(c, k, "aws", scan, ws); got != want {
						t.Fatalf("config %.20q key %q scan %q workspace %q: %s != %s", c, k, scan, ws, got, want)
					}
				}
			}
		}
	}
}
