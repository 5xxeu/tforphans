package cliflag

import (
	"flag"
	"io"
	"strings"
	"testing"
)

func TestParseSuggestsNearestFlag(t *testing.T) {
	for _, c := range []struct{ arg, want string }{
		{"-strcit", "(did you mean -strict?)"},
		{"-state-root", "(did you mean -state-roots?)"},
		{"-zzzzzz", ""},
	} {
		fs := flag.NewFlagSet("x", flag.ContinueOnError)
		fs.Bool("strict", false, "")
		fs.String("state-roots", "", "")
		err := Parse(fs, []string{c.arg}, io.Discard, func(io.Writer) {})
		if err == nil || !strings.Contains(err.Error(), "not defined") {
			t.Fatalf("%s: %v", c.arg, err)
		}
		if c.want == "" && strings.Contains(err.Error(), "did you mean") || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.arg, err)
		}
	}
}
