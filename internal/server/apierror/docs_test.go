package apierror

import (
	"os"
	"regexp"
	"strconv"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestDocumentedTable holds the table of docs/errors.md, the contract clients
// read, to the codes and the statuses of the server: the same codes, in the
// order pkg/domain declares them, each with its status.
func TestDocumentedTable(t *testing.T) {
	const path = "../../../docs/errors.md"
	doc, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rows := regexp.MustCompile("(?m)^\\| `([a-z_]+)` \\| (\\d{3}) \\| (.+) \\|$").FindAllStringSubmatch(string(doc), -1)
	codes := domain.ErrorCodes()
	if len(rows) != len(codes) {
		t.Errorf("%s has %d codes, the server %d", path, len(rows), len(codes))
	}
	for i := range min(len(rows), len(codes)) {
		if rows[i][1] != codes[i] || rows[i][2] != strconv.Itoa(Status(codes[i])) {
			t.Errorf("row %d of %s is %s with %s; want %s with %d", i+1, path, rows[i][1], rows[i][2], codes[i], Status(codes[i]))
		}
	}
}
