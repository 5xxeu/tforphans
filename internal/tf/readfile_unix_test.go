//go:build unix

package tf

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A repository can hold a link to a FIFO or /dev/zero in place of a
// configuration file; reading it must fail at once instead of blocking or
// filling the memory.
func TestConfigFilesNotRegular(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	for name, target := range map[string]string{"fifo.tf": fifo, "zero.tf": "/dev/zero", "fifo.tf.json": fifo} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := ReadFile(filepath.Join(dir, "fifo.tf")); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("ReadFile(fifo) = %v", err)
		}
		if _, unread, _, err := FindRoots(dir, false); err != nil || len(unread) == 0 {
			t.Errorf("FindRoots: unread %v, error %v", unread, err)
		}
		if _, err := ConfigImports(dir); err == nil {
			t.Error("ConfigImports read a FIFO")
		}
		if _, err := ProviderSourceConfigs(dir); err == nil {
			t.Error("ProviderSourceConfigs read a FIFO")
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("reading a configuration that is not a regular file blocked")
	}
}
