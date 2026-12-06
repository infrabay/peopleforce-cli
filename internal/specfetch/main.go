// Command specfetch refreshes the vendored OpenAPI spec
// (internal/spec/peopleforce-openapi.json) from the PeopleForce docs site.
//
// PeopleForce publishes no spec download. Every API reference page of
// developer.peopleforce.io embeds the complete document of its API version in
// the Next.js flight data, so one page is enough. The older source, the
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

const (
	defaultPage = "https://developer.peopleforce.io/company/v3/reference/employees/list-employees"
	defaultOut  = "internal/spec/peopleforce-openapi.json"

	// basePath prefixes every documented path. The CLI keeps it in the base
	// URL, so `api call GET /employees` and --api-url keep working.
	basePath = "/api/public/v3"

	// minOperations guards against vendoring a partial document.
	minOperations = 280

	maxPageBytes = 32 << 20
)

func main() {
	page := flag.String("url", defaultPage, "any Company API v3 reference page of the docs site")
	out := flag.String("out", defaultOut, "file to write")
	minOps := flag.Int("min-operations", minOperations, "fail when the document has fewer operations; lower it only for a removal confirmed upstream")
	flag.Parse()

	html, err := fetch(*page)
	if err != nil {
		log.Fatalf("fetching %s: %v", *page, err)
	}
	spec, ops, err := convert(html, *minOps)
	if err != nil {
		log.Fatalf("%s: %v", *page, err)
	}
	if err := os.WriteFile(*out, spec, 0o644); err != nil {
		log.Fatalf("writing %s: %v", *out, err)
	}
	fmt.Printf("spec: %d operations → %s\n", ops, *out)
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
func convert(html []byte, minOps int) ([]byte, int, error) {
	doc, err := extract(html)
	if err != nil {
		return nil, 0, err
	}
	ops, err := relativize(doc)
	if err != nil {
		return nil, 0, err
	}
	if ops < minOps {
		return nil, 0, fmt.Errorf("the document has %d operations, want at least %d (see -min-operations)", ops, minOps)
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
	const marker = `{"openapi":`
	data := flight.String()
	start := strings.Index(data, marker)
	if start < 0 {
		return nil, errors.New("no OpenAPI document in the page; the docs site has probably changed")
	}
	if strings.Contains(data[start+len(marker):], marker) {
		return nil, errors.New("more than one OpenAPI document in the page")
	}
	dec := json.NewDecoder(strings.NewReader(data[start:]))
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
func relativize(doc map[string]any) (int, error) {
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
