package command

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/infrabay/peopleforce-cli/internal/registry"
)

// These tests pin what overrides.yaml protects when the spec is refreshed:
// behaviour the published spec omits, contradicts or makes unsafe.

type recorded struct{ method, path, query, contentType, body string }

func recordingServer(t *testing.T) (*httptest.Server, *recorded) {
	t.Helper()
	rec := &recorded{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*rec = recorded{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Content-Type"), string(b)}
		fmt.Fprint(w, `{"data":{"id":1}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func TestUndocumentedFiltersAreSent(t *testing.T) {
	srv, rec := recordingServer(t)
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"holidays", "list", "--starts-on", "2026-12-01", "--location-ids", "3", "--location-ids", "4"}, "location_ids[]=3&location_ids[]=4&starts_on=2026-12-01"},
		{[]string{"leave", "policies", "list", "--page", "2"}, "page=2"},
		{[]string{"employees", "list", "--include-fields", "github", "--created-at-gte", "1780272000"}, "created_at[gte]=1780272000&fields[]=github"},
	} {
		if _, stderr, code := runCLI(t, srv.URL, tt.args...); code != 0 {
			t.Fatalf("%v: exit = %d, stderr: %s", tt.args, code, stderr)
		}
		if rec.query != tt.want {
			t.Errorf("%v: query = %q, want %q", tt.args, rec.query, tt.want)
		}
	}
}

func TestCandidateResumeIsUploadedAsAFile(t *testing.T) {
	srv, rec := recordingServer(t)
	resume := filepath.Join(t.TempDir(), "cv.pdf")
	if err := os.WriteFile(resume, []byte("PDFDATA"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := runCLI(t, srv.URL, "recruitment", "candidates", "create",
		"--full-name", "Jane Doe", "--resume", "@"+resume, "--skills", "go", "--skills", "sql", "--tag-ids", "7")
	if code != 0 {
		t.Fatalf("exit = %d, stderr: %s", code, stderr)
	}
	if !strings.HasPrefix(rec.contentType, "multipart/form-data") {
		t.Errorf("content type = %q", rec.contentType)
	}
	if !strings.Contains(rec.body, `filename="cv.pdf"`) || !strings.Contains(rec.body, "PDFDATA") {
		t.Errorf("the resume was not sent as a file part:\n%s", rec.body)
	}
	if n := strings.Count(rec.body, `name="skills[]"`); n != 2 {
		t.Errorf("skills[] parts = %d, want 2", n)
	}
	if !strings.Contains(rec.body, `name="tag_ids[]"`) {
		t.Errorf("tag_ids[] part missing:\n%s", rec.body)
	}

	// The same lists under the plain names of the documented JSON body.
	_, stderr, code = runCLI(t, srv.URL, "recruitment", "candidates", "create",
		"--input", `{"full_name":"Jane Doe","skills":["go","sql"],"tag_ids":[1,2]}`)
	if code != 0 {
		t.Fatalf("--input: exit = %d, stderr: %s", code, stderr)
	}
	for _, name := range []string{`name="skills[]"`, `name="tag_ids[]"`} {
		if n := strings.Count(rec.body, name); n != 2 {
			t.Errorf("--input: %s parts = %d, want 2:\n%s", name, n, rec.body)
		}
	}
	if _, _, code := runCLI(t, srv.URL, "recruitment", "candidates", "create", "--full-name", "J", "--tag-ids", "abc"); code != 2 {
		t.Errorf("--tag-ids abc: exit = %d, want 2", code)
	}
}

// The spec lists termination_* and access among the writable employee fields.
// As plain flags of an update they would make a termination or a lockout look
// like any other edit. (--set and --input send them, with --yes: guard_test.go.)
func TestUpdatesHaveNoTerminationOrAccessFlags(t *testing.T) {
	for i := range registry.Ops {
		op := &registry.Ops[i]
		if op.Command == "" || op.Destructive || op.Method == "GET" {
			continue
		}
		for _, f := range op.Body {
			if strings.HasPrefix(f.Name, "termination_") || (f.Name == "access" && op.Method != "POST") {
				t.Errorf("%s exposes --%s without a destructive guard", op.Command, f.Flag)
			}
		}
	}
}

func TestFarReachingWritesNeedYes(t *testing.T) {
	srv, rec := recordingServer(t)
	for _, args := range [][]string{
		{"api", "call", "PATCH", "/employees/bulk", "--set", `data:=[{"id":1}]`},
		{"api", "call", "PATCH", "/employees/positions/bulk", "--set", `data:=[{"id":1}]`},
		{"api", "call", "PATCH", "/employees/salaries/bulk", "--set", `data:=[{"id":1}]`},
		{"webhooks", "create", "--name", "x", "--url", "https://example.com", "--event", "employee_update"},
		{"api", "call", "POST", "/webhooks", "--set", "name=x"},
	} {
		*rec = recorded{}
		if _, _, code := runCLI(t, srv.URL, args...); code != 2 || rec.method != "" {
			t.Errorf("%v without --yes: exit = %d, request sent = %v; want a usage error and no request", args, code, rec.method != "")
		}
		if _, stderr, code := runCLI(t, srv.URL, append(args, "--yes")...); code != 0 || rec.method == "" {
			t.Errorf("%v with --yes: exit = %d, request sent = %v, stderr: %s", args, code, rec.method != "", stderr)
		}
	}
}

// The spec documents bulk answers as {"records":{"count","data"},"errors":{...}}.
func TestBulkErrorsInTheDocumentedShapeFailTheCommand(t *testing.T) {
	for body, want := range map[string]int{
		`{"records":{"count":1,"data":[{"id":1}]},"errors":{"count":1,"data":[{"id":2}]}}`: 5,
		`{"records":{"count":1,"data":[{"id":1}]},"errors":{"count":0,"data":[]}}`:         0,
		`{"records":[{"id":1}],"errors":[{"id":2}]}`:                                       5,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) }))
		stdout, _, code := runCLI(t, srv.URL, "api", "call", "PATCH", "/employees/salaries/bulk", "--yes", "--set", "data:=[]", "--jq", ".data[0].id")
		srv.Close()
		if code != want || strings.TrimSpace(stdout) != "1" {
			t.Errorf("%s: exit = %d, want %d; stdout = %q", body, code, want, stdout)
		}
	}
}

func TestDescribeAcceptsAnyPlaceholderName(t *testing.T) {
	for _, path := range []string{"/employees/{id}", "/employees/{employee_id}", "/employees/42"} {
		stdout, stderr, code := runCLI(t, "", "api", "describe", "GET", path, "--jq", ".data.path", "--raw")
		if code != 0 || strings.TrimSpace(stdout) != "/employees/{id}" {
			t.Errorf("describe %s: exit = %d, stdout = %q, stderr = %s", path, code, stdout, stderr)
		}
	}
}
