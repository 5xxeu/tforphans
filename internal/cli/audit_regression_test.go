package cli

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditExplicitEmptyTree(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("empty", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("valid.tfstate", []byte(`{"version":4,"resources":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const live = `printf '%s\n' '{"type":"vault_policy","identity":{"id":"ci"},"import_id":"ci"}' '{"done":true}'`
	const none = `printf '%s\n' '{"done":true}'`
	for _, tc := range []struct {
		name string
		args []string
		code int
		want bool
	}{
		{"strict", []string{"-state-roots", "empty", "-plugin", none}, exitError, false},
		{"adopt", []string{"adopt", "-state-roots", "empty", "-plugin", live}, exitError, false},
		{"partial", []string{"adopt", "-state-roots", "empty", "-state", "valid.tfstate", "-plugin", live}, exitError, false},
		{"valid", []string{"adopt", "-state", "valid.tfstate", "-plugin", live}, exitOK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, diag bytes.Buffer
			args := append(tc.args, "-no-config", "-no-query", "-strict")
			code := run(context.Background(), args, &out, &diag)
			if code != tc.code || strings.Contains(out.String(), "import {") != tc.want {
				t.Errorf("exit %d, want %d\n%s\n%s", code, tc.code, out.String(), diag.String())
			}
		})
	}
}

func TestAuditVaultMountShape(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not in PATH")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("VAULT_MODE", "")
	t.Setenv("VAULT_ADDR", "https://vault.example.com:8200")
	for _, value := range []string{`{}`, `null`, `{"type":""}`} {
		s := strings.Replace(fakeVault, `"approle/":{"type":"approle"}`, `"approle/":`+value, 1)
		if s == fakeVault {
			t.Fatal("fakeVault fixture changed")
		}
		if err := os.WriteFile(filepath.Join(dir, "vault"), []byte(s), 0o755); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("sh", "../../examples/plugins/vault.sh").Output()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(out, []byte(`"error"`)) {
			t.Errorf("no error record for malformed mount %s: %s", value, out)
		}
	}
}

func TestAuditJunosAmbiguousConfig(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not in PATH")
	}
	for _, doc := range []string{
		`{"rpc-error":{"error-severity":"error"},"configuration":{}}`,
		`{"configuration":{"interfaces":{"interface":{"name":"ge-0/0/0","description":"core"}},"interfaces":{}}}`,
	} {
		cmd := exec.Command("python3", "../../examples/plugins/junos.py", "-")
		cmd.Stdin = strings.NewReader(doc)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(out, []byte(`"error"`)) {
			t.Errorf("no error record for ambiguous document: %s", out)
		}
	}
}

func TestEmptyTreeReasonCode(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("empty", 0o700); err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	run(context.Background(), []string{"-state-roots", "empty", "-no-config", "-no-query", "-format", "json", "-plugin", `printf '%s\n' '{"done":true}'`}, &out, &diag)
	if !strings.Contains(out.String(), `"reason_code": "no_roots_found"`) {
		t.Fatalf("no reason_code in report:\n%s\n%s", out.String(), diag.String())
	}
}
