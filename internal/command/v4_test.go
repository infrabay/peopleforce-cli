package command

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/infrabay/peopleforce-cli/internal/httpx"
	"github.com/infrabay/peopleforce-cli/internal/registry"
)

// runEnv executes the command tree with exactly the given PEOPLEFORCE_*
// variables and config file. No key or URL is added.
func runEnv(t *testing.T, env map[string]string, config string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	for _, name := range []string{"API_KEY", "API_URL", "PROFILE", "V4_API_KEY", "V4_API_URL"} {
		t.Setenv("PEOPLEFORCE_"+name, env[name])
	}
	if config != "" {
		writeConfig(t, dir, config)
	}
	return execute(args...)
}

func writeConfig(t *testing.T, dir, config string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "peopleforce"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "peopleforce", "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
}

func execute(args ...string) (stdout, stderr string, code int) {
	root, app := NewRoot()
	var out, errBuf bytes.Buffer
	app.Stdout, app.Stderr = &out, &errBuf
	root.SetOut(&out)
	root.SetErr(&errBuf)
	root.SetArgs(args)
	err := root.Execute()
	if err != nil {
		PrintError(&errBuf, err, app.JSONErrors())
	}
	return out.String(), errBuf.String(), CodeFor(err)
}

// keyServer records "METHOD target key" of every request.
func keyServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *[]string) {
	t.Helper()
	var log []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log = append(log, r.Method+" "+r.RequestURI+" "+r.Header.Get("X-API-KEY"))
		if handler == nil {
			fmt.Fprint(w, `{"data":[{"id":1}],"metadata":{"page":1,"per_page":50,"total_pages":1,"total_count":1}}`)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &log
}

func TestV4AndV3CredentialsNeverMix(t *testing.T) {
	srv, log := keyServer(t, nil)
	env := map[string]string{"API_KEY": "company", "API_URL": srv.URL + "/v3", "V4_API_KEY": "service", "V4_API_URL": srv.URL + "/v4"}
	file := fmt.Sprintf("[profiles.default]\napi_key = 'company'\napi_url = '%[1]s/v3'\nv4_api_key = 'service'\nv4_api_url = '%[1]s/v4'\n", srv.URL)
	for name, run := range map[string]func(args ...string) (string, string, int){
		"environment": func(args ...string) (string, string, int) { return runEnv(t, env, "", args...) },
		"config":      func(args ...string) (string, string, int) { return runEnv(t, nil, file, args...) },
	} {
		for _, tt := range []struct {
			args []string
			want string
		}{
			{[]string{"departments", "list"}, "GET /v3/departments company"},
			{[]string{"v4", "departments", "list"}, "GET /v4/departments service"},
			{[]string{"api", "call", "GET", "/departments"}, "GET /v3/departments company"},
			{[]string{"v4", "api", "call", "GET", "/departments"}, "GET /v4/departments service"},
			{[]string{"v4", "departments", "list", "--api-key", "flag"}, "GET /v4/departments flag"},
			{[]string{"--api-key", "flag", "v4", "departments", "list"}, "GET /v4/departments flag"},
		} {
			*log = nil
			if _, stderr, code := run(tt.args...); code != 0 {
				t.Fatalf("%s %v: exit = %d, stderr: %s", name, tt.args, code, stderr)
			}
			if len(*log) != 1 || (*log)[0] != tt.want {
				t.Errorf("%s %v: sent %q, want %q", name, tt.args, *log, tt.want)
			}
		}
	}
}

func TestV4KeyIsNoFallbackForV3NorTheReverse(t *testing.T) {
	srv, log := keyServer(t, nil)
	urls := map[string]string{"API_URL": srv.URL, "V4_API_URL": srv.URL}

	urls["API_KEY"] = "company"
	for _, args := range [][]string{{"v4", "people", "list"}, {"v4", "auth", "status"}, {"v4", "api", "call", "GET", "/people"}} {
		_, stderr, code := runEnv(t, urls, "", args...)
		if code != ExitAuth || !strings.Contains(stderr, "PEOPLEFORCE_V4_API_KEY") {
			t.Errorf("%v with a v3 key only: exit = %d, stderr: %s", args, code, stderr)
		}
	}

	urls["API_KEY"], urls["V4_API_KEY"] = "", "service"
	for _, args := range [][]string{{"employees", "list"}, {"auth", "status"}} {
		_, stderr, code := runEnv(t, urls, "", args...)
		if code != ExitAuth || !strings.Contains(stderr, "use the `peopleforce v4` commands") {
			t.Errorf("%v with a v4 key only: exit = %d, stderr: %s", args, code, stderr)
		}
	}
	if len(*log) != 0 {
		t.Errorf("requests were sent: %q", *log)
	}
}

// A setup that points v3 at a mock must not let v4 commands reach production,
// and a preview must not pretend they would.
func TestV4RefusesWhenOnlyTheV3URLIsOverridden(t *testing.T) {
	const mock = "http://127.0.0.1:1"
	for name, tt := range map[string]struct {
		env    map[string]string
		config string
		args   []string
	}{
		"environment":     {env: map[string]string{"API_URL": mock}},
		"profile":         {config: "[profiles.default]\napi_url = '" + mock + "'\n"},
		"missing profile": {env: map[string]string{"API_URL": mock}, args: []string{"--profile", "typo"}},
		"broken config":   {config: "[profiles.default\n"},
	} {
		for _, cmd := range [][]string{
			{"v4", "people", "list"},
			{"v4", "people", "list", "--dry-run"},
			{"v4", "api", "call", "POST", "/people", "--dry-run"},
			{"v4", "api", "call", "POST", "/people"},
			{"v4", "auth", "status"},
		} {
			env := map[string]string{"V4_API_KEY": "service"}
			for k, v := range tt.env {
				env[k] = v
			}
			args := append(append([]string{}, cmd...), tt.args...)
			stdout, stderr, code := runEnv(t, env, tt.config, args...)
			if code != ExitUsage {
				t.Errorf("%s %v: exit = %d, want 2; stderr: %s", name, args, code, stderr)
			}
			if strings.Contains(stdout, "app.peopleforce.io") {
				t.Errorf("%s %v names the production API: %s", name, args, stdout)
			}
		}
	}

	// Any v4 URL lifts the refusal.
	v4URL := "https://v4.example.test"
	for name, tt := range map[string]struct {
		env    map[string]string
		config string
		args   []string
	}{
		"flag":    {args: []string{"--api-url", v4URL}},
		"env":     {env: map[string]string{"V4_API_URL": v4URL}},
		"profile": {config: "[profiles.default]\nv4_api_url = '" + v4URL + "'\n"},
	} {
		env := map[string]string{"API_URL": mock}
		for k, v := range tt.env {
			env[k] = v
		}
		stdout, stderr, code := runEnv(t, env, tt.config, append([]string{"v4", "people", "list", "--dry-run"}, tt.args...)...)
		if code != 0 || !strings.Contains(stdout, v4URL+"/people") {
			t.Errorf("%s: exit = %d, stdout = %s, stderr = %s", name, code, stdout, stderr)
		}
	}

	stdout, _, code := runEnv(t, nil, "", "v4", "people", "list", "--dry-run")
	if code != 0 || !strings.Contains(stdout, httpx.DefaultBaseURLV4+"/people") {
		t.Errorf("default: exit = %d, stdout = %s", code, stdout)
	}
	if httpx.DefaultBaseURLV4 != registry.InfoV4.BaseURL {
		t.Errorf("default v4 URL %s differs from the spec's %s", httpx.DefaultBaseURLV4, registry.InfoV4.BaseURL)
	}
}

func TestV4AuthLoginKeepsTheV3Key(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	for _, name := range []string{"API_KEY", "API_URL", "PROFILE", "V4_API_KEY", "V4_API_URL"} {
		t.Setenv("PEOPLEFORCE_"+name, "")
	}
	for _, args := range [][]string{
		{"auth", "login", "--api-key", "company"},
		{"v4", "auth", "login", "--api-key", "service", "--api-url", "https://v4.example.test"},
		{"auth", "login", "--api-key", "company2"},
	} {
		if _, stderr, code := execute(args...); code != 0 {
			t.Fatalf("%v: exit = %d, stderr: %s", args, code, stderr)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "peopleforce", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`api_key = "company2"`, `v4_api_key = "service"`, `v4_api_url = "https://v4.example.test"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("config lacks %s:\n%s", want, raw)
		}
	}
	if strings.Contains(string(raw), "\n  api_url") {
		t.Errorf("v4 login wrote the v3 URL:\n%s", raw)
	}
}

func TestV4AuthStatusReportsVisiblePeople(t *testing.T) {
	const deps = `{"data":[{"id":1}],"metadata":{"page":1,"per_page":1,"total_pages":1,"total_count":1}}`
	for name, tt := range map[string]struct {
		departments, people int
		body                string
		visible             any
		count               any
		code                int
		stderr              string
	}{
		"sees people":    {200, 200, `{"data":[{"id":1}],"metadata":{"page":1,"per_page":1,"total_pages":7,"total_count":7}}`, true, 7.0, 0, ""},
		"no role":        {200, 200, `{"data":[],"metadata":{"page":1,"per_page":1,"total_pages":0,"total_count":0}}`, false, 0.0, 0, "attach a role"},
		"people refused": {200, 403, `{"status":"forbidden","message":"no"}`, false, nil, 0, "attach a role"},
		"people broken":  {200, 500, `{}`, nil, nil, 0, ""},
		"people no list": {200, 200, `<html>`, nil, nil, 0, ""},
		"bad key":        {401, 401, `{"status":"unauthorized","message":"Invalid credentials provided."}`, nil, nil, 3, "only an enabled service account key"},
		"wrong URL":      {404, 404, `{}`, nil, nil, 4, "check the v4 API URL"},
	} {
		t.Run(name, func(t *testing.T) {
			srv, log := keyServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/departments" {
					w.WriteHeader(tt.departments)
					fmt.Fprint(w, deps)
					return
				}
				w.WriteHeader(tt.people)
				fmt.Fprint(w, tt.body)
			})
			env := map[string]string{"V4_API_KEY": "service", "V4_API_URL": srv.URL}
			stdout, stderr, code := runEnv(t, env, "", "v4", "auth", "status", "--max-retries", "0")
			if code != tt.code || !strings.Contains(stderr, tt.stderr) {
				t.Errorf("exit = %d, want %d; stderr: %s", code, tt.code, stderr)
			}
			var got struct{ Data map[string]any }
			if err := json.Unmarshal([]byte(stdout), &got); err != nil {
				t.Fatalf("%v: %s", err, stdout)
			}
			if got.Data["authenticated"] != (tt.departments == 200) ||
				got.Data["people_visible"] != tt.visible || got.Data["people_count"] != tt.count {
				t.Errorf("status = %v", got.Data)
			}
			if _, failed := got.Data["people_error"]; failed != (tt.visible == nil && tt.departments == 200) {
				t.Errorf("people_error = %v", got.Data["people_error"])
			}
			if (*log)[0] != "GET /departments?per_page=1 service" {
				t.Errorf("probe = %q", (*log)[0])
			}
		})
	}
}

// A proxy or a login page answers 200 to any key, and may repeat the key.
func TestAuthStatusNeedsAJSONAnswer(t *testing.T) {
	for _, body := range []string{"<html>", "you sent X-API-KEY: topsecret", "", " \n"} {
		srv, log := keyServer(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) })
		proxy := strings.Replace(srv.URL, "http://", "http://user:proxypass@", 1)
		env := map[string]string{"API_KEY": "topsecret", "API_URL": proxy, "V4_API_KEY": "topsecret", "V4_API_URL": proxy}
		for _, args := range [][]string{{"auth", "status"}, {"v4", "auth", "status"}} {
			*log = nil
			stdout, stderr, code := runEnv(t, env, "", args...)
			if code != ExitServer || !strings.Contains(stdout, `"authenticated": false`) || !strings.Contains(stderr, "not JSON") || len(*log) != 1 {
				t.Errorf("%v, body %q: exit = %d, want 7 after one request; sent %q\n%s%s", args, body, code, *log, stdout, stderr)
			}
			if strings.Contains(stderr, "proxypass") {
				t.Errorf("%v, body %q: the error shows the password of the URL: %s", args, body, stderr)
			}
			if strings.Contains(stdout+stderr, "topsecret") {
				t.Errorf("%v, body %q: the key was printed\n%s%s", args, body, stdout, stderr)
			}
		}
	}
}

func TestV4ArrayFiltersAreRepeatedWithBrackets(t *testing.T) {
	srv, log := keyServer(t, nil)
	env := map[string]string{"V4_API_KEY": "k", "V4_API_URL": srv.URL}
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"people", "list", "--ids", "5", "--ids", "7", "--created-at-gte", "2026-01-01T00:00:00+02:00"},
			"GET /people?ids[]=5&ids[]=7&created_at[gte]=2026-01-01T00%3A00%3A00%2B02%3A00 k"},
		{[]string{"leave", "requests", "list", "--employee-ids", "5", "--states", "pending"}, "GET /leave_requests?employee_ids[]=5&states[]=pending k"},
	} {
		*log = nil
		if _, stderr, code := runEnv(t, env, "", append([]string{"v4"}, tt.args...)...); code != 0 {
			t.Fatalf("%v: exit = %d, stderr: %s", tt.args, code, stderr)
		}
		if (*log)[0] != tt.want {
			t.Errorf("%v: sent %q, want %q", tt.args, (*log)[0], tt.want)
		}
	}
	if _, _, code := runEnv(t, env, "", "v4", "people", "list", "--ids", "x"); code != ExitUsage {
		t.Errorf("--ids x: exit = %d, want 2", code)
	}
}

// pagedServer serves three v4 pages; page failAt answers 500.
func pagedServer(t *testing.T, failAt int) (*httptest.Server, *[]string) {
	return keyServer(t, func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page == failAt {
			w.WriteHeader(500)
			return
		}
		fmt.Fprintf(w, `{"data":[{"id":%d}],"metadata":{"page":%d,"per_page":1,"total_pages":3,"total_count":3}}`, page, page)
	})
}

type listOutput struct {
	Data []struct{ ID int }
	Meta map[string]any
}

func parseList(t *testing.T, stdout string) listOutput {
	t.Helper()
	var out listOutput
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("%v: %s", err, stdout)
	}
	return out
}

func TestV4AllFollowsTotalPages(t *testing.T) {
	for _, args := range [][]string{
		{"v4", "people", "list", "--status", "active", "--per-page", "1", "--all"},
		{"v4", "api", "call", "GET", "/people?per_page=1&status=active", "--all"},
	} {
		srv, log := pagedServer(t, 0)
		env := map[string]string{"V4_API_KEY": "k", "V4_API_URL": srv.URL}
		stdout, stderr, code := runEnv(t, env, "", args...)
		if code != 0 {
			t.Fatalf("%v: exit = %d, stderr: %s", args, code, stderr)
		}
		got := parseList(t, stdout)
		if len(got.Data) != 3 || got.Meta["pages"] != 3.0 || got.Meta["count"] != 3.0 || got.Meta["truncated"] != nil {
			t.Errorf("%v: %s", args, stdout)
		}
		// Every page repeats the filters: page 2 of another page size holds
		// other people.
		for i, sent := range *log {
			if want := fmt.Sprintf("GET /people?per_page=1&status=active&page=%d k", i+1); sent != want {
				t.Errorf("%v: request %d = %q, want %q", args, i+1, sent, want)
			}
		}
		if len(*log) != 3 {
			t.Errorf("%v: sent %q", args, *log)
		}
	}
}

func TestV4AllTruncationContract(t *testing.T) {
	for _, tt := range []struct {
		args []string
		hint string
	}{
		{[]string{"v4", "people", "list", "--per-page", "1", "--all"}, "re-run the same command with --all --page 2"},
		{[]string{"v4", "api", "call", "GET", "/people?per_page=1", "--all"}, "--all --page 2"},
	} {
		srv, _ := pagedServer(t, 2)
		env := map[string]string{"V4_API_KEY": "k", "V4_API_URL": srv.URL}
		stdout, stderr, code := runEnv(t, env, "", append(tt.args, "--max-retries", "0")...)
		got := parseList(t, stdout)
		if code != ExitServer || len(got.Data) != 1 || got.Meta["truncated"] != true || got.Meta["next_page"] != 2.0 {
			t.Errorf("%v: exit = %d, stdout: %s", tt.args, code, stdout)
		}
		if !strings.Contains(stderr, tt.hint) {
			t.Errorf("%v: stderr lacks %q: %s", tt.args, tt.hint, stderr)
		}

		srv, log := pagedServer(t, 0)
		env["V4_API_URL"] = srv.URL
		stdout, _, code = runEnv(t, env, "", append(tt.args, "--page", "2", "--max-pages", "1")...)
		got = parseList(t, stdout)
		if code != 0 || len(*log) != 1 || len(got.Data) != 1 || got.Data[0].ID != 2 || got.Meta["next_page"] != 3.0 {
			t.Errorf("%v from page 2: exit = %d, sent %q, stdout: %s", tt.args, code, *log, stdout)
		}
	}
}

func TestAPICallAllRejectsWhatItCannotPage(t *testing.T) {
	srv, log := keyServer(t, nil)
	env := map[string]string{"V4_API_KEY": "k", "V4_API_URL": srv.URL, "API_KEY": "k", "API_URL": srv.URL}
	for _, args := range [][]string{
		{"v4", "api", "call", "POST", "/people", "--all"},
		{"v4", "api", "call", "GET", "/people/1/assets", "--all"},
		{"v4", "api", "call", "GET", "/people?page=2", "--all"},
		{"v4", "api", "call", "GET", "/people?%70age=2", "--all"},
		{"v4", "api", "call", "GET", "/people", "--all", "--page", "0"},
		{"v4", "api", "call", "GET", "/people", "--all", "--max-pages", "0"},
		{"v4", "api", "call", "GET", "/people", "--page", "2"},
		{"v4", "api", "call", "GET", "/people", "--page", "1"},
		{"v4", "api", "call", "GET", "/people", "--max-pages", "3"},
		{"api", "call", "GET", "/employees", "--all"}, // v3 is unchanged
	} {
		if _, stderr, code := runEnv(t, env, "", args...); code != ExitUsage {
			t.Errorf("%v: exit = %d, want 2; stderr: %s", args, code, stderr)
		}
	}
	if len(*log) != 0 {
		t.Errorf("requests were sent: %q", *log)
	}
}

// A write the registry cannot place may be a termination in disguise: another
// API version, or a base URL that stops short of the version.
func TestV4APICallGuardsWritesItCannotPlace(t *testing.T) {
	srv, log := keyServer(t, nil)
	for _, tt := range []struct {
		base, path string
	}{
		{"/api/v4", "/people/1/terminate"},
		{"/api/v4", "/people/1/%74erminate"},
		{"/api/v4", "/people/1%2Fterminate"},
		{"/api", "/v4/people/1/terminate"},
		{"/api/public/v3", "/employees/1/terminate"},
	} {
		env := map[string]string{"API_KEY": "k", "API_URL": srv.URL + tt.base, "V4_API_KEY": "k", "V4_API_URL": srv.URL + tt.base}
		args := []string{"v4", "api", "call", "POST", tt.path}
		*log = nil
		if _, stderr, code := runEnv(t, env, "", args...); code != ExitUsage || len(*log) != 0 {
			t.Errorf("%v on %s without --yes: exit = %d, sent %q, stderr: %s", args, tt.base, code, *log, stderr)
		}
		if _, stderr, code := runEnv(t, env, "", append(args, "--yes")...); code != 0 || len(*log) != 1 {
			t.Errorf("%v on %s with --yes: exit = %d, sent %q, stderr: %s", args, tt.base, code, *log, stderr)
		}
	}

	// Known ordinary writes and unknown reads stay free.
	env := map[string]string{"API_KEY": "k", "API_URL": srv.URL, "V4_API_KEY": "k", "V4_API_URL": srv.URL}
	for _, args := range [][]string{
		{"v4", "api", "call", "PUT", "/people/1", "--set", "middle_name=x"},
		{"v4", "api", "call", "GET", "/person_fields"},
	} {
		if _, stderr, code := runEnv(t, env, "", args...); code != 0 {
			t.Errorf("%v: exit = %d, stderr: %s", args, code, stderr)
		}
	}
}

// The path is appended to the base URL, so a query or a fragment in it would
// replace the path the guard has checked.
func TestV4APIURLWithQueryOrFragmentIsRefused(t *testing.T) {
	srv, log := keyServer(t, nil)
	for _, end := range []string{"?x=", "#"} {
		bad := srv.URL + "/people/1/terminate" + end
		env := map[string]string{"API_KEY": "k", "V4_API_KEY": "k"}
		envURL := map[string]string{"API_KEY": "k", "V4_API_KEY": "k", "API_URL": bad, "V4_API_URL": bad}
		file := fmt.Sprintf("[profiles.default]\napi_url = '%[1]s'\nv4_api_url = '%[1]s'\n", bad)
		for _, cmd := range [][]string{
			{"v4", "api", "call", "POST", "/departments"},
			{"v4", "auth", "status"},
			{"v4", "api", "call", "POST", "/departments", "--dry-run"},
		} {
			flag := append(append([]string{}, cmd...), "--api-url", bad)
			for name, run := range map[string]func() (string, string, int){
				"flag":                    func() (string, string, int) { return runEnv(t, env, "", flag...) },
				"environment":             func() (string, string, int) { return runEnv(t, envURL, "", cmd...) },
				"profile":                 func() (string, string, int) { return runEnv(t, env, file, cmd...) },
				"flag with broken config": func() (string, string, int) { return runEnv(t, env, "[profiles", flag...) },
			} {
				if _, stderr, code := run(); code != ExitUsage {
					t.Errorf("%s %v with %s: exit = %d, want 2; stderr: %s", name, cmd, end, code, stderr)
				}
			}
		}
	}
	if len(*log) != 0 {
		t.Errorf("requests were sent: %q", *log)
	}
}

func TestV3Says401CanBeAServiceAccountKey(t *testing.T) {
	srv, _ := keyServer(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401) })
	env := map[string]string{"API_KEY": "service", "API_URL": srv.URL}
	for _, args := range [][]string{{"employees", "list"}, {"auth", "status"}} {
		if _, stderr, code := runEnv(t, env, "", args...); code != ExitAuth || !strings.Contains(stderr, "PEOPLEFORCE_V4_API_KEY") {
			t.Errorf("%v: exit = %d, stderr: %s", args, code, stderr)
		}
	}
}

func TestV4ErrorsAndEmptyResultsExplainRoles(t *testing.T) {
	for status, want := range map[int]struct {
		code int
		text string
	}{
		401: {ExitAuth, "only an enabled service account key"},
		403: {ExitAuth, "the roles of this service account"},
		404: {ExitNotFound, "outside the roles of this service account"},
	} {
		for _, cut := range []bool{false, true} { // a body cut off midway keeps the explanation
			srv, _ := keyServer(t, func(w http.ResponseWriter, _ *http.Request) {
				if cut {
					w.Header().Set("Content-Length", "100")
				}
				w.WriteHeader(status)
				fmt.Fprint(w, `{"status":"x","message":"y"}`)
			})
			env := map[string]string{"V4_API_KEY": "k", "V4_API_URL": srv.URL}
			_, stderr, code := runEnv(t, env, "", "v4", "people", "get", "1")
			if code != want.code || !strings.Contains(stderr, want.text) {
				t.Errorf("HTTP %d (cut %v): exit = %d, stderr: %s", status, cut, code, stderr)
			}
		}
	}

	srv, _ := keyServer(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[],"metadata":{"page":1,"per_page":50,"total_pages":0,"total_count":0}}`)
	})
	env := map[string]string{"V4_API_KEY": "k", "V4_API_URL": srv.URL, "API_KEY": "k", "API_URL": srv.URL}
	for _, args := range [][]string{{"v4", "people", "list"}, {"v4", "people", "list", "--all"}, {"v4", "api", "call", "GET", "/people"}} {
		stdout, stderr, code := runEnv(t, env, "", args...)
		if code != 0 || len(parseList(t, stdout).Data) != 0 || !strings.Contains(stderr, "missing permission") {
			t.Errorf("%v: exit = %d, stdout: %s, stderr: %s", args, code, stdout, stderr)
		}
	}
	if _, stderr, _ := runEnv(t, env, "", "employees", "list"); stderr != "" {
		t.Errorf("v3 gained a note: %s", stderr)
	}
}

func TestV4Discovery(t *testing.T) {
	stdout, stderr, code := runEnv(t, nil, "", "v4", "commands")
	if code != 0 {
		t.Fatalf("exit = %d, stderr: %s", code, stderr)
	}
	var v4 struct{ Data commandInfo }
	if err := json.Unmarshal([]byte(stdout), &v4); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"peopleforce v4 people list", "peopleforce v4 api call", "peopleforce v4 auth status"} {
		if !treeContains(v4.Data, path) {
			t.Errorf("v4 commands lacks %q", path)
		}
	}
	flags := map[string]string{}
	for _, f := range v4.Data.Flags {
		if _, dup := flags[f.Name]; dup {
			t.Errorf("flag --%s is listed twice", f.Name)
		}
		flags[f.Name] = f.Usage
	}
	if !strings.Contains(flags["api-key"], "service account") || flags["jq"] == "" {
		t.Errorf("v4 commands lacks the global flags: %v", flags)
	}

	stdout, _, _ = runEnv(t, nil, "", "commands")
	if !strings.Contains(stdout, `"peopleforce v4"`) || strings.Contains(stdout, `"peopleforce v4 people`) {
		t.Error("the default dump must name v4 without its commands")
	}

	stdout, _, _ = runEnv(t, nil, "", "v4", "api", "ops", "--jq", ".meta.count")
	if strings.TrimSpace(stdout) != "74" {
		t.Errorf("v4 api ops lists %s operations, want 74", stdout)
	}
	stdout, _, _ = runEnv(t, nil, "", "v4", "api", "describe", "GET", "/people", "--jq", ".data.command", "--raw")
	if strings.TrimSpace(stdout) != "v4 people list" {
		t.Errorf("command = %q", stdout)
	}
	if _, _, code = runEnv(t, nil, "", "v4", "api", "describe", "GET", "/employees"); code != ExitUsage {
		t.Errorf("describing a v3 path: exit = %d, want 2", code)
	}
}
