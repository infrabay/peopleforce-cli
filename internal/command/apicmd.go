package command

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/infrabay/peopleforce-cli/internal/envelope"
	"github.com/infrabay/peopleforce-cli/internal/httpx"
	"github.com/infrabay/peopleforce-cli/internal/output"
	"github.com/infrabay/peopleforce-cli/internal/registry"
)

// newAPICommand is the escape hatch: every spec operation is reachable here
// even without a curated command. api supplies the help texts; at run time the
// commands use app.api, like the key and the URL do.
func newAPICommand(app *App, api *apiVersion) *cobra.Command {
	group := newGroup("api", "Low-level API access: list, describe, and call any operation")
	group.Long = `Direct access to all ` + fmt.Sprint(api.ops.Info.OpCount) + ` PeopleForce API ` + api.name + ` operations,
including those without a curated command.`
	group.AddCommand(newAPIOpsCommand(app, api))
	group.AddCommand(newAPIDescribeCommand(app, api))
	group.AddCommand(newAPICallCommand(app, api))
	return group
}

type opSummary struct {
	Command     string `json:"command,omitempty"`
	Method      string `json:"method"`
	Path        string `json:"path"`
	Summary     string `json:"summary"`
	Paginated   bool   `json:"paginated,omitempty"`
	Destructive bool   `json:"destructive,omitempty"`
}

func newAPIOpsCommand(app *App, api *apiVersion) *cobra.Command {
	var method string
	var pathFilter string
	cmd := &cobra.Command{
		Use:     "ops",
		Short:   "List every API operation (method, path, curated command)",
		Example: api.opsExample,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var out []opSummary
			for i := range app.api.ops.Ops {
				op := &app.api.ops.Ops[i]
				if method != "" && !strings.EqualFold(method, op.Method) {
					continue
				}
				if pathFilter != "" && !strings.Contains(op.Path, pathFilter) {
					continue
				}
				out = append(out, opSummary{
					Command: op.Command, Method: op.Method, Path: op.Path,
					Summary: op.Summary, Paginated: op.Paginated, Destructive: op.Destructive,
				})
			}
			data, err := json.Marshal(out)
			if err != nil {
				return err
			}
			n := envelope.Normalized{Data: data, Meta: map[string]any{"count": len(out)}}
			return output.Render(app.Stdout, n, app.outputOptions())
		},
	}
	cmd.Flags().StringVar(&method, "method", "", "filter by HTTP method")
	cmd.Flags().StringVar(&pathFilter, "path-contains", "", "filter by path substring")
	return cmd
}

func newAPIDescribeCommand(app *App, api *apiVersion) *cobra.Command {
	return &cobra.Command{
		Use:     "describe <METHOD> <PATH>",
		Short:   "Show the full definition of one operation (params, body fields, envelope)",
		Example: api.describeExample,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			method := strings.ToUpper(args[0])
			op, ok := app.api.ops.Find(method, args[1])
			if !ok {
				// Placeholder names change between spec versions, so accept any
				// name, and a concrete path such as /employees/42 too.
				op, ok = app.api.ops.Match(method, args[1])
			}
			if !ok {
				return usageErr("no operation %s %s — run `peopleforce %sapi ops` to list all", method, args[1], app.api.namespace)
			}
			data, err := json.Marshal(op)
			if err != nil {
				return err
			}
			n := envelope.Normalized{Data: data, Meta: map[string]any{}}
			return output.Render(app.Stdout, n, app.outputOptions())
		},
	}
}

func newAPICallCommand(app *App, api *apiVersion) *cobra.Command {
	var inputArg string
	var setArgs []string
	var paging callPaging
	cmd := &cobra.Command{
		Use:   "call <METHOD> <PATH>",
		Short: "Call any endpoint directly (authenticated, response normalized)",
		Long: `Raw escape hatch: call any API path with any method. The path may include
a query string. Bracket keys (ids[]=1&ids[]=2) pass through verbatim; bytes
that are illegal in a URL (spaces, non-ASCII, stray %) are percent-encoded
automatically. The response is normalized into the standard
{"data": ..., "meta": ...} envelope.

` + api.callNote + `

These require --yes in non-interactive mode: DELETE calls, the operations
` + "`api ops`" + ` marks destructive (such as a termination), writes whose method and
path it does not list or whose path has an encoded slash, and writes that set
one of the "guarded_fields" shown by ` + "`api describe`" + `. A path with a "." or
".." segment, also percent-encoded, is rejected (exit 2): proxies and routers
resolve dot segments, so the request would not go where it says. TRACE is
refused, because its answer repeats the API key.`,
		Example: api.callExample,
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			method := strings.ToUpper(args[0])
			if method == http.MethodTrace {
				return usageErr("TRACE is not supported: the server answers with the request it got, API key included")
			}
			path := args[1]
			if !strings.HasPrefix(path, "/") {
				path = "/" + path
			}
			path = httpx.SanitizeRequestTarget(path)
			if err := rejectDotSegments(path); err != nil {
				return err
			}

			var bodyBytes []byte
			contentType := ""
			var body map[string]any
			if inputArg != "" || len(setArgs) > 0 {
				body = map[string]any{}
				if inputArg != "" {
					raw, err := readInput(app, inputArg)
					if err != nil {
						return err
					}
					// Same decoder as the curated commands: plain Unmarshal
					// routes every number through float64, silently rewriting
					// large IDs and exact decimals on a write path.
					if body, err = unmarshalObject(raw); err != nil {
						return usageErr("--input is not a JSON object: %v", err)
					}
				}
				for _, s := range setArgs {
					if err := applySet(body, s); err != nil {
						return err
					}
				}
				var err error
				bodyBytes, err = jsonBodyBytes(body)
				if err != nil {
					return err
				}
				// An empty object is sent as no body at all (see
				// jsonBodyBytes), so it carries no Content-Type either, and
				// the dry-run preview must not show "body": {} for it.
				if len(bodyBytes) > 0 {
					contentType = "application/json"
				} else {
					body = nil
				}
			}

			// The registry already knows which endpoints are destructive
			// (every DELETE, plus overrides like employees terminate), and
			// the docs promise the guard applies to those too — so consult it
			// rather than re-deriving the policy from the method alone. It
			// fails closed: a write the registry cannot place may be anything,
			// for example the terminate endpoint of another API version or of
			// an --api-url that stops short of /api/public/v3.
			what := method + " " + path
			op, known := app.api.ops.Match(method, path)
			paging.set = cmd.Flags().Changed("page") || cmd.Flags().Changed("max-pages")
			err := paging.check(method, path, op)
			if err != nil {
				return err
			}
			switch {
			case method == "DELETE" || (known && op.Destructive):
				err = app.confirmDestructive(what, isDestructive)
			case !isReadMethod(method) && hasEncodedSlash(path):
				err = app.confirmDestructive(what, slashInPath)
			case !isReadMethod(method) && !known:
				err = app.confirmDestructive(what, "is not a known API "+app.api.name+" operation and may be destructive")
			default:
				err = app.confirmGuardedFields(what, guardedFieldsIn(op, path, body))
			}
			if err != nil {
				return err
			}
			if app.dryRun {
				var pretty any
				if body != nil { // nil unless a body is actually sent, see above
					pretty = body
				}
				return printDryRun(app, method, path, paging.firstPage(), pretty)
			}

			client, err := app.client()
			if err != nil {
				return err
			}
			if paging.all {
				return runAllPages(app, client, &registry.Op{Method: method}, path, nil, bodyBytes, contentType, paging.maxPages, paging.page)
			}
			resp, err := client.Do(context.Background(), httpx.Request{
				Method: method, Path: path, Body: bodyBytes, ContentType: contentType,
			})
			if err != nil {
				return app.wrapTransport(err)
			}
			return renderResponse(app, method, resp)
		},
	}
	cmd.Flags().StringVar(&inputArg, "input", "", "request body from @file, - (stdin), or inline JSON")
	cmd.Flags().StringArrayVar(&setArgs, "set", nil, "set a body field: key=value or key:=json (repeatable)")
	if api.callAll {
		cmd.Flags().BoolVar(&paging.all, "all", false, "GET only: fetch all pages (loops the page parameter)")
		cmd.Flags().IntVar(&paging.page, "page", 1, "with --all: page to start from")
		cmd.Flags().IntVar(&paging.maxPages, "max-pages", 20, "safety cap for --all")
	}
	return cmd
}

// callPaging holds the --all flags of `v4 api call`, where most lists have no
// curated command. They follow the --all contract of the curated lists.
type callPaging struct {
	all            bool
	set            bool // --page or --max-pages was given
	page, maxPages int
}

// check validates the flags; op is the operation the path matched, or nil.
func (p callPaging) check(method, path string, op *registry.Op) error {
	if !p.all {
		if p.set {
			return usageErr("--page and --max-pages need --all; for a single page put page=N in the path's query string")
		}
		return nil
	}
	if method != http.MethodGet {
		return usageErr("--all works with GET only, not %s", method)
	}
	if op != nil && !op.Paginated {
		return usageErr("GET %s is not paginated; drop --all", op.Path)
	}
	if p.page < 1 {
		return usageErr("--page must be 1 or greater, got %d", p.page)
	}
	if p.maxPages < 1 {
		return usageErr("--max-pages must be 1 or greater, got %d", p.maxPages)
	}
	// The loop adds its own page; a second one would pin every request to it.
	_, query, _ := strings.Cut(path, "?")
	for _, pair := range strings.Split(query, "&") {
		key, _, _ := strings.Cut(pair, "=")
		if k, err := url.QueryUnescape(key); err == nil && k == "page" {
			return usageErr("the path has a page parameter, which --all sets itself; use --page N to choose the first page")
		}
	}
	return nil
}

// firstPage is the query --all adds to its first request, for --dry-run.
func (p callPaging) firstPage() []httpx.QueryPair {
	if !p.all {
		return nil
	}
	return []httpx.QueryPair{{Key: "page", Value: strconv.Itoa(p.page)}}
}

// rejectDotSegments refuses a request target whose path has a "." or ".."
// segment, either literal or after one percent-decode (%2e%2e).
//
// The path is matched against the registry (to decide whether --yes is
// required) in cleaned form, but it is sent verbatim after the base path
// (/api/public/v3). `/../v3/employees/1/terminate` therefore matched no
// operation and skipped the destructive guard, while a proxy or router
// resolving dot segments turned the sent target into the terminate endpoint.
// The matched path and the sent path must be the same string, so instead of
// cleaning the path here we refuse it, exactly as httpx.BuildPath does for
// the path values of curated commands. registry.Match still canonicalises as
// defence in depth.
func rejectDotSegments(target string) error {
	p, _, _ := strings.Cut(target, "?")
	if u, err := url.PathUnescape(p); err == nil {
		p = u
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return usageErr("path %q contains a %q segment; dot segments are resolved by proxies and routers, so the request would not go where the path says", target, seg)
		}
	}
	return nil
}
