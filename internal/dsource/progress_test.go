package dsource

import (
	"strings"
	"testing"
	"time"
)

func TestReadCounter(t *testing.T) {
	event := func(typ, action, addr string) string {
		return `{"type":"` + typ + `","hook":{"action":"` + action + `","resource":{"addr":"` + addr + `"}}}` + "\n"
	}
	out := event("apply_start", "read", `data.a.all[\"z1\"]`) +
		event("apply_start", "read", `data.a.all[\"z2\"]`) +
		event("apply_start", "read", "data.b.all") +
		event("apply_start", "create", "data.c.all") +
		"not json\n" +
		strings.Repeat("x", 2*maxEventLine) + "\n" +
		event("apply_complete", "read", `data.a.all[\"z1\"]`) +
		event("apply_complete", "read", "data.b.all")
	want := "2 reads done, 2 of 5 data sources started"
	for _, size := range []int{1, 7, len(out)} {
		c := newReadCounter()
		c.run(5)
		for rest := out; rest != ""; {
			n := min(size, len(rest))
			if got, err := c.Write([]byte(rest[:n])); got != n || err != nil {
				t.Fatalf("Write = %d, %v", got, err)
			}
			rest = rest[n:]
		}
		if got := c.status(); got != want {
			t.Errorf("chunks of %d: %q, want %q", size, got, want)
		}
	}
}

func TestReadCounterReport(t *testing.T) {
	lines := make(chan string, 1)
	c := newReadCounter()
	c.run(3)
	stop := c.report(time.Millisecond, func(s string) {
		select {
		case lines <- s:
		default:
		}
	})
	select {
	case got := <-lines:
		if got != "0 reads done, 0 of 3 data sources started" {
			t.Errorf("line: %q", got)
		}
	case <-time.After(10 * time.Second):
		t.Error("no status line")
	}
	stop()
	c.run(2)
	if got := c.status(); got != "pass 2: 0 reads done, 0 of 2 data sources started" {
		t.Errorf("second run: %q", got)
	}
}
