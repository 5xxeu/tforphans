package cli

import (
	"testing"

	"github.com/5xxeu/tforphans/internal/tf"
)

func TestFailureCauses(t *testing.T) {
	got := failureCauses(map[string]int{tf.FailDenied: 360, tf.FailRejected: 18, tf.FailRetired: 18, tf.FailOther: 12})
	want := " (360 permission denied, 18 rejected, e.g. not on the plan, 18 API retired, 12 other)"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := failureCauses(map[string]int{tf.FailDenied: 3}); got != "" {
		t.Errorf("one cause is the whole count: %q", got)
	}
}

// A failure without a known category is counted with "other", not apart.
func TestFailureCausesUnknownCategory(t *testing.T) {
	got := failureCauses(map[string]int{tf.FailDenied: 2, tf.FailOther: 3, "": 4})
	if want := " (2 permission denied, 7 other)"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
