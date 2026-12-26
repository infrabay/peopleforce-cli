package command

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/infrabay/peopleforce-cli/internal/config"
	"github.com/infrabay/peopleforce-cli/internal/httpx"
	"github.com/infrabay/peopleforce-cli/internal/output"
)

// Exit codes are part of the agent contract — documented in --help, README
// and SKILL.md. Agents branch on $? instead of parsing prose.
const (
	ExitOK         = 0
	ExitUsage      = 2 // bad flags/args, invalid --set/--input, missing required
	ExitAuth       = 3 // 401/403 or no API key configured
	ExitNotFound   = 4 // 404
	ExitValidation = 5 // 422/400, or bulk response with non-empty errors
	ExitRateLimit  = 6 // 429 after retries exhausted
	ExitServer     = 7 // 5xx
	ExitNetwork    = 8 // DNS/TLS/timeout/connection failures
	ExitOutput     = 9 // a write may have happened: its 2xx answer could not be read or rendered
)

// serviceKeyNote ends the v3 messages about a 401: a service account key used
// as the v3 key looks exactly like a bad one.
const serviceKeyNote = "a service account key works only with the `peopleforce v4` commands, as " + config.EnvV4APIKey

// ExitError carries the process exit code plus a structured, machine-readable
// error for stderr.
type ExitError struct {
	Code    int             `json:"-"`
	Type    string          `json:"type"`             // auth|not_found|validation|rate_limit|server|network|usage|api|output
	Status  int             `json:"status,omitempty"` // HTTP status when applicable
	Message string          `json:"message"`
	Detail  json.RawMessage `json:"detail,omitempty"` // raw API response body when it was JSON
	cause   error           // for errors.Is, when a caller has to tell the causes apart
}

func (e *ExitError) Error() string { return e.Message }
func (e *ExitError) Unwrap() error { return e.cause }

// classifyResponse maps a non-2xx API response to an ExitError, adding what
// only the headers carry. A 429 whose Retry-After exceeds the wait the client
// is willing to do comes back without being retried; the agent then needs to
// know how long the server asked for, and the retry log that says so is only
// shown under --verbose.
func (a *App) classifyResponse(resp *httpx.Response) *ExitError {
	e := a.classifyStatus(resp.Status, resp.Body)
	if resp.Status == http.StatusTooManyRequests {
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			if len(ra) > 64 { // a header value is attacker-sized; a delay is not
				ra = ra[:64]
			}
			e.Message = fmt.Sprintf("rate limited (HTTP 429); the server asked to wait (Retry-After: %s) before trying again", ra)
		}
	}
	// A redirect that was not followed, see httpx.checkRedirect. The query and
	// the user info of the target stay out: they can carry a token. In an opaque
	// URL (http:user:password@host) they cannot be told apart from the rest.
	redirect := resp.Status/100 == 3 && resp.Status != http.StatusNotModified
	if to, err := url.Parse(resp.Header.Get("Location")); err == nil && redirect && to.Opaque == "" {
		to.RawQuery, to.Fragment, to.User = "", "", nil
		if target := to.String(); target != "" {
			e.Message = fmt.Sprintf("the API redirected the request to %s (HTTP %d) and the redirect was not followed; check the API URL", target, resp.Status)
		}
	}
	return e
}

// classifyStatus maps a non-2xx API response to an ExitError.
func (a *App) classifyStatus(status int, body []byte) *ExitError {
	e := &ExitError{Status: status}
	switch {
	case status == http.StatusUnauthorized:
		e.Code, e.Type = ExitAuth, "auth"
		e.Message = "authentication failed (HTTP 401): the API key is missing or invalid (`peopleforce auth status`); " + serviceKeyNote
	case status == http.StatusForbidden:
		// A 403 with a well-formed key is usually not the key at all: the
		// public API is toggled off for it, or the caller's IP is outside the
		// PeopleForce allowlist. Saying "check your API key" sends people
		// hunting for the wrong problem.
		e.Code, e.Type = ExitAuth, "auth"
		e.Message = "access denied (HTTP 403): the key was recognized but the request was refused — " +
			"check that API access is enabled for this key and that your IP is in the PeopleForce allowlist"
	case status == http.StatusNotFound:
		e.Code, e.Type = ExitNotFound, "not_found"
		e.Message = fmt.Sprintf("resource not found (HTTP %d)", status)
	case status == http.StatusUnprocessableEntity || status == http.StatusBadRequest:
		e.Code, e.Type = ExitValidation, "validation"
		e.Message = fmt.Sprintf("the API rejected the request (HTTP %d)", status)
	case status == http.StatusTooManyRequests:
		e.Code, e.Type = ExitRateLimit, "rate_limit"
		e.Message = "rate limited (HTTP 429) and retries exhausted; wait and try again"
	case status >= 500:
		e.Code, e.Type = ExitServer, "server"
		e.Message = fmt.Sprintf("PeopleForce server error (HTTP %d)", status)
	default:
		e.Code, e.Type = ExitValidation, "api"
		e.Message = fmt.Sprintf("unexpected API response (HTTP %d)", status)
	}
	if msg := a.api.statusMessages[status]; msg != "" {
		e.Message = msg
	}
	if json.Valid(body) { // json.Valid is already false for an empty body
		e.Detail = json.RawMessage(body)
	}
	return e
}

func usageErr(format string, args ...any) *ExitError {
	return &ExitError{Code: ExitUsage, Type: "usage", Message: fmt.Sprintf(format, args...)}
}

// PrintError writes the error to stderr honoring the output mode: structured
// JSON for agents, a plain sentence for humans.
func PrintError(w io.Writer, err error, jsonMode bool) {
	// errors.As, not a bare assertion: exit codes are the agent contract, and
	// a single fmt.Errorf("%w") anywhere upstream would otherwise silently
	// downgrade a documented 3/5/8 to 2.
	var ee *ExitError
	if !errors.As(err, &ee) {
		ee = &ExitError{Code: ExitUsage, Type: "usage", Message: err.Error()}
	}
	if jsonMode {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetIndent("", "  ")
		if enc.Encode(map[string]*ExitError{"error": ee}) == nil {
			_, _ = w.Write(output.EscapeC1(buf.Bytes()))
		}
		return
	}
	// The message can carry API-controlled text (--jq 'error(.data.name)'), so
	// it gets the table renderer's sanitization before reaching the terminal.
	fmt.Fprintf(w, "error: %s\n", output.SanitizeText(ee.Message))
}

// CodeFor extracts the exit code for main().
func CodeFor(err error) int {
	if err == nil {
		return ExitOK
	}
	var ee *ExitError
	if errors.As(err, &ee) {
		return ee.Code
	}
	return ExitUsage
}
