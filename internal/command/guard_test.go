package command

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/infrabay/peopleforce-cli/internal/httpx"
	"github.com/infrabay/peopleforce-cli/internal/registry"
)

// wantGuarded runs args without --yes, which must send nothing and name what,
// then with --yes and with --dry-run, which must both pass.
func wantGuarded(t *testing.T, url string, rec *recorded, what string, args ...string) {
	t.Helper()
	*rec = recorded{}
	if _, stderr, code := runCLI(t, url, args...); code != ExitUsage || rec.method != "" || !strings.Contains(stderr, "--yes") || !strings.Contains(stderr, what) {
		t.Errorf("%v without --yes: exit = %d, sent %+v, want exit 2, no request and %q in stderr: %s", args, code, *rec, what, stderr)
	}
	if _, stderr, code := runCLI(t, url, append(args[:len(args):len(args)], "--dry-run")...); code != 0 || rec.method != "" {
		t.Errorf("%v with --dry-run: exit = %d, sent %+v, stderr: %s", args, code, *rec, stderr)
	}
	if _, stderr, code := runCLI(t, url, append(args[:len(args):len(args)], "--yes")...); code != 0 || rec.method == "" {
		t.Errorf("%v with --yes: exit = %d, sent %+v, stderr: %s", args, code, *rec, stderr)
	}
}

// An update that sets termination_* terminates the person, and access can lock
// them out. No way of sending these fields may skip --yes.
func TestTerminationAndAccessFieldsNeedYes(t *testing.T) {
	srv, rec := recordingServer(t)
	op, _ := registry.V3.Find("PUT", "/employees/{id}")
	want := []string{"access", "termination_comment", "termination_effective_date",
		"termination_eligible_for_rehire", "termination_reason_id", "termination_type_id"}
	if !reflect.DeepEqual(op.GuardedFields, want) {
		t.Fatalf("guarded fields = %q, want %q", op.GuardedFields, want)
	}
	for _, field := range want {
		wantGuarded(t, srv.URL, rec, field, "employees", "update", "1", "--set", field+"=x")
	}

	const field = "termination_effective_date"
	file := filepath.Join(t.TempDir(), "body.json")
	if err := os.WriteFile(file, []byte(`{"termination_effective_date":"2026-01-01"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"employees", "update", "1", "--input", `{"termination_effective_date":"2026-01-01"}`},
		{"employees", "update", "1", "--input", "@" + file},
		{"employees", "update", "1", "--set", field + ":=null"},
		{"employees", "update", "1", "--set", "employee." + field + "=2026-01-01"},
		{"employees", "update", "1", "--middle-name", "M", "--set", field + "=2026-01-01"},
		{"api", "call", "PUT", "/employees/1", "--set", field + "=2026-01-01"},
		{"api", "call", "put", "employees/1.json", "--set", field + "=2026-01-01"},
		{"api", "call", "PUT", "//%65mployees/1", "--set", field + "=2026-01-01"},
		{"api", "call", "PUT", "/employees/1", "--input", `{"a":[{"termination_effective_date":"2026-01-01"}]}`},
		{"api", "call", "PUT", "/employees/1?termination_effective_date=2026-01-01"},
		{"api", "call", "PUT", "/employees/1?a=1&termination%5Feffective_date=2026-01-01"},
		{"api", "call", "PUT", "/employees/1?employee[termination_effective_date]=2026-01-01"},
		{"api", "call", "PUT", "/employees/1?a=1;termination_effective_date=2026-01-01"},
	} {
		wantGuarded(t, srv.URL, rec, field, args...)
	}

	// The registry reads %2F as a separator, and so as another operation, while
	// the API's router may take the whole segment for the employee ID.
	for _, path := range []string{"/employees/1%2Fupdate_avatar", "/employees/1%2fcompensations%2f5", "/employees/1%5Cx"} {
		wantGuarded(t, srv.URL, rec, "encoded slash", "api", "call", "PUT", path, "--set", field+"=2026-01-01")
	}

	// The same in the ID of a curated command.
	for _, id := range []string{"1/other", `1\other`} {
		wantGuarded(t, srv.URL, rec, "encoded slash", "employees", "update", id, "--middle-name", "M")
	}

	// Rails routes PATCH to the same action, but the spec does not list it.
	wantGuarded(t, srv.URL, rec, "not a known API v3 operation", "api", "call", "PATCH", "/employees/1", "--set", field+"=2026-01-01")
}

// These lose data that the name of the operation does not mention.
func TestWritesThatDropDataNeedYes(t *testing.T) {
	srv, rec := recordingServer(t)
	wantGuarded(t, srv.URL, rec, "field_histories", "api", "call", "POST", "/employees/1/field_histories",
		"--set", "internal_name=x", "--set", "effective_on=2026-01-01", "--set", "value=y")
	wantGuarded(t, srv.URL, rec, "country_code", "api", "call", "PATCH", "/legal_entities/1", "--set", "country_code=DE")
	if _, stderr, code := runCLI(t, srv.URL, "api", "call", "PATCH", "/legal_entities/1", "--set", "city=Kyiv"); code != 0 {
		t.Errorf("ordinary legal entity update: exit = %d, stderr: %s", code, stderr)
	}

	env := map[string]string{"V4_API_KEY": "k", "V4_API_URL": srv.URL}
	*rec = recorded{}
	if _, stderr, code := runEnv(t, env, "", "v4", "api", "call", "PATCH", "/legal_entities/1", "--set", "country_code=DE"); code != ExitUsage || rec.method != "" {
		t.Errorf("v4 country change without --yes: exit = %d, sent %+v, stderr: %s", code, *rec, stderr)
	}
}

// Both can let a person sign in to PeopleForce.
func TestGivingAccessNeedsYes(t *testing.T) {
	srv, rec := recordingServer(t)
	person := []string{"employees", "create", "--set", "first_name=J", "--set", "last_name=D", "--set", "email=j@example.com"}
	for _, args := range [][]string{
		append(person[:len(person):len(person)], "--access"),
		append(person[:len(person):len(person)], "--set", "access:=true"),
		{"employees", "create", "--input", `{"first_name":"J","last_name":"D","access":true}`},
		{"api", "call", "POST", "/employees", "--set", "access:=true"},
	} {
		wantGuarded(t, srv.URL, rec, "sets access", args...)
	}
	wantGuarded(t, srv.URL, rec, "is destructive", "employees", "activate", "1")
	wantGuarded(t, srv.URL, rec, "is destructive", "api", "call", "POST", "/employees/1/activate")

	t.Setenv("PEOPLEFORCE_V4_API_KEY", "k")
	wantGuarded(t, srv.URL, rec, "is destructive", "v4", "api", "call", "POST", "/people/1/activate")
}

func TestOrdinaryUpdatesNeedNoYes(t *testing.T) {
	srv, rec := recordingServer(t)
	for _, args := range [][]string{
		{"employees", "update", "1", "--set", "middle_name=termination_reason_id"},
		{"employees", "update", "1", "--middle-name", "access"},
		{"employees", "create", "--set", "first_name=J", "--set", "last_name=D", "--set", "email=j@example.com"},
		{"api", "call", "PUT", "/employees/1?note=termination_reason_id", "--set", "middle_name=M"},
		{"api", "call", "PUT", "/teams/1", "--set", "access=x"},
	} {
		*rec = recorded{}
		if _, stderr, code := runCLI(t, srv.URL, args...); code != 0 || rec.method == "" {
			t.Errorf("%v: exit = %d, sent %+v, stderr: %s", args, code, *rec, stderr)
		}
	}
}

func TestBulkUpdateNeedsYesForTheWholeBatch(t *testing.T) {
	srv, rec := recordingServer(t)
	batch := `[{"id":1,"set":{"middle_name":"M"}},
		{"id":2,"set":{"termination_effective_date":"2026-01-01"}},
		{"id":3,"set":{"access":false,"termination_effective_date":"2026-01-01"}}]`
	args := []string{"employees", "bulk-update", "--input", batch}
	// The ordinary first record must not go out before the refusal.
	wantGuarded(t, srv.URL, rec, "employees 2, 3 sets termination_effective_date, access, so it requires", args...)

	*rec = recorded{}
	if _, stderr, code := runCLI(t, srv.URL, "employees", "bulk-update", "--input", `{"id":1,"set":{"middle_name":"M"}}`); code != 0 || rec.method != "PUT" {
		t.Errorf("ordinary batch: exit = %d, sent %+v, stderr: %s", code, *rec, stderr)
	}
}

func TestHelpAndDescribeNameTheGuardedFields(t *testing.T) {
	for _, args := range [][]string{
		{"employees", "update", "--help"},
		{"api", "describe", "PUT", "/employees/{id}"},
	} {
		if stdout, _, _ := runCLI(t, "", args...); !strings.Contains(stdout, "termination_effective_date") {
			t.Errorf("%v does not name termination_effective_date: %s", args, stdout)
		}
	}
}

// A write the registry cannot place may be a termination in disguise: another
// API version, or a base URL that stops short of the version.
func TestAPICallGuardsWritesItCannotPlace(t *testing.T) {
	srv, rec := recordingServer(t)
	for _, tt := range []struct{ base, path string }{
		{"/api/v4", "/people/1/terminate"},
		{"/api/v4", "/people/1/terminate.json"},
		{"", "/api/v4/people/1/terminate"},
		{"", "/api/public/v3/employees/1/terminate"},
		{"/api", "/public/v3/employees/1/terminate"},
		{"/api/public", "/v3/employees/1/terminate"},
		{"/api/public/v3", "/employees/1/%2574erminate"},
	} {
		wantGuarded(t, srv.URL+tt.base, rec, "not a known API v3 operation", "api", "call", "POST", tt.path)
	}

	// Known ordinary writes and unknown reads stay free.
	for _, args := range [][]string{
		{"api", "call", "POST", "/departments", "--set", "name=x"},
		{"api", "call", "GET", "/not/in/the/spec"},
		{"api", "call", "OPTIONS", "/not/in/the/spec"},
	} {
		if _, stderr, code := runCLI(t, srv.URL, args...); code != 0 {
			t.Errorf("%v: exit = %d, stderr: %s", args, code, stderr)
		}
	}
}

// The path is appended to the base URL, so a query or a fragment in it would
// replace the path the guard has checked.
func TestAPIURLWithQueryOrFragmentIsRefused(t *testing.T) {
	srv, rec := recordingServer(t)
	for _, end := range []string{"?x=", "#"} {
		bad := srv.URL + "/employees/1/terminate" + end
		for _, args := range [][]string{
			{"departments", "create", "--name", "x"},
			{"api", "call", "POST", "/departments"},
			{"api", "call", "POST", "/departments", "--dry-run"},
		} {
			if _, stderr, code := runCLI(t, bad, args...); code != ExitUsage || !strings.Contains(stderr, "must not contain ? or #") {
				t.Errorf("flag %q, %v: exit = %d, want 2; stderr: %s", bad, args, code, stderr)
			}
			t.Setenv("PEOPLEFORCE_API_URL", bad)
			if _, stderr, code := runCLI(t, "", append(args, "--api-key", "k")...); code != ExitUsage || !strings.Contains(stderr, "must not contain ? or #") {
				t.Errorf("environment %q, %v: exit = %d, want 2; stderr: %s", bad, args, code, stderr)
			}
			t.Setenv("PEOPLEFORCE_API_URL", "")
		}
	}
	if rec.method != "" {
		t.Errorf("a request was sent: %+v", *rec)
	}
}

func TestProfileURLWithQueryIsRefused(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) (string, string, int) {
		t.Helper()
		t.Setenv("PEOPLEFORCE_API_KEY", "")
		t.Setenv("PEOPLEFORCE_API_URL", "")
		t.Setenv("XDG_CONFIG_HOME", dir)
		root, app := NewRoot()
		var out, errBuf bytes.Buffer
		app.Stdout, app.Stderr = &out, &errBuf
		root.SetArgs(args)
		return out.String(), errBuf.String(), CodeFor(root.Execute())
	}
	path := filepath.Join(dir, "peopleforce", "config.toml")

	// Neither login nor its preview may bless a URL that no command accepts.
	for _, extra := range [][]string{nil, {"--dry-run"}} {
		args := append([]string{"auth", "login", "--api-key", "k", "--api-url", "https://example.com/v3?x="}, extra...)
		if _, _, code := run(args...); code != ExitUsage {
			t.Errorf("%v: exit = %d, want 2", args, code)
		}
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("login saved the refused URL")
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("[profiles.default]\napi_key = 'k'\napi_url = 'https://example.com/v3?x='\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The preview must not show production instead of the refused URL.
	for _, extra := range [][]string{nil, {"--dry-run"}} {
		args := append([]string{"departments", "create", "--name", "x"}, extra...)
		if stdout, _, code := run(args...); code != ExitUsage || stdout != "" {
			t.Errorf("%v: exit = %d, stdout = %q, want exit 2 and no preview", args, code, stdout)
		}
	}
}

// A redirected write was answered, so it is no network failure, and a batch
// goes on after it. The query of the target can carry a token.
func TestRedirectedWriteReportsItsStatus(t *testing.T) {
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Method+" "+r.URL.Path)
		if r.URL.Path == "/employees/2" || r.URL.Path == "/departments" {
			http.Redirect(w, r, "/employees/9/terminate?token=secret", http.StatusTemporaryRedirect)
			return
		}
		fmt.Fprint(w, `{"data":{"id":1}}`)
	}))
	defer srv.Close()

	_, stderr, code := runCLI(t, srv.URL, "departments", "create", "--name", "x")
	if code != ExitValidation || !strings.Contains(stderr, `"status": 307`) || !strings.Contains(stderr, "/employees/9/terminate") || strings.Contains(stderr, "secret") {
		t.Errorf("exit = %d, want 5 with the status and the target without its query; stderr: %s", code, stderr)
	}

	stdout, _, code := runCLI(t, srv.URL, "employees", "bulk-update", "--input",
		`[{"id":1,"set":{"middle_name":"A"}},{"id":2,"set":{"middle_name":"B"}},{"id":3,"set":{"middle_name":"C"}}]`)
	if code != ExitValidation || strings.Count(stdout, `"ok":true`) != 2 || !strings.Contains(stdout, `"status":307`) {
		t.Errorf("bulk: exit = %d, want 5, two records applied and one 307; stdout: %s", code, stdout)
	}
	if got, want := strings.Join(sent, ","), "POST /departments,PUT /employees/1,PUT /employees/2,PUT /employees/3"; got != want {
		t.Errorf("sent %s, want %s", got, want)
	}
}

func TestRedirectMessageNamesTheTargetWithoutSecrets(t *testing.T) {
	for _, tt := range []struct {
		status         int
		location, want string
	}{
		{308, "https://other.example?token=secret", "redirected the request to https://other.example (HTTP 308)"},
		{307, "https://me:secret@other.example/a#secret", "redirected the request to https://other.example/a (HTTP 307)"},
		{307, "https:me:secret@other.example", "unexpected API response (HTTP 307)"},
		{304, "https://other.example/a", "unexpected API response (HTTP 304)"},
	} {
		e := (&App{api: &apiV3}).classifyResponse(&httpx.Response{Status: tt.status, Header: http.Header{"Location": {tt.location}}})
		if !strings.Contains(e.Message, tt.want) || strings.Contains(e.Message, "secret") {
			t.Errorf("HTTP %d to %s: message = %q, want %q and no secret", tt.status, tt.location, e.Message, tt.want)
		}
	}
}

func TestGuardedFieldWithBracketsIsFoundInAQuery(t *testing.T) {
	op := &registry.Op{GuardedFields: []string{"ids[]"}}
	if got := guardedFieldsIn(op, "/things?ids%5B%5D=1", nil); len(got) != 1 {
		t.Errorf("guarded fields = %q, want ids[]", got)
	}
}

func TestTraceIsRefused(t *testing.T) {
	srv, rec := recordingServer(t)
	if _, stderr, code := runCLI(t, srv.URL, "api", "call", "trace", "/employees", "--yes"); code != ExitUsage || rec.method != "" || !strings.Contains(stderr, "TRACE is not supported") {
		t.Errorf("exit = %d, sent %+v, stderr: %s", code, *rec, stderr)
	}
}
