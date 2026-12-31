package dsource

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// statusInterval is how often a running scan says how far it is; a variable
// so that tests can shorten it.
var statusInterval = 30 * time.Second

// maxEventLine bounds the part of a `terraform apply -json` line kept while
// it is incomplete; read events are far shorter.
const maxEventLine = 64 << 10

// readCounter counts data source reads in the output of
// `terraform apply -json` as it arrives.
type readCounter struct {
	mu      sync.Mutex
	pass    int // terraform runs so far: blocks that failed are read again without them
	total   int // data sources of the run
	line    []byte
	skip    bool            // the current line is longer than maxEventLine
	done    int             // finished reads (one per for_each instance)
	sources map[string]bool // data sources with a started read
}

func newReadCounter() *readCounter {
	return &readCounter{sources: map[string]bool{}}
}

// run starts counting another terraform run over total data sources.
func (c *readCounter) run(total int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pass++
	c.total, c.done, c.line, c.skip = total, 0, nil, false
	c.sources = map[string]bool{}
}

// Write never fails: the output is read for the run itself, too.
func (c *readCounter) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		part, rest, found := bytes.Cut(p, []byte("\n"))
		if !c.skip && len(c.line)+len(part) <= maxEventLine {
			c.line = append(c.line, part...)
		} else {
			c.skip = true
		}
		if found {
			if !c.skip {
				c.event(c.line)
			}
			c.line, c.skip = c.line[:0], false
		}
		p = rest
	}
	return n, nil
}

func (c *readCounter) event(line []byte) {
	var e struct {
		Type string `json:"type"`
		Hook struct {
			Action   string `json:"action"`
			Resource struct {
				Addr string `json:"addr"`
			} `json:"resource"`
		} `json:"hook"`
	}
	if json.Unmarshal(line, &e) != nil || e.Hook.Action != "read" {
		return
	}
	switch e.Type {
	case "apply_start":
		addr, _, _ := strings.Cut(e.Hook.Resource.Addr, "[")
		c.sources[addr] = true
	case "apply_complete":
		c.done++
	}
}

// status describes the reads of the current run. Their number is not known
// ahead: a data source read per zone or account has as many as the parent
// listing returns.
func (c *readCounter) status() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	line := fmt.Sprintf("%d reads done, %d of %d data sources started", c.done, len(c.sources), c.total)
	if c.pass > 1 {
		line = fmt.Sprintf("pass %d: %s", c.pass, line)
	}
	return line
}

// report calls say with the status every interval until stop, which returns
// only after the last call has.
func (c *readCounter) report(interval time.Duration, say func(string)) (stop func()) {
	quit, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			select {
			case <-quit:
				return
			case <-tick.C:
				say(c.status())
			}
		}
	}()
	return func() {
		close(quit)
		<-ended
	}
}
