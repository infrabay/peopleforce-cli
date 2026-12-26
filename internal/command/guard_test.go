package command

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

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
	op, _ := registry.Find("PUT", "/employees/{id}")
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

	// Rails routes PATCH to the same action, but the spec does not list it.
	wantGuarded(t, srv.URL, rec, "not a known API operation", "api", "call", "PATCH", "/employees/1", "--set", field+"=2026-01-01")
}

func TestOrdinaryUpdatesNeedNoYes(t *testing.T) {
	srv, rec := recordingServer(t)
	for _, args := range [][]string{
		{"employees", "update", "1", "--set", "middle_name=termination_reason_id"},
		{"employees", "update", "1", "--middle-name", "access"},
		{"employees", "create", "--set", "first_name=J", "--set", "last_name=D", "--set", "email=j@example.com", "--set", "access:=true"},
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
	wantGuarded(t, srv.URL, rec, "employees 2, 3 (sets termination_effective_date, access)", args...)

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
		wantGuarded(t, srv.URL+tt.base, rec, "not a known API operation", "api", "call", "POST", tt.path)
	}

	// Known ordinary writes and unknown reads stay free.
	for _, args := range [][]string{
		{"api", "call", "POST", "/departments", "--set", "name=x"},
		{"api", "call", "GET", "/not/in/the/spec"},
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
