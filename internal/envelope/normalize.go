// Package envelope normalizes every response shape the PeopleForce API
// actually produces into one stable contract for agents:
//
//	{"data": <resource(s)>, "meta": {...}}
//
// The published OpenAPI spec has been wrong about responses (missing schemas,
// wrong content types), so normalization is driven purely by the JSON that
// comes back, never by the spec.
package envelope

import (
	"bytes"
	"encoding/json"
)

// Normalized is the CLI's single output envelope.
type Normalized struct {
	Data json.RawMessage `json:"data"`
	Meta map[string]any  `json:"meta,omitempty"`

	// NotJSON is set when the body was non-empty but not valid JSON (an HTML
	// error page from a proxy on a 200, say). Data is then null and the text
	// sits in meta.raw, which is indistinguishable from a legitimately empty
	// answer for anything reading Data alone — callers that must not mistake
	// one for the other check this flag instead of sniffing meta.
	NotJSON bool `json:"-"`
}

var nullJSON = json.RawMessage("null")

// Normalize converts a raw 2xx response body into the {data, meta} contract.
// Upstream shapes handled:
//
//  1. {data: [...], metadata: {page,pages,count,items}}  — standard lists;
//     API v4 sends {page,per_page,total_pages,total_count}
//  2. {data: {...}}                                      — standard singles
//  3. {data: null}                                       — normalized to []
//  4. bare resource object or array (no envelope)        — wrapped as data
//  5. {records: [...], errors: [...]}, or each as        — bulk operations
//     {count: N, data: [...]}
//  6. empty body / 204                                   — data: null
//
// Extra top-level keys next to data/metadata (e.g. the stray "page" on
// /time/timesheets) are preserved under meta, but never overwrite a key
// already set from metadata or from the HTTP status: when /time/timesheets
// disagrees with its own metadata.page, pagination must follow metadata or
// --all stops early.
func Normalize(body []byte, status int) Normalized {
	meta := map[string]any{"status": status}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return Normalized{Data: nullJSON, Meta: meta}
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		// Not a JSON object: bare array, scalar, or non-JSON payload.
		if json.Valid(trimmed) {
			return Normalized{Data: json.RawMessage(trimmed), Meta: meta}
		}
		meta["raw"] = string(trimmed)
		return Normalized{Data: nullJSON, Meta: meta, NotJSON: true}
	}

	// Shape 5: bulk {records[, errors]}. The errors key is absent when every
	// record succeeded, and requiring it made .data flip between an array and
	// the whole object depending on whether anything failed.
	//
	// Only an object that is *nothing but* records (+errors) is unwrapped: a
	// real resource that happens to carry a records field keeps its shape.
	if _, ok := top["records"]; ok && isBulkEnvelope(top) {
		records := bulkItems(top["records"])
		if errs, ok := top["errors"]; ok {
			meta["errors"] = bulkItems(errs)
		}
		addExtraKeys(meta, top, "records", "errors")
		return Normalized{Data: normalizeNull(records, true), Meta: meta}
	}

	// Shapes 1-3: enveloped.
	if data, ok := top["data"]; ok {
		listLike := false
		if md, ok := top["metadata"]; ok {
			var metadata map[string]any
			if err := json.Unmarshal(md, &metadata); err == nil {
				// The live API nests the counters one level deeper than the
				// documented envelope: {"metadata":{"pagination":{page,pages,
				// count,items}}}. Hoisting them is what makes meta.page and
				// meta.pages actually exist — without it Page() never reports
				// ok, so --all silently falls back to paging until an empty
				// page and agents reading meta.page find nothing.
				if nested, isObj := metadata["pagination"].(map[string]any); isObj {
					for k, v := range nested {
						setIfAbsent(meta, k, v)
					}
					delete(metadata, "pagination")
				}
				for k, v := range metadata {
					setIfAbsent(meta, k, v)
				}
				// The v4 names also get the v3 ones, which --all and Page()
				// read and agents already know.
				for v4, v3 := range map[string]string{"total_pages": "pages", "total_count": "count"} {
					if v, ok := meta[v4]; ok {
						setIfAbsent(meta, v3, v)
					}
				}
			}
			listLike = true
		}
		addExtraKeys(meta, top, "data", "metadata")
		return Normalized{Data: normalizeNull(data, listLike), Meta: meta}
	}

	// Shape 4: bare object.
	return Normalized{Data: json.RawMessage(trimmed), Meta: meta}
}

// isBulkEnvelope reports whether the body is a bulk wrapper rather than a
// resource that merely has a records field: records must be an array and no
// key other than records/errors may be present.
func isBulkEnvelope(top map[string]json.RawMessage) bool {
	for k := range top {
		if k != "records" && k != "errors" {
			return false
		}
	}
	return bytes.HasPrefix(bytes.TrimSpace(bulkItems(top["records"])), []byte("["))
}

// bulkItems returns the items of a records or errors member. The spec
// documents both as {"count": N, "data": [...]}; a plain array passes through.
func bulkItems(v json.RawMessage) json.RawMessage {
	var counted struct {
		Count *int            `json:"count"`
		Data  json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(v, &counted); err == nil && counted.Count != nil && counted.Data != nil {
		return counted.Data
	}
	return v
}

// HasBulkErrors reports whether a normalized bulk response carried a
// non-empty errors array (the CLI maps this to a validation exit code).
func (n Normalized) HasBulkErrors() bool {
	raw, ok := n.Meta["errors"].(json.RawMessage)
	if !ok {
		return false
	}
	var errs []json.RawMessage
	if err := json.Unmarshal(raw, &errs); err != nil {
		return false
	}
	return len(errs) > 0
}

// normalizeNull turns JSON null into [] when the value is list-like, so
// agents can always iterate .data on list endpoints (review_cycles returns
// data: null when empty).
func normalizeNull(v json.RawMessage, listLike bool) json.RawMessage {
	if bytes.Equal(bytes.TrimSpace(v), []byte("null")) && listLike {
		return json.RawMessage("[]")
	}
	return v
}

// setIfAbsent keeps the first writer of a meta key. "status" is seeded from
// the HTTP response before anything from the body is merged, so a payload
// carrying its own "status" cannot shadow it.
func setIfAbsent(meta map[string]any, k string, v any) {
	if _, taken := meta[k]; !taken {
		meta[k] = v
	}
}

func addExtraKeys(meta map[string]any, top map[string]json.RawMessage, consumed ...string) {
	skip := map[string]bool{}
	for _, k := range consumed {
		skip[k] = true
	}
	for k, v := range top {
		if skip[k] {
			continue
		}
		if _, taken := meta[k]; taken {
			continue
		}
		var val any
		if err := json.Unmarshal(v, &val); err == nil {
			meta[k] = val
		}
	}
}

// Page extracts pagination info from a normalized response, if present.
// ok is false when the response carries no usable page/pages metadata.
func (n Normalized) Page() (page, pages int, ok bool) {
	p, okP := asInt(n.Meta["page"])
	ps, okPs := asInt(n.Meta["pages"])
	return p, ps, okP && okPs
}

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		return int(x), true
	case int:
		return x, true
	}
	return 0, false
}
