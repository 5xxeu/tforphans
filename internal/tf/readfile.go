package tf

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclparse"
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
