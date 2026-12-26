package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// page renders flight chunks the way Next.js does: each one a JSON string
// literal inside its own script tag.
func page(t *testing.T, chunks ...string) []byte {
	t.Helper()
	var b strings.Builder
	b.WriteString("<html><body>")
	for _, c := range chunks {
		lit, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		b.WriteString(`<script>self.__next_f.push([1,` + string(lit) + `])</script>`)
	}
	b.WriteString("</body></html>")
	return []byte(b.String())
}

const v3Base = "/api/public/v3"

const doc = `"bundled":{"openapi":"3.2.0","info":{"title":"T"},"servers":[{"url":"https://app.example.com"}],` +
	`"paths":{"/api/public/v3/b/{id}":{"delete":{"summary":"say \"hi\" <b>"},"get":{"x":9007199254740993}},` +
	`"/api/public/v3/a":{"get":{}}},"components":{"schemas":{"S":{"$ref":"#/components/schemas/S"},"P":{"example":"$$100"}}}}`

func TestConvert(t *testing.T) {
	// The document is cut mid-string across chunks, between unrelated rows.
	cut := strings.Index(doc, "say") + 2
	got, ops, err := convert(page(t, `1:["$","div"]`+"\n2:[{"+doc[:cut], doc[cut:]+"}]\n3:null"), v3Base, 3)
	if err != nil {
		t.Fatal(err)
	}
	if ops != 3 {
		t.Errorf("ops = %d, want 3", ops)
	}
	for _, want := range []string{
		`"url": "https://app.example.com/api/public/v3"`,
		`"/a": {`, `"/b/{id}": {`,
		`"say \"hi\" <b>"`,        // no HTML escaping
		`"x": 9007199254740993`,   // numbers keep every digit
		`"#/components/schemas/S`, // a JSON reference is not a flight reference
		`"example": "$100"`,       // an escaped literal is unescaped
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("output lacks %s:\n%s", want, got)
		}
	}
	if strings.Contains(string(got), `"/api/public/v3/`) {
		t.Errorf("a path kept its prefix:\n%s", got)
	}
}

// v4 pages put "info" first in the document, and "openapi" near the end.
func TestConvertV4(t *testing.T) {
	const v4doc = `{"payload":{"bundled":{"info":{"title":"T"},"paths":{"/api/v4/people":{"get":{}}},` +
		`"servers":[{"url":"https://app.example.com"}],"openapi":"3.2.0"}}}`
	got, ops, err := convert(page(t, v4doc), "/api/v4", 1)
	if err != nil {
		t.Fatal(err)
	}
	if ops != 1 || !strings.Contains(string(got), `"/people": {`) || !strings.Contains(string(got), `"url": "https://app.example.com/api/v4"`) {
		t.Errorf("ops = %d, output:\n%s", ops, got)
	}
}

func TestConvertRejects(t *testing.T) {
	for name, tt := range map[string]struct {
		html   []byte
		minOps int
		want   string
	}{
		"no document":      {page(t, `1:["$","div"]`), 1, "no OpenAPI document"},
		"two documents":    {page(t, doc, doc), 1, "more than one"},
		"too few":          {page(t, doc), 4, "has 3 operations"},
		"cut off":          {page(t, doc[:len(doc)-5]), 1, "decoding the OpenAPI document"},
		"flight reference": {page(t, strings.Replace(doc, `{"$ref":"#/components/schemas/S"}`, `"$1a"`, 1)), 1, `"$1a"`},
		"undefined":        {page(t, strings.Replace(doc, `"$$100"`, `"$undefined"`, 1)), 1, `"$undefined"`},
		"null operation":   {page(t, strings.Replace(doc, `"get":{}`, `"get":null`, 1)), 1, "not an operation object"},
		"foreign path":     {page(t, strings.Replace(doc, "/api/public/v3/a", "/api/v4/a", 1)), 1, "/api/v4/a"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := convert(tt.html, v3Base, tt.minOps)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}
