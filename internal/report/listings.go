package report

import (
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	"github.com/5xxeu/tforphans/internal/model"
)

// Listing records one listing instance that actually started.
type Listing struct {
	Source      string            `json:"source"`
	Address     string            `json:"address"`
	Provider    string            `json:"provider"`
	Type        string            `json:"type"`
	Complete    bool              `json:"complete"`
	Fingerprint string            `json:"fingerprint"`
	Scope       map[string]string `json:"scope,omitempty"`
	// TypeFiltered: -types or -exclude-types left the type's objects out
	// of this run's results. The listing ran, but it says nothing of them,
	// which only the run itself knew (diff reads it back).
	TypeFiltered bool `json:"type_filtered,omitempty"`
}

// ListingFingerprint hashes the configuration as written, without evaluating
// variables, locals, data sources or the provider configuration body.
func ListingFingerprint(config, key, provider, scan, workspace string) string {
	fields := map[string]string{
		"configuration": config, "instance_key": key,
		"provider": provider, "scan": scan,
	}
	if workspace != "" {
		fields["workspace"] = workspace
	}
	data, _ := json.Marshal(fields)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// FingerprintBase is ListingFingerprint with the configuration fixed: the
// instances of one list block share it, and hashing a large configuration
// once per instance costs the square of the number of instances. Sum gives
// exactly what ListingFingerprint gives (the JSON keys are sorted, and
// "configuration" comes first), so stored baselines stay valid.
type FingerprintBase struct{ state []byte }

// NewFingerprintBase hashes the shared part of the fingerprints of config.
func NewFingerprintBase(config string) *FingerprintBase {
	c, _ := json.Marshal(config)
	h := sha256.New()
	h.Write([]byte(`{"configuration":`))
	h.Write(c)
	h.Write([]byte(`,`))
	state, _ := h.(encoding.BinaryMarshaler).MarshalBinary()
	return &FingerprintBase{state}
}

// Sum is ListingFingerprint(config, key, provider, scan, workspace).
func (b *FingerprintBase) Sum(key, provider, scan, workspace string) string {
	h := sha256.New()
	if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(b.state); err != nil {
		panic("fingerprint: " + err.Error()) // the state was made by NewFingerprintBase
	}
	field := func(name, v string) {
		j, _ := json.Marshal(v)
		h.Write([]byte(`"` + name + `":`))
		h.Write(j)
	}
	field("instance_key", key)
	h.Write([]byte(`,`))
	field("provider", provider)
	h.Write([]byte(`,`))
	field("scan", scan)
	if workspace != "" {
		h.Write([]byte(`,`))
		field("workspace", workspace)
	}
	h.Write([]byte(`}`))
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Summary) AddListing(l Listing) {
	if l.Provider != "" {
		l.Provider = model.ProviderFamily(l.Provider)
	}
	s.Listings = append(s.Listings, l)
}

func (s *Summary) SortListings() {
	slices.SortFunc(s.Listings, func(a, b Listing) int {
		if c := strings.Compare(a.Source, b.Source); c != 0 {
			return c
		}
		if c := strings.Compare(a.Address, b.Address); c != 0 {
			return c
		}
		return strings.Compare(a.Type, b.Type)
	})
}
