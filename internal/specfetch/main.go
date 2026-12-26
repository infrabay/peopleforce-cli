// Command specfetch refreshes the vendored OpenAPI specs of Company API v3 and
// v4 (internal/spec/*.json) from the PeopleForce docs site.
//
// PeopleForce publishes no spec download. Every API reference page of
// developer.peopleforce.io embeds the complete document of its API version in
// the Next.js flight data, so one page per version is enough. The older source, the
// ReadMe registry, is frozen at 203 operations.
//
// Run from the repo root:
//
//	go run ./internal/specfetch
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

const maxPageBytes = 32 << 20

// source is where the spec of one API version comes from.
type source struct {
	version string
	page    string // any reference page of that version
	out     string
	// basePath prefixes every documented path. The CLI keeps it in the base
	// URL, so `api call GET /employees` and --api-url keep working.
	basePath string
	// minOps guards against vendoring a partial document.
	minOps int
}

var sources = []source{
	{
		version:  "v3",
		page:     "https://developer.peopleforce.io/company/v3/reference/employees/list-employees",
		out:      "internal/spec/peopleforce-openapi.json",
		basePath: "/api/public/v3",
		minOps:   280,
	},
	{
		version:  "v4",
		page:     "https://developer.peopleforce.io/company/v4/reference/people/getPeople",
		out:      "internal/spec/peopleforce-openapi-v4.json",
		basePath: "/api/v4",
		minOps:   74,
	},
}

func main() {
	for i := range sources {
		s := &sources[i]
		flag.StringVar(&s.page, s.version+"-url", s.page, "any Company API "+s.version+" reference page of the docs site")
		flag.IntVar(&s.minOps, s.version+"-min-operations", s.minOps, "fail when the "+s.version+" document has fewer operations; lower it only for a removal confirmed upstream")
	}
	flag.Parse()

	// Nothing is written until every version converted, so a failure never
	// leaves one spec refreshed and the other not.
	specs := make([][]byte, len(sources))
	for i, s := range sources {
		html, err := fetch(s.page)
		if err != nil {
			log.Fatalf("fetching %s: %v", s.page, err)
		}
		spec, ops, err := convert(html, s.basePath, s.minOps)
		if err != nil {
			log.Fatalf("%s: %v", s.page, err)
		}
		specs[i] = spec
		fmt.Printf("spec %s: %d operations\n", s.version, ops)
	}
	for i, s := range sources {
		if err := os.WriteFile(s.out, specs[i], 0o644); err != nil {
			log.Fatalf("writing %s: %v", s.out, err)
		}
		fmt.Printf("wrote %s\n", s.out)
	}
}

func fetch(url string) ([]byte, error) {
	client := &http.Client{Timeout: time.Minute}
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxPageBytes {
		return nil, fmt.Errorf("page is larger than %d bytes", maxPageBytes)
	}
	return body, nil
}

// convert turns a docs page into the vendored spec: extracted, with paths
// relative to the API base, keys sorted and indented so that the next refresh
// is a readable diff.
func convert(html []byte, basePath string, minOps int) ([]byte, int, error) {
	doc, err := extract(html)
	if err != nil {
		return nil, 0, err
	}
	ops, err := relativize(doc, basePath)
	if err != nil {
		return nil, 0, err
	}
	if ops < minOps {
		return nil, 0, fmt.Errorf("the document has %d operations, want at least %d (see the -*-min-operations flags)", ops, minOps)
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(doc); err != nil {
		return nil, 0, err
	}
	return b.Bytes(), ops, nil
}

// flightChunk matches one text chunk of the flight data; the group is the
// JSON string literal holding it.
var flightChunk = regexp.MustCompile(`self\.__next_f\.push\(\[1,("(?:[^"\\]|\\.)*")\]\)`)

// extract returns the single OpenAPI document embedded in the page.
func extract(html []byte) (map[string]any, error) {
	var flight strings.Builder
	for _, m := range flightChunk.FindAllSubmatch(html, -1) {
		var chunk string
		if err := json.Unmarshal(m[1], &chunk); err != nil {
			return nil, fmt.Errorf("decoding flight data: %w", err)
		}
		flight.WriteString(chunk)
	}
	// The key that holds the document: its own first key differs per version
	// ("openapi" on v3 pages, "info" on v4 ones).
	const marker = `"bundled":`
	_, data, found := strings.Cut(flight.String(), marker)
	if !found {
		return nil, errors.New("no OpenAPI document in the page; the docs site has probably changed")
	}
	if strings.Contains(data, marker) {
		return nil, errors.New("more than one OpenAPI document in the page")
	}
	dec := json.NewDecoder(strings.NewReader(data))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decoding the OpenAPI document: %w", err)
	}
	decoded, err := decodeFlight(doc)
	if err != nil {
		return nil, err
	}
	return decoded.(map[string]any), nil
}

// decodeFlight resolves React's string encoding. In flight data every string
// that starts with "$" is special: "$$x" is the escaped literal "$x", and
// anything else points at another row or encodes a non-JSON value ("$1a",
// "$undefined"). Those would be vendored as text in place of a schema, so
// they are refused.
func decodeFlight(v any) (any, error) {
	var err error
	switch v := v.(type) {
	case string:
		if literal, ok := strings.CutPrefix(v, "$$"); ok {
			return "$" + literal, nil
		}
		if strings.HasPrefix(v, "$") {
			return nil, fmt.Errorf("the document contains the flight value %q, which is not supported", v)
		}
	case []any:
		for i := range v {
			if v[i], err = decodeFlight(v[i]); err != nil {
				return nil, err
			}
		}
	case map[string]any:
		for k := range v {
			if v[k], err = decodeFlight(v[k]); err != nil {
				return nil, err
			}
		}
	}
	return v, nil
}

// relativize moves basePath from every path into the server URL and counts
// the operations.
func relativize(doc map[string]any, basePath string) (int, error) {
	servers, _ := doc["servers"].([]any)
	if len(servers) != 1 {
		return 0, fmt.Errorf("want exactly one server, got %d", len(servers))
	}
	server, _ := servers[0].(map[string]any)
	url, _ := server["url"].(string)
	if url == "" {
		return 0, errors.New("the server has no URL")
	}
	server["url"] = strings.TrimSuffix(url, "/") + basePath

	paths, _ := doc["paths"].(map[string]any)
	out := make(map[string]any, len(paths))
	ops := 0
	for path, item := range paths {
		rel, ok := strings.CutPrefix(path, basePath)
		if !ok || !strings.HasPrefix(rel, "/") {
			return 0, fmt.Errorf("path %q is outside %s", path, basePath)
		}
		methods, _ := item.(map[string]any)
		for _, m := range []string{"get", "post", "put", "patch", "delete"} {
			op, ok := methods[m]
			if !ok {
				continue
			}
			if _, ok := op.(map[string]any); !ok {
				return 0, fmt.Errorf("%s %s is not an operation object", strings.ToUpper(m), path)
			}
			ops++
		}
		out[rel] = item
	}
	doc["paths"] = out
	return ops, nil
}
