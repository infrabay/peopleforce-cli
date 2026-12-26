package command

import (
	"net/url"
	"slices"
	"strings"

	"github.com/infrabay/peopleforce-cli/internal/registry"
)

const (
	isDestructive = "is destructive"
	slashInPath   = "has an encoded slash (%2F or %5C) in its path and may be destructive"
)

// hasEncodedSlash reports whether the path of a request target has a slash or
// a backslash inside a segment, as %2F or %5C. The registry lookup decodes it
// into a separator, but the API's router may not: PUT
// /employees/1%2Fupdate_avatar looks like another operation here and is an
// update of employee 1 there.
func hasEncodedSlash(target string) bool {
	p, _, _ := strings.Cut(strings.ToLower(target), "?")
	return strings.Contains(p, "%2f") || strings.Contains(p, "%5c")
}

// guardedFieldsIn returns the guarded fields of op that a request would set,
// in the order the registry lists them. body is the decoded JSON body, or nil;
// target is the request path, which for `api call` may carry a query string.
//
// Some fields turn an ordinary update into a termination or a lockout, so the
// request needs --yes even though the operation does not. The value does not
// matter: clearing a termination date is as far-reaching as setting one.
func guardedFieldsIn(op *registry.Op, target string, body any) []string {
	if op == nil || len(op.GuardedFields) == 0 {
		return nil
	}
	present := map[string]bool{}
	collectKeys(body, present)
	// Rails merges the query string into the same params as the body.
	if _, query, ok := strings.Cut(target, "?"); ok {
		for _, pair := range strings.FieldsFunc(query, func(r rune) bool { return r == '&' || r == ';' }) {
			key, _, _ := strings.Cut(pair, "=")
			if k, err := url.QueryUnescape(key); err == nil {
				key = k
			}
			present[key] = true
			// employee[access] nests, like {"employee": {"access": ...}}.
			for _, part := range strings.FieldsFunc(key, func(r rune) bool { return r == '[' || r == ']' }) {
				present[part] = true
			}
		}
	}
	var found []string
	for _, f := range op.GuardedFields {
		if present[f] {
			found = append(found, f)
		}
	}
	return found
}

// collectKeys adds every object key in v, at any depth: whether the API unwraps
// {"employee": {...}} is not documented, so a nested field counts too.
func collectKeys(v any, into map[string]bool) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			into[k] = true
			collectKeys(child, into)
		}
	case []any:
		for _, child := range t {
			collectKeys(child, into)
		}
	}
}

// confirmGuardedFields asks for confirmation when fields is not empty.
func (a *App) confirmGuardedFields(what string, fields []string) error {
	if len(fields) == 0 {
		return nil
	}
	return a.confirmDestructive(what, "sets "+strings.Join(fields, ", "))
}

// mergeFields adds the fields of more that all lacks, keeping the order.
func mergeFields(all, more []string) []string {
	for _, f := range more {
		if !slices.Contains(all, f) {
			all = append(all, f)
		}
	}
	return all
}
