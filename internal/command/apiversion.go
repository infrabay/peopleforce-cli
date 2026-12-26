package command

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/spf13/cobra"

	"github.com/infrabay/peopleforce-cli/internal/config"
	"github.com/infrabay/peopleforce-cli/internal/envelope"
	"github.com/infrabay/peopleforce-cli/internal/httpx"
	"github.com/infrabay/peopleforce-cli/internal/registry"
)

// apiVersion is everything that differs between the v3 commands and the ones
// under `peopleforce v4`. Operations, key and base URL travel together, so a
// command cannot check one API's guard and then call the other.
type apiVersion struct {
	name      string
	namespace string // prefix of the curated command paths
	ops       *registry.API
	creds     config.Credentials
	baseURL   string

	probe          string         // cheap read for `auth status`
	statusMessages map[int]string // replace the v3 wording of an HTTP error
	emptyNote      string         // stderr note for a read that returned []
	callAll        bool           // `api call` has --all

	// Help and error texts.
	keyName, aKey                            string
	passEntry                                string // name in the `pass show` example
	statusNote, callNote                     string
	opsExample, describeExample, callExample string
}

var apiV3 = apiVersion{
	name:    "v3",
	ops:     &registry.V3,
	creds:   config.V3,
	baseURL: httpx.DefaultBaseURL,
	probe:   "/calendars",

	keyName:   "API key",
	aKey:      "an API key",
	passEntry: "peopleforce",
	callNote: `Bodies are JSON only — the few multipart endpoints (candidate/document
uploads) have curated commands instead, see ` + "`peopleforce api ops`" + `.`,
	opsExample: `  peopleforce api ops
  peopleforce api ops --method POST --path-contains recruitment`,
	describeExample: `  peopleforce api describe GET /employees
  peopleforce api describe POST /leave_requests`,
	callExample: `  peopleforce api call GET '/employees?page=2'
  peopleforce api call GET /job_levels
  peopleforce api call POST /working_patterns --set name="4-day week"
  peopleforce api call DELETE /departments/9 --yes`,
}

// A service account has no permissions of its own: its key sees what the roles
// attached to it grant. The API hides the rest instead of refusing it, so the
// v4 messages say what a missing record can mean.
var apiV4 = apiVersion{
	name:      "v4",
	namespace: "v4 ",
	ops:       &registry.V4,
	creds:     config.V4,
	baseURL:   httpx.DefaultBaseURLV4,
	// Every enabled key can read the org-structure lists, whatever its roles.
	probe: "/departments?per_page=1",
	statusMessages: map[int]string{
		http.StatusUnauthorized: "authentication failed (HTTP 401): API v4 accepts only an enabled service account key, " +
			"not a Company API key (`peopleforce v4 auth status`)",
		http.StatusForbidden: "access denied (HTTP 403): the roles of this service account do not allow the request — " +
			"an admin can change them in PeopleForce under Settings → Roles & permissions",
		http.StatusNotFound: "not found (HTTP 404): there is no such record or endpoint, " +
			"or the record belongs to a person outside the roles of this service account",
	},
	emptyNote: "note: the result is empty; for people and their records this can mean missing permission, not missing data: a service account sees only what its roles cover",
	callAll:   true,

	keyName:   "service account key",
	aKey:      "a service account key (API v4)",
	passEntry: "peopleforce-v4",
	statusNote: `

A service account without a role authenticates too, but sees no people.
"people_visible" says whether the key sees anyone, and "people_count" how many;
"people_visible": null means the check failed, see "people_error". Neither
changes the exit code.`,
	callNote: `Bodies are JSON only. --all collects every page of a GET. Timestamps in the
query need Z or an encoded offset (%2B02:00): servers read a bare + as a space.`,
	opsExample: `  peopleforce v4 api ops
  peopleforce v4 api ops --path-contains compensation`,
	describeExample: `  peopleforce v4 api describe GET /people
  peopleforce v4 api describe POST /people/{id}/terminate`,
	callExample: `  peopleforce v4 api call GET '/perform/objectives?states[]=opened' --all
  peopleforce v4 api call GET /people/123/compensation/salaries
  peopleforce v4 api call PUT /people/123 --set middle_name=Maria
  peopleforce v4 api call DELETE /departments/9 --yes`,
}

func newV4Command(app *App) *cobra.Command {
	v4 := newGroup("v4", "Company API v4, for service account keys (list its commands with `peopleforce v4 commands`)")
	v4.Long = `Commands for the PeopleForce Company API v4, which accepts only service account
keys. Such a key sees and does what the roles attached to it allow, so each AI
agent can have its own key with its own limits.

The v4 key is separate from the v3 one, and neither is ever sent to the other
API: PEOPLEFORCE_V4_API_KEY, or v4_api_key in the config profile (saved by
` + "`peopleforce v4 auth login`" + `). PEOPLEFORCE_V4_API_URL or v4_api_url overrides the
base URL. When only the v3 URL is overridden, v4 commands that use the API exit 2.

People and fields outside the roles are left out of the answers, without an
error. Curated commands only read; everything else is under ` + "`peopleforce v4 api`" + `.`
	// Cobra runs only the innermost hook, so this one includes the root's.
	v4.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		app.api = &apiV4
		return app.preRun(cmd, args)
	}
	// The same variables as the global flags, described for v4.
	pf := v4.PersistentFlags()
	pf.StringVar(&app.flagAPIKey, "api-key", "", "service account key, or - to read it from stdin (prefer "+config.EnvV4APIKey+" or -)")
	pf.StringVar(&app.flagAPIURL, "api-url", "", "API v4 base URL (default "+httpx.DefaultBaseURLV4+")")

	mountCurated(v4, app, &apiV4)
	v4.AddCommand(newAPICommand(app, &apiV4))
	v4.AddCommand(newAuthCommand(app, &apiV4))
	v4.AddCommand(newCommandsCommand(app, v4, "peopleforce v4"))
	return v4
}

// v4KeyHint sends the holder of a service account key only, typically an
// agent, from the v3 commands to the v4 ones.
func (a *App) v4KeyHint() string {
	if a.api == &apiV4 {
		return ""
	}
	// The key counts even when the v4 URL is refused, hence the ignored error.
	if r, _ := config.V4.Resolve("", "", a.flagProfile); r.APIKey == "" {
		return ""
	}
	return ". A v4 service account key is configured: use the `peopleforce v4` commands with it"
}

// probePeople adds to an `auth status` result whether the key sees any people.
func (a *App) probePeople(client *httpx.Client, result map[string]any) {
	result["people_visible"] = nil
	resp, err := client.Do(context.Background(), httpx.Request{Method: http.MethodGet, Path: "/people?per_page=1"})
	if err != nil {
		result["people_error"] = err.Error()
		return
	}
	var people []json.RawMessage
	n := envelope.Normalize(resp.Body, resp.Status)
	switch {
	case resp.Status == http.StatusForbidden:
	case resp.Status < 200 || resp.Status > 299:
		result["people_error"] = a.classifyResponse(resp).Message
		return
	case n.NotJSON || json.Unmarshal(n.Data, &people) != nil || people == nil:
		result["people_error"] = "GET /people returned no list"
		return
	}
	result["people_visible"] = len(people) > 0
	if count, ok := n.Meta["count"]; ok {
		result["people_count"] = count
	}
	if len(people) == 0 {
		fmt.Fprintln(a.Stderr, "note: the key works but sees no people: attach a role of the Service account type to it, "+
			"and check whose data the role can access (Settings → Roles & permissions)")
	}
}
