package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/pb33f/libopenapi"
	"gopkg.in/yaml.v3"

	"github.com/infrabay/peopleforce-cli/internal/registry"
)

const testSpec = `{"openapi":"3.2.0","info":{"title":"T","version":"1"},"servers":[{"url":"https://x.test/v3"}],"paths":{
"/things":{
 "get":{"summary":"List","parameters":[
  {"name":"ids[]","in":"query","schema":{"type":"array","items":{"type":"integer"}}},
  {"name":"states[]","in":"query","schema":{"type":"array","items":{"type":"string","enum":["a","b"]}}},
  {"name":"since","in":"query","schema":{"type":"integer","description":"Unix epoch seconds"}}],"responses":{}},
 "post":{"summary":"Create","requestBody":{"content":{"application/json":{"schema":{"type":"object","required":["name"],"properties":{
  "name":{"type":["string","null"]},"tags":{"type":"array","items":{"type":"string"}},"ids[]":{"type":"array","description":"IDs","items":{"type":"integer"}}}}}}},"responses":{}}},
"/rows":{"post":{"summary":"Rows","requestBody":{"content":{"application/json":{"schema":{"type":"object","properties":{"rows[]":{"type":"array","items":{"type":"object"}}}}}}},"responses":{}}},
"/files":{"post":{"summary":"Upload","requestBody":{"content":{
 "application/json":{"schema":{"type":"object","properties":{"url":{"type":"string"}}}},
 "multipart/form-data":{"schema":{"type":"object","properties":{
  "file":{"contentMediaType":"application/pdf"},"either":{"oneOf":[{"type":"string"},{"contentMediaType":"application/octet-stream"}]}}}}}},"responses":{}}},
"/plain":{"get":{"summary":"Plain","parameters":[{"name":"ids","in":"query","explode":false,"schema":{"type":"array","items":{"type":"integer"}}}],"responses":{}}},
"/empty":{"post":{"summary":"Empty","responses":{}}}}}`

// pickUpload resolves the one ambiguity of testSpec, so that each case can
// look at something else.
const pickUpload = `
  "POST /files": { content_type: multipart/form-data }`

func compileTest(t *testing.T, overrides string) (map[string]registry.Op, error) {
	t.Helper()
	return compileSpec(t, testSpec, overrides, "")
}

func compileSpec(t *testing.T, spec, overrides, namespace string) (map[string]registry.Op, error) {
	t.Helper()
	var ov overridesFile
	dec := yaml.NewDecoder(bytes.NewReader([]byte("operations:" + overrides)))
	dec.KnownFields(true)
	if err := dec.Decode(&ov); err != nil {
		t.Fatal(err)
	}
	doc, err := libopenapi.NewDocument([]byte(spec))
	if err != nil {
		t.Fatal(err)
	}
	model, err := doc.BuildV3Model()
	if err != nil {
		t.Fatal(err)
	}
	_, ops, err := compile(&model.Model, ov, namespace)
	byKey := map[string]registry.Op{}
	for _, op := range ops {
		byKey[op.Method+" "+op.Path] = op
	}
	return byKey, err
}

func TestCompile(t *testing.T) {
	ops, err := compileTest(t, pickUpload+`
  "GET /things":
    query:
      since: { flag: from }
      "fields[]": { add: true, type: string, flag: include-fields }
      page: { add: true, type: integer, required: true }
  "POST /things":
    body:
      name: { required: false }
      tags: { skip: true, guarded: true }
      "ids[]": { guarded: true }
      extra: { add: true, type: boolean, flag: more }`)
	if err != nil {
		t.Fatal(err)
	}

	query := map[string]registry.Param{}
	for _, q := range ops["GET /things"].Query {
		query[q.WireName] = q
	}
	if q := query["ids[]"]; q.Type != registry.TypeInteger || !q.Repeatable {
		t.Errorf("ids[] = %+v, want repeatable integers", q)
	}
	if q := query["states[]"]; strings.Join(q.Enum, ",") != "a,b" {
		t.Errorf("states[] = %+v, want the enum of its items", q)
	}
	if q := query["since"]; q.Flag != "from" || q.Description != "Unix epoch seconds" {
		t.Errorf("since = %+v, want the overridden flag and the schema description", q)
	}
	if q := query["fields[]"]; q.Flag != "include-fields" || !q.Repeatable {
		t.Errorf("fields[] = %+v, want the overridden flag on an added parameter", q)
	}
	if q := ops["GET /plain"].Query[0]; q.WireName != "ids[]" || q.Flag != "ids" || q.Type != registry.TypeInteger || !q.Repeatable {
		t.Errorf("ids = %+v, want an array declared without brackets to become ids[]", q)
	}
	if !query["page"].Required || !ops["GET /things"].Paginated {
		t.Errorf("page = %+v, paginated = %v", query["page"], ops["GET /things"].Paginated)
	}

	if got := strings.Join(ops["POST /things"].GuardedFields, ","); got != "ids[],tags" {
		t.Errorf("guarded fields = %q, want ids[] and the skipped tags", got)
	}

	body := map[string]registry.BodyField{}
	for _, key := range []string{"POST /things", "POST /files"} {
		for _, f := range ops[key].Body {
			body[f.Name] = f
		}
	}
	if f := body["name"]; f.Required || f.Type != registry.TypeString {
		t.Errorf("name = %+v, want an optional string", f)
	}
	if _, ok := body["tags"]; ok {
		t.Error("tags was not skipped")
	}
	if f := body["ids[]"]; f.Type != registry.TypeInteger || !f.Repeatable || f.Description != "IDs" {
		t.Errorf("ids[] = %+v, want described repeatable integers", f)
	}
	if f := body["extra"]; f.Flag != "more" || f.Type != registry.TypeBoolean {
		t.Errorf("extra = %+v", f)
	}
	if ops["POST /files"].BodyKind != registry.BodyMultipart || body["file"].Type != registry.TypeFile || body["either"].Type != registry.TypeFile {
		t.Errorf("upload = %+v, want two file parts", ops["POST /files"])
	}
}

func TestCompileRejects(t *testing.T) {
	for name, tt := range map[string]struct{ overrides, want string }{
		"ambiguous content type":  {` {}`, "pick one with content_type"},
		"undeclared content type": {` { "POST /files": { content_type: text/plain } }`, "none of the declared"},
		"content type without body": {pickUpload + `
  "POST /empty": { content_type: application/json }`, "no request body"},
		"content type on GET": {pickUpload + `
  "GET /things": { content_type: application/json }`, "on a GET"},
		"nested value in a form": {pickUpload + `
  "POST /things": { content_type: multipart/form-data }`, `"tags" is an array`},
		"nested items in a form": {pickUpload + `
  "POST /rows": { content_type: multipart/form-data }`, `"rows[]" is an object`},
		"colliding explicit flag": {pickUpload + `
  "POST /things": { body: { name: { flag: same }, "ids[]": { flag: same } } }`, "--same derived for both"},
		"add a declared parameter": {pickUpload + `
  "GET /things": { query: { since: { add: true, type: string } } }`, "the spec declares the parameter"},
		"add a declared field": {pickUpload + `
  "POST /things": { body: { name: { add: true, type: string } } }`, "the spec declares the field"},
		"add without a type": {pickUpload + `
  "GET /things": { query: { x: { add: true } } }`, "needs a type"},
		"unknown type": {pickUpload + `
  "GET /things": { query: { x: { add: true, type: integr } } }`, `unknown type "integr"`},
		"reserved flag": {pickUpload + `
  "POST /things": { body: { name: { flag: yes } } }`, "reserved flag"},
		"guarded query parameter": {pickUpload + `
  "GET /things": { query: { since: { guarded: true } } }`, "only honoured for body fields"},
		"guarded field in a form": {`
  "POST /files": { content_type: multipart/form-data, body: { file: { guarded: true } } }`, "only honoured for JSON bodies"},
		"guarded field on a destructive operation": {pickUpload + `
  "POST /things": { destructive: true, body: { name: { guarded: true } } }`, "always needs --yes"},
		"unknown field": {pickUpload + `
  "POST /things": { body: { nope: { required: false } } }`, "match no body field"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := compileTest(t, tt.overrides)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

// The default guard covers DELETE only, so a spec refresh must not bring in a
// termination, an activation or a bulk write that nobody looked at.
func TestCompileNeedsGuardDecision(t *testing.T) {
	const spec = `{"openapi":"3.2.0","info":{"title":"T","version":"1"},"paths":{"%s":{"%s":{"summary":"S","responses":{}}}}}`
	for _, tt := range []struct {
		method, path string
		guarded      bool
	}{
		{"post", "/people/{id}/terminate", true},
		{"patch", "/people/bulk", true},
		{"delete", "/bulk/rows", true},
		{"get", "/people/bulk", false},
		{"post", "/people/{id}/activate", true},
		{"post", "/people/{id}/positions", false},
	} {
		doc := fmt.Sprintf(spec, tt.path, tt.method)
		key := strings.ToUpper(tt.method) + " " + tt.path
		if _, err := compileSpec(t, doc, " {}", ""); (err != nil) != tt.guarded {
			t.Errorf("%s without a decision: err = %v", key, err)
		}
		for _, decision := range []bool{true, false} {
			ops, err := compileSpec(t, doc, fmt.Sprintf(` { "%s": { destructive: %v } }`, key, decision), "")
			if err != nil || ops[key].Destructive != decision {
				t.Errorf("%s decided %v: destructive = %v, err = %v", key, decision, ops[key].Destructive, err)
			}
		}
	}
}

func TestCompileChecksTheCommandNamespace(t *testing.T) {
	for _, tt := range []struct{ namespace, command, want string }{
		{"v4 ", "v4 things list", ""},
		{"v4 ", "things list", `must start with "v4 "`},
		{"v4 ", "v4 api list", `built-in "api" tree`},
		{"", "v4 things list", `built-in "v4" tree`},
	} {
		_, err := compileSpec(t, testSpec, pickUpload+fmt.Sprintf(`
  "GET /things": { command: %s }`, tt.command), tt.namespace)
		if (tt.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%q in namespace %q: err = %v, want %q", tt.command, tt.namespace, err, tt.want)
		}
	}
}
