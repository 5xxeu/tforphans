package cli

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/5xxeu/tforphans/internal/report"
	"github.com/5xxeu/tforphans/internal/state"
)

func TestTerraformVersionProblem(t *testing.T) {
	o := &options{}
	o.src.terraformBin = "tf\x1b[31m"
	for _, c := range []struct {
		err       error
		msg, fix  string
		notInText string
	}{
		{exec.ErrNotFound, "Terraform binary not found", "-terraform", "\x1b"},
		{fs.ErrPermission, "not executable", "permissions", "\x1b"},
		{context.DeadlineExceeded, "did not finish in time", "-source-timeout", "\x1b"},
		{errors.New("missing terraform_version"), "printed no version", "-terraform", "\x1b"},
		{errors.New("exit status 1: GET https://user:password@host/f?token=secret"), "could not read the Terraform version", "-terraform", "password"},
	} {
		msg, fix := terraformVersionProblem(o, c.err)
		if !strings.Contains(msg, c.msg) || !strings.Contains(fix, c.fix) || strings.Contains(msg+fix, c.notInText) {
			t.Errorf("%v: %q, %q", c.err, msg, fix)
		}
	}
}

func TestDoctorWithoutConfiguration(t *testing.T) {
	t.Chdir(t.TempDir())
	code, stdout, stderr := runReportTest(t, "doctor", "-no-config")
	if code != exitOrphans || stderr != "" || !strings.Contains(stdout, "Result: BLOCKED") || !strings.Contains(stdout, "tforphans init") {
		t.Errorf("exit %d\nstdout %q\nstderr %q", code, stdout, stderr)
	}
	code, stdout, _ = runReportTest(t, "doctor", "-no-config", "-format", "json")
	if code != exitOrphans || !strings.Contains(stdout, `"id": "roots"`) && !strings.Contains(stdout, `"id":"roots"`) {
		t.Errorf("json: exit %d\n%s", code, stdout)
	}
}

func TestFormatAndIgnoreErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	if _, err := parseFlags([]string{"-no-config", "-format", "xml"}, &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "use text, json or summary") {
		t.Errorf("-format: %v", err)
	}
	if err := os.WriteFile("bad.ignore", []byte("# c\ntype a.b=c\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := loadIgnore(context.Background(), ignoreOptions{path: "bad.ignore"})
	if err == nil || !strings.Contains(err.Error(), "bad.ignore") || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("ignore error: %v", err)
	}
	if got := state.Redact("s3://user:secret@b/k"); strings.Contains(got, "secret") || !strings.Contains(got, "s3://BUCKET/KEY") {
		t.Errorf("Redact: %q", got)
	}
	if got := state.Redact("https://a b/%zz"); got != "<invalid https URL>" {
		t.Errorf("Redact: %q", got)
	}
}

func TestFailSourceCategory(t *testing.T) {
	var sum report.Summary
	failSource(&sum, "infra", errors.New("googleapi: Error 403: Required permission, forbidden"))
	failSource(&sum, "plugin1", errors.New("exit status 3"))
	if len(sum.FailedSources) != 2 || sum.FailedSources[0].Category != "permission denied" || sum.FailedSources[1].Category != "other" {
		t.Errorf("%+v", sum.FailedSources)
	}
}

func TestDoctorBlockedKeepsArguments(t *testing.T) {
	t.Chdir(t.TempDir())
	_, stdout, _ := runReportTest(t, "doctor", "-no-config", "-terraform", "/tools/terraform", "gone")
	if !strings.Contains(stdout, "/tools/terraform") {
		t.Errorf("the next command lost -terraform:\n%s", stdout)
	}
}

func TestDoctorBlockedKeepsOfflineAndAuth(t *testing.T) {
	t.Chdir(t.TempDir())
	_, stdout, _ := runReportTest(t, "doctor", "-no-config", "-offline", "-check-auth", "gone")
	if !strings.Contains(stdout, "doctor -offline -check-auth") {
		t.Errorf("the check again command lost the flags:\n%s", stdout)
	}
}

func TestUnknownFormatNamesOnlyAllowedValues(t *testing.T) {
	t.Chdir(t.TempDir())
	_, err := parseFlags([]string{"doctor", "-no-config", "-format", "xml"}, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "use text or json") || strings.Contains(err.Error(), "summary") {
		t.Errorf("doctor: %v", err)
	}
	_, err = parseFlags([]string{"-no-config", "-format", "xml"}, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "text, json or summary") {
		t.Errorf("audit: %v", err)
	}
}

func TestTerraformVersionProblemQuotesBinary(t *testing.T) {
	o := &options{}
	o.src.terraformBin = "/opt/My Tools/terraform"
	_, fix := terraformVersionProblem(o, errors.New("exit status 1"))
	if !strings.Contains(fix, "'/opt/My Tools/terraform' version -json") {
		t.Errorf("fix: %q", fix)
	}
}
