package tf

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
	"github.com/hashicorp/terraform-config-inspect/tfconfig"
)

// maxFileSize bounds a configuration file read from the repository under
// audit: it is read before -timeout applies, so a link to /dev/zero must not
// fill the memory.
const maxFileSize = 16 << 20

// ReadFile reads a regular file of at most maxFileSize bytes. A FIFO or a
// device (possibly behind a symbolic link) would block or never end, and
// repositories can hold such links.
func ReadFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFileSize {
		return nil, fmt.Errorf("%s: larger than %d bytes", path, maxFileSize)
	}
	return data, nil
}

// ParseFile is the parser's ParseHCLFile (ParseJSONFile for a name ending in
// .json) through ReadFile.
func ParseFile(p *hclparse.Parser, path string) (*hcl.File, hcl.Diagnostics) {
	src, err := ReadFile(path)
	if err != nil {
		return nil, hcl.Diagnostics{{Severity: hcl.DiagError, Summary: "Failed to read file", Detail: fmt.Sprintf("The configuration file %q could not be read: %v", path, err)}}
	}
	if strings.HasSuffix(path, ".json") {
		return p.ParseJSON(src, path)
	}
	return p.ParseHCL(src, path)
}

// loadModule is tfconfig.LoadModule after a look at the configuration files:
// the library reads them without a size limit and without a check of their
// type, so a link to /dev/zero or a FIFO in a repository would block it.
func loadModule(dir string) (*tfconfig.Module, tfconfig.Diagnostics) {
	entries, err := os.ReadDir(dir)
	if err == nil {
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || IgnoredFile(name) || !strings.HasSuffix(name, ".tf") && !strings.HasSuffix(name, ".tf.json") {
				continue
			}
			info, err := os.Stat(filepath.Join(dir, name))
			if err != nil {
				continue // the library reports it
			}
			if !info.Mode().IsRegular() || info.Size() > maxFileSize {
				return nil, tfconfig.Diagnostics{{Severity: tfconfig.DiagError, Summary: "Cannot read configuration file", Detail: fmt.Sprintf("%s is not a regular file of at most %d bytes", filepath.Join(dir, name), maxFileSize)}}
			}
		}
	}
	return tfconfig.LoadModule(dir)
}
