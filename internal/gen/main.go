// Command gen compiles the vendored PeopleForce OpenAPI specs (Company API v3
// and v4), each plus its overrides file, into the static registries the binary
// ships with (internal/registry/*.gen.go) and golden snapshots
// (testdata/golden/*.json) that CI diffs on spec updates.
//
// Run from the repo root:
//
//	go run ./internal/gen
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/pb33f/libopenapi"
	"github.com/pb33f/libopenapi/datamodel/high/base"
	v3 "github.com/pb33f/libopenapi/datamodel/high/v3"
	"gopkg.in/yaml.v3"

	"github.com/infrabay/peopleforce-cli/internal/registry"
)

type overridesFile struct {
	Operations map[string]opOverride `yaml:"operations"`
}

type opOverride struct {
	Command     string `yaml:"command"`
	Destructive *bool  `yaml:"destructive"`
	Description string `yaml:"description"`
	// ContentType picks the request body to compile when the spec declares
	// several, or forces one it no longer documents (see "add" for fields).
	ContentType string                   `yaml:"content_type"`
	Examples    []string                 `yaml:"examples"`
	Query       map[string]fieldOverride `yaml:"query"`
	Body        map[string]fieldOverride `yaml:"body"`
}

type fieldOverride struct {
	// Flag replaces the derived flag name, e.g. when it collides with a
	// global flag.
	Flag          string `yaml:"flag"`
	Type          string `yaml:"type"`
	Description   string `yaml:"description"`
	FileToDataURI bool   `yaml:"file_to_data_uri"`
	// Skip drops a field the spec declares: one the backend ignores (with
	// evidence from a live call: a flag that looks like it works and silently
	// does nothing is worse than no flag at all), or one that must not be a
	// plain flag. --set and --input can still send the field.
	Skip bool `yaml:"skip"`
	// Guarded makes a request that sets this body field require --yes, on an
	// operation that otherwise does not. Works with and without skip.
	Guarded bool `yaml:"guarded"`
	// Required replaces the spec's required marker. A field wrongly marked
	// required blocks a valid call before it is sent, while a missing marker
	// only costs an HTTP 4xx that names the field.
	Required *bool `yaml:"required"`
	// Add declares a parameter the backend accepts but the spec omits. It
	// needs a type, and fails once the spec declares the parameter itself.
	Add bool `yaml:"add"`
}

// target is one API version: its inputs, its outputs and the names of the
// generated variables.
type target struct {
	spec, overrides, out, golden string
	infoVar, opsVar              string
	// namespace prefixes every curated command of this version.
	namespace string
}

var targets = []target{
	{
		spec:      "internal/spec/peopleforce-openapi.json",
		overrides: "internal/spec/overrides.yaml",
		out:       "internal/registry/registry.gen.go",
		golden:    "testdata/golden/commands.json",
		infoVar:   "Info", opsVar: "Ops",
	},
	{
		spec:      "internal/spec/peopleforce-openapi-v4.json",
		overrides: "internal/spec/overrides-v4.yaml",
		out:       "internal/registry/registry_v4.gen.go",
		golden:    "testdata/golden/commands-v4.json",
		infoVar:   "InfoV4", opsVar: "OpsV4",
		namespace: "v4 ",
	},
}

func main() {
	root := flag.String("root", ".", "repository root")
	flag.Parse()
	for _, t := range targets {
		generate(*root, t)
	}
}

func generate(root string, t target) {
	outPath := filepath.Join(root, t.out)
	goldenPath := filepath.Join(root, t.golden)

	specBytes, err := os.ReadFile(filepath.Join(root, t.spec))
	if err != nil {
		log.Fatalf("reading spec: %v", err)
	}
	ovBytes, err := os.ReadFile(filepath.Join(root, t.overrides))
	if err != nil {
		log.Fatalf("reading overrides: %v", err)
	}
	var overrides overridesFile
	// KnownFields makes a misspelled key ("destructve", "file_to_data_url") a
	// build failure instead of a silent no-op that ships a binary missing the
	// --yes guard or the data-URI encoding.
	dec := yaml.NewDecoder(bytes.NewReader(ovBytes))
	dec.KnownFields(true)
	if err := dec.Decode(&overrides); err != nil {
		log.Fatalf("parsing %s: %v", t.overrides, err)
	}

	doc, err := libopenapi.NewDocument(specBytes)
	if err != nil {
		log.Fatalf("parsing %s: %v", t.spec, err)
	}
	model, err := doc.BuildV3Model()
	if err != nil {
		log.Fatalf("building v3 model: %v", err)
	}

	meta, ops, err := compile(&model.Model, overrides, t.namespace)
	if err != nil {
		log.Fatalf("compiling %s with %s: %v", t.spec, t.overrides, err)
	}

	src, err := emit(t, meta, ops)
	if err != nil {
		log.Fatalf("emitting %s: %v", t.out, err)
	}
	if err := os.WriteFile(outPath, src, 0o644); err != nil {
		log.Fatalf("writing %s: %v", outPath, err)
	}

	golden, err := json.MarshalIndent(struct {
		Meta registry.Meta
		Ops  []registry.Op
	}{meta, ops}, "", "  ")
	if err != nil {
		log.Fatalf("marshaling golden snapshot: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(goldenPath), 0o755); err != nil {
		log.Fatalf("creating golden dir: %v", err)
	}
	if err := os.WriteFile(goldenPath, append(golden, '\n'), 0o644); err != nil {
		log.Fatalf("writing %s: %v", goldenPath, err)
	}

	curated := 0
	for _, op := range ops {
		if op.Command != "" {
			curated++
		}
	}
	fmt.Printf("registry: %d operations (%d curated) → %s\n", len(ops), curated, outPath)
}

var methodOrder = []string{"GET", "POST", "PUT", "PATCH", "DELETE"}

func compile(model *v3.Document, overrides overridesFile, namespace string) (registry.Meta, []registry.Op, error) {
	meta := registry.Meta{
		SpecTitle:   model.Info.Title,
		SpecVersion: model.Info.Version,
	}
	if len(model.Servers) > 0 {
		meta.BaseURL = strings.TrimSuffix(model.Servers[0].URL, "/")
	}

	usedOverrides := map[string]bool{}
	var ops []registry.Op

	for pair := model.Paths.PathItems.First(); pair != nil; pair = pair.Next() {
		path := pair.Key()
		item := pair.Value()
		byMethod := map[string]*v3.Operation{
			"GET": item.Get, "POST": item.Post, "PUT": item.Put,
			"PATCH": item.Patch, "DELETE": item.Delete,
		}
		for _, method := range methodOrder {
			specOp := byMethod[method]
			if specOp == nil {
				continue
			}
			key := method + " " + path
			ov := overrides.Operations[key]
			if _, ok := overrides.Operations[key]; ok {
				usedOverrides[key] = true
			}
			if ov.Destructive == nil && needsGuardDecision(method, path) {
				return meta, nil, fmt.Errorf("%s: terminations, activations and bulk writes need an explicit destructive: true or false in the overrides", key)
			}
			op, err := compileOp(method, path, item, specOp, ov)
			if err != nil {
				return meta, nil, fmt.Errorf("%s: %w", key, err)
			}
			ops = append(ops, op)
		}
	}

	// Every override must have matched a real operation.
	var unknown []string
	for key := range overrides.Operations {
		if !usedOverrides[key] {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return meta, nil, fmt.Errorf("the overrides reference unknown operations:\n  %s",
			strings.Join(unknown, "\n  "))
	}

	// Curated command paths must be unique, must not shadow a built-in, and
	// must not be a strict prefix of another (a leaf and a group cannot share
	// a name — the second registration silently wins).
	seen := map[string]string{}
	for _, op := range ops {
		if op.Command == "" {
			continue
		}
		key := op.Method + " " + op.Path
		if prev, dup := seen[op.Command]; dup {
			return meta, nil, fmt.Errorf("command %q mapped to both %s and %s", op.Command, prev, key)
		}
		if err := checkReservedCommand(op.Command, namespace); err != nil {
			return meta, nil, fmt.Errorf("%s: %w", key, err)
		}
		seen[op.Command] = key
	}
	for cmd := range seen {
		for other := range seen {
			if cmd != other && strings.HasPrefix(other, cmd+" ") {
				return meta, nil, fmt.Errorf("command %q is both a leaf (%s) and the prefix of %q; "+
					"rename one in the overrides", cmd, seen[cmd], other)
			}
		}
	}

	meta.OpCount = len(ops)
	return meta, ops, nil
}

// needsGuardDecision reports whether an operation is too far-reaching for the
// default guard (--yes for DELETE only): a spec refresh that adds one must not
// ship it unguarded just because nobody looked.
func needsGuardDecision(method, path string) bool {
	return method != "GET" && (strings.HasSuffix(path, "terminate") || strings.HasSuffix(path, "activate") || strings.Contains(path, "bulk"))
}

// queryArrayName returns the wire name of an array query parameter. API v4
// declares arrays without brackets (ids, style form, explode false), while its
// parameter descriptions show ids[]=1&ids[]=2, which is also what v3 takes.
//
// This is the only place that decides it. If the v4 API turns out to want
// ids=1,2, return name unchanged. The flags then take one unchecked
// comma-separated value (--ids 1,2), and of a repeated flag only the last value
// is sent, so also change the "fields[]" key and the examples in
// overrides-v4.yaml, the examples in the docs, and the v4 array tests.
func queryArrayName(name string) string {
	if strings.HasSuffix(name, "[]") {
		return name
	}
	return name + "[]"
}

var pathParamRe = regexp.MustCompile(`\{([^}]+)\}`)

func compileOp(method, path string, item *v3.PathItem, specOp *v3.Operation, ov opOverride) (registry.Op, error) {
	op := registry.Op{
		Command:     ov.Command,
		Method:      method,
		Path:        path,
		Summary:     strings.TrimSpace(specOp.Summary),
		Description: strings.TrimSpace(specOp.Description),
		Envelope:    detectEnvelope(specOp),
		Destructive: method == "DELETE",
		Examples:    ov.Examples,
		BodyKind:    registry.BodyNone,
	}
	if ov.Destructive != nil {
		op.Destructive = *ov.Destructive
	}
	if ov.Description != "" {
		op.Description = ov.Description
	}
	if err := checkOverrideValues(ov); err != nil {
		return op, err
	}
	if op.Summary == "" {
		op.Summary = strings.ToLower(method) + " " + path
	}

	for _, m := range pathParamRe.FindAllStringSubmatch(path, -1) {
		op.PathParams = append(op.PathParams, m[1])
	}

	// Query params: path-item level first, op level second (op wins on name).
	params := map[string]*v3.Parameter{}
	var order []string
	for _, src := range [][]*v3.Parameter{item.Parameters, specOp.Parameters} {
		for _, p := range src {
			if p == nil || p.In != "query" {
				continue
			}
			if _, exists := params[p.Name]; !exists {
				order = append(order, p.Name)
			}
			params[p.Name] = p
		}
	}
	for _, name := range order {
		p := params[name]
		if s := schemaOf(p.Schema); s != nil && slices.Contains(s.Type, "array") {
			name = queryArrayName(name)
		}
		// A repeatable flag takes one element at a time, so its type and enum
		// are those of the array's items.
		repeatable := strings.HasSuffix(name, "[]")
		schema := schemaOf(p.Schema)
		if repeatable {
			schema = elementSchema(schema)
		}
		desc := strings.TrimSpace(p.Description)
		if desc == "" {
			desc = strings.TrimSpace(schemaDescription(schemaOf(p.Schema)))
		}
		q := registry.Param{
			WireName:    name,
			Flag:        flagName(name),
			Type:        schemaParamType(schema),
			Repeatable:  repeatable,
			Required:    p.Required != nil && *p.Required,
			Enum:        enumValues(schema),
			Description: desc,
		}
		if fo, ok := ov.Query[name]; ok {
			if fo.Add {
				return op, fmt.Errorf("query override %q sets add, but the spec declares the parameter", name)
			}
			// fieldOverride is shared with the body: map, but these two keys are
			// only read while compiling body fields. KnownFields validation
			// accepts them here, so without this guard `skip: true` under query:
			// keeps shipping the flag it was written to remove.
			if fo.Skip {
				return op, fmt.Errorf("query override %q sets skip, which is only honoured for body fields", name)
			}
			if fo.FileToDataURI {
				return op, fmt.Errorf("query override %q sets file_to_data_uri, which is only honoured for body fields", name)
			}
			if fo.Guarded {
				return op, fmt.Errorf("query override %q sets guarded, which is only honoured for body fields", name)
			}
			if fo.Flag != "" {
				q.Flag = fo.Flag
			}
			if fo.Type != "" {
				q.Type = registry.ParamType(fo.Type)
			}
			if fo.Description != "" {
				q.Description = fo.Description
			}
			if fo.Required != nil {
				q.Required = *fo.Required
			}
		}
		if name == "page" {
			op.Paginated = true
		}
		op.Query = append(op.Query, q)
	}
	for _, name := range addedFields(ov.Query) {
		fo := ov.Query[name]
		if fo.Type == "" || fo.Skip || fo.FileToDataURI || fo.Guarded {
			return op, fmt.Errorf("query override %q with add needs a type, and none of skip, file_to_data_uri and guarded", name)
		}
		if name == "page" {
			op.Paginated = true
		}
		op.Query = append(op.Query, registry.Param{
			WireName:    name,
			Flag:        overriddenFlag(name, fo),
			Type:        registry.ParamType(fo.Type),
			Repeatable:  strings.HasSuffix(name, "[]"),
			Required:    fo.Required != nil && *fo.Required,
			Description: fo.Description,
		})
	}

	skipped, err := compileBody(&op, specOp, ov)
	if err != nil {
		return op, err
	}
	if err := checkFieldOverrides(&op, ov, skipped); err != nil {
		return op, err
	}
	if op.GuardedFields, err = guardedFields(&op, ov); err != nil {
		return op, err
	}
	if err := checkFlagCollisions(&op, ov.Body); err != nil {
		return op, err
	}
	return op, nil
}

// checkFieldOverrides rejects query:/body: keys that match no compiled
// parameter, and file-typed fields in a JSON body that lack the data-URI
// encoding. Operation keys are already validated in compile(); field keys
// were not, so a field renamed upstream silently dropped its override — and
// losing file_to_data_uri makes the flag advertise "@path" while posting the
// literal string.
func checkFieldOverrides(op *registry.Op, ov opOverride, skippedBody []string) error {
	unmatched := func(names map[string]bool, keys map[string]fieldOverride, kind string) error {
		var unknown []string
		for k := range keys {
			if !names[k] {
				unknown = append(unknown, k)
			}
		}
		if len(unknown) == 0 {
			return nil
		}
		sort.Strings(unknown)
		return fmt.Errorf("%s override(s) match no %s field of this operation: %s",
			kind, kind, strings.Join(unknown, ", "))
	}
	queryNames := map[string]bool{}
	for _, p := range op.Query {
		queryNames[p.WireName] = true
	}
	if err := unmatched(queryNames, ov.Query, "query"); err != nil {
		return err
	}
	bodyNames := map[string]bool{}
	for _, f := range op.Body {
		bodyNames[f.Name] = true
	}
	// A skipped field matched a real spec property, it just did not survive
	// into the registry — it must not be reported as an unknown override key.
	for _, n := range skippedBody {
		bodyNames[n] = true
	}
	if err := unmatched(bodyNames, ov.Body, "body"); err != nil {
		return err
	}

	// A multipart form has no encoding for nested values: arrays travel as
	// repeated name[] parts, and objects are rejected at runtime.
	if op.BodyKind == registry.BodyMultipart {
		for _, f := range op.Body {
			if f.Type == registry.TypeArray || f.Type == registry.TypeObject {
				return fmt.Errorf("body field %q is an %s in a multipart form: skip it, and add %q for an array", f.Name, f.Type, f.Name+"[]")
			}
		}
	}

	// Only curated operations register body flags; uncurated ones are reached
	// through `api call`, which takes raw JSON and never expands @path.
	if op.Command == "" || op.BodyKind != registry.BodyJSON {
		return nil
	}
	for _, f := range op.Body {
		if f.Type == registry.TypeFile && !f.FileToDataURI {
			return fmt.Errorf("body field %q is file-typed inside a JSON body: set file_to_data_uri: true "+
				"under body.%s, or the --%s flag will send the literal @path string", f.Name, f.Name, f.Flag)
		}
	}
	return nil
}

func compileBody(op *registry.Op, specOp *v3.Operation, ov opOverride) (skipped []string, _ error) {
	if op.Method == "GET" { // never takes a body here, whatever the spec says
		if ov.ContentType != "" {
			return nil, errors.New("content_type is set on a GET operation")
		}
		return nil, nil
	}
	mediaType, media, err := requestMedia(specOp, ov.ContentType)
	if err != nil || mediaType == "" {
		return nil, err
	}

	switch {
	case strings.HasPrefix(mediaType, "application/json"):
		op.BodyKind = registry.BodyJSON
	case strings.HasPrefix(mediaType, "multipart/form-data"):
		op.BodyKind = registry.BodyMultipart
	default:
		return nil, fmt.Errorf("unsupported request content type %q", mediaType)
	}

	added := func() error {
		for _, name := range addedFields(ov.Body) {
			fo := ov.Body[name]
			if fo.Type == "" || fo.Skip {
				return fmt.Errorf("body override %q with add needs a type and no skip", name)
			}
			op.Body = append(op.Body, registry.BodyField{
				Name:          name,
				Flag:          overriddenFlag(name, fo),
				Type:          registry.ParamType(fo.Type),
				Required:      fo.Required != nil && *fo.Required,
				Description:   fo.Description,
				Repeatable:    strings.HasSuffix(name, "[]"),
				FileToDataURI: fo.FileToDataURI,
			})
		}
		return nil
	}
	schema := schemaOf(media.Schema)
	if schema == nil || schema.Properties == nil {
		return nil, added()
	}
	required := map[string]bool{}
	for _, r := range schema.Required {
		required[r] = true
	}
	for pair := schema.Properties.First(); pair != nil; pair = pair.Next() {
		name := pair.Key()
		if name == "" {
			continue
		}
		fieldSchema := schemaOf(pair.Value())
		desc := strings.TrimSpace(schemaDescription(fieldSchema))
		if strings.HasSuffix(name, "[]") {
			fieldSchema = elementSchema(fieldSchema)
		}
		f := registry.BodyField{
			Name:        name,
			Flag:        flagName(name),
			Type:        schemaParamType(fieldSchema),
			Required:    required[name],
			Enum:        enumValues(fieldSchema),
			Description: desc,
			Repeatable:  strings.HasSuffix(name, "[]"),
		}
		if fo, ok := ov.Body[name]; ok {
			if fo.Add {
				return nil, fmt.Errorf("body override %q sets add, but the spec declares the field", name)
			}
			if fo.Skip {
				skipped = append(skipped, name)
				continue
			}
			if fo.Flag != "" {
				f.Flag = fo.Flag
			}
			if fo.Type != "" {
				f.Type = registry.ParamType(fo.Type)
			}
			if fo.Description != "" {
				f.Description = fo.Description
			}
			if fo.Required != nil {
				f.Required = *fo.Required
			}
			f.FileToDataURI = fo.FileToDataURI
		}
		op.Body = append(op.Body, f)
	}
	return skipped, added()
}

// requestMedia picks the request body to compile. The CLI sends one content
// type per operation, so a choice between several is made in overrides.yaml
// rather than by declaration order.
func requestMedia(specOp *v3.Operation, want string) (string, *v3.MediaType, error) {
	type body struct {
		name  string
		media *v3.MediaType
	}
	var bodies []body
	if rb := specOp.RequestBody; rb != nil && rb.Content != nil {
		for pair := rb.Content.First(); pair != nil; pair = pair.Next() {
			bodies = append(bodies, body{pair.Key(), pair.Value()})
		}
	}
	switch {
	case len(bodies) == 0 && want != "":
		return "", nil, fmt.Errorf("content_type %q is set, but the spec declares no request body", want)
	case len(bodies) == 0:
		return "", nil, nil
	case want != "":
		for _, b := range bodies {
			if b.name == want {
				return b.name, b.media, nil
			}
		}
		// Forced: an encoding the backend accepts but the spec no longer
		// documents. The documented fields still apply.
		if len(bodies) == 1 {
			return want, bodies[0].media, nil
		}
		return "", nil, fmt.Errorf("content_type %q is none of the declared ones", want)
	case len(bodies) > 1:
		return "", nil, fmt.Errorf("the spec declares %d request content types; pick one with content_type in the overrides", len(bodies))
	}
	return bodies[0].name, bodies[0].media, nil
}

var (
	flagRe     = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	paramTypes = map[registry.ParamType]bool{
		registry.TypeString: true, registry.TypeInteger: true, registry.TypeNumber: true,
		registry.TypeBoolean: true, registry.TypeObject: true, registry.TypeArray: true,
		registry.TypeFile: true,
	}
)

// checkOverrideValues rejects values that would otherwise reach the registry
// as written: a misspelled type silently becomes an unvalidated string flag.
func checkOverrideValues(ov opOverride) error {
	for _, overrides := range []map[string]fieldOverride{ov.Query, ov.Body} {
		for name, fo := range overrides {
			if fo.Type != "" && !paramTypes[registry.ParamType(fo.Type)] {
				return fmt.Errorf("override %q has an unknown type %q", name, fo.Type)
			}
			if fo.Flag != "" && (!flagRe.MatchString(fo.Flag) || reservedFlags[fo.Flag]) {
				return fmt.Errorf("override %q has an invalid or reserved flag %q", name, fo.Flag)
			}
		}
	}
	return nil
}

// guardedFields returns the names of the body overrides that set guarded,
// sorted to keep the generated files deterministic.
func guardedFields(op *registry.Op, ov opOverride) ([]string, error) {
	var names []string
	for name, fo := range ov.Body {
		if fo.Guarded {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	// The check at run time reads the decoded JSON body.
	if op.BodyKind != registry.BodyJSON {
		return nil, errors.New("guarded is only honoured for JSON bodies")
	}
	if op.Destructive {
		return nil, errors.New("guarded has no effect on a destructive operation, which always needs --yes")
	}
	sort.Strings(names)
	return names, nil
}

func overriddenFlag(name string, fo fieldOverride) string {
	if fo.Flag != "" {
		return fo.Flag
	}
	return flagName(name)
}

// addedFields returns the names of the overrides that set add, sorted to keep
// the generated files deterministic.
func addedFields(overrides map[string]fieldOverride) []string {
	var names []string
	for name, fo := range overrides {
		if fo.Add {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// elementSchema returns the items schema of an array, or s itself.
func elementSchema(s *base.Schema) *base.Schema {
	if s != nil && s.Items != nil && s.Items.IsA() {
		if items := schemaOf(s.Items.A); items != nil {
			return items
		}
	}
	return s
}

func schemaOf(sp *base.SchemaProxy) *base.Schema {
	if sp == nil {
		return nil
	}
	return sp.Schema() // nil on build error; callers must tolerate
}

func schemaDescription(s *base.Schema) string {
	if s == nil {
		return ""
	}
	return s.Description
}

// schemaParamType maps a schema to the CLI value type. Binary schemas,
// including oneOf branches, become file fields.
func schemaParamType(s *base.Schema) registry.ParamType {
	if s == nil {
		return registry.TypeString
	}
	if isBinary(s) {
		return registry.TypeFile
	}
	for _, t := range s.Type {
		switch t {
		case "null":
			continue
		case "integer":
			return registry.TypeInteger
		case "number":
			return registry.TypeNumber
		case "boolean":
			return registry.TypeBoolean
		case "array":
			// Arrays of binary/string in multipart become repeatable fields;
			// in JSON bodies they are --set territory.
			if s.Items != nil && s.Items.IsA() {
				if isBinary(schemaOf(s.Items.A)) {
					return registry.TypeFile
				}
			}
			return registry.TypeArray
		case "object":
			return registry.TypeObject
		case "string":
			return registry.TypeString
		}
	}
	return registry.TypeString
}

// isBinary looks one oneOf level deep: branches may refer back to s.
func isBinary(s *base.Schema) bool {
	if s == nil {
		return false
	}
	if isRawFile(s) {
		return true
	}
	for _, of := range s.OneOf {
		if sub := schemaOf(of); sub != nil && isRawFile(sub) {
			return true
		}
	}
	return false
}

// isRawFile recognises the 3.0 spelling of a file part (format: binary) and
// the 3.1+ one: a media type without a content encoding such as base64.
func isRawFile(s *base.Schema) bool {
	return s.Format == "binary" || (s.ContentMediaType != "" && s.ContentEncoding == "")
}

func enumValues(s *base.Schema) []string {
	if s == nil || len(s.Enum) == 0 {
		return nil
	}
	vals := make([]string, 0, len(s.Enum))
	for _, n := range s.Enum {
		if n != nil && n.Value != "" {
			vals = append(vals, n.Value)
		}
	}
	return vals
}

// detectEnvelope classifies the documented 2xx response shape. Informational
// only — the runtime normalizer inspects actual JSON.
func detectEnvelope(specOp *v3.Operation) registry.EnvelopeKind {
	if specOp.Responses == nil || specOp.Responses.Codes == nil {
		return registry.EnvelopeUnknown
	}
	saw2xx := false
	for pair := specOp.Responses.Codes.First(); pair != nil; pair = pair.Next() {
		code := pair.Key()
		if len(code) != 3 || code[0] != '2' {
			continue
		}
		saw2xx = true
		resp := pair.Value()
		if resp == nil || resp.Content == nil {
			continue
		}
		for mt := resp.Content.First(); mt != nil; mt = mt.Next() {
			schema := schemaOf(mt.Value().Schema)
			if schema == nil || schema.Properties == nil {
				continue
			}
			has := func(key string) bool {
				_, ok := schema.Properties.Get(key)
				return ok
			}
			switch {
			case has("records"):
				return registry.EnvelopeBulk
			case has("data") && has("metadata"):
				return registry.EnvelopeList
			case has("data"):
				return registry.EnvelopeSingle
			default:
				return registry.EnvelopeBare
			}
		}
	}
	if saw2xx {
		return registry.EnvelopeNone
	}
	return registry.EnvelopeUnknown
}

// flagName converts a literal wire name to a CLI flag:
// "employee_ids[]" → "employee-ids", "hired_on[gte]" → "hired-on-gte".
func flagName(wire string) string {
	s := strings.TrimSuffix(wire, "[]")
	s = strings.NewReplacer("[", "-", "]", "", "_", "-", ".", "-").Replace(s)
	s = strings.Trim(strings.ToLower(s), "-")
	return s
}

// reservedCommands are command paths the runtime mounts itself (see
// NewRoot in internal/command). A curated command that lands on one of these
// silently shadows it — `api ops` would issue an HTTP request instead of
// dumping the operation table — so the generator refuses. Top-level names are
// reserved wholesale: everything under them belongs to the built-in tree.
var reservedCommandRoots = map[string]bool{
	"api": true, "auth": true, "config": true, "skill": true,
	"commands": true, "version": true, "agents-md": true,
	"help": true, "completion": true, "v4": true,
}

// reservedCommandPaths are individual built-ins mounted inside a group that
// curated commands otherwise share.
var reservedCommandPaths = map[string]bool{
	"employees bulk-update": true,
}

func checkReservedCommand(command, namespace string) error {
	command, ok := strings.CutPrefix(command, namespace)
	if !ok {
		return fmt.Errorf("command %q must start with %q", command, namespace)
	}
	if reservedCommandPaths[command] {
		return fmt.Errorf("command %q is mounted by the CLI itself; rename it in the overrides", command)
	}
	root, _, _ := strings.Cut(command, " ")
	if reservedCommandRoots[root] {
		return fmt.Errorf("command %q lives under the built-in %q tree; rename it in the overrides", command, root)
	}
	return nil
}

// reservedFlags are global/persistent flag names the builder claims.
var reservedFlags = map[string]bool{
	"help": true, "output": true, "jq": true, "raw": true, "fields": true,
	"api-key": true, "api-url": true, "profile": true,
	"all": true, "max-pages": true, "yes": true, "dry-run": true,
	"input": true, "set": true, "max-retries": true, "timeout": true,
	"verbose": true, "version": true,
}

func checkFlagCollisions(op *registry.Op, body map[string]fieldOverride) error {
	seen := map[string]string{}
	claim := func(flag, what string) error {
		if reservedFlags[flag] {
			return fmt.Errorf("%s flag --%s collides with a reserved global flag; rename it in the overrides", what, flag)
		}
		if prev, dup := seen[flag]; dup {
			return fmt.Errorf("flag --%s derived for both %s and %s; disambiguate in the overrides", flag, prev, what)
		}
		seen[flag] = what
		return nil
	}
	for i := range op.Query {
		if err := claim(op.Query[i].Flag, "query param "+op.Query[i].WireName); err != nil {
			return err
		}
	}
	for i := range op.Body {
		f := &op.Body[i]
		// A name chosen in overrides.yaml is never changed behind its back.
		if _, dup := seen[f.Flag]; (dup || reservedFlags[f.Flag]) && body[f.Name].Flag == "" {
			f.Flag = "body-" + f.Flag // rare: body field shadowed by a query param or global
		}
		if err := claim(f.Flag, "body field "+f.Name); err != nil {
			return err
		}
	}
	return nil
}

// emit renders the registry as formatted Go source.
func emit(t target, meta registry.Meta, ops []registry.Op) ([]byte, error) {
	var b bytes.Buffer
	fmt.Fprintf(&b, `// Code generated by internal/gen from %s. DO NOT EDIT.
package registry

var %s = Meta{SpecTitle: %q, SpecVersion: %q, BaseURL: %q, OpCount: %d}

var %s = []Op{
`, t.spec, t.infoVar, meta.SpecTitle, meta.SpecVersion, meta.BaseURL, meta.OpCount, t.opsVar)

	for _, op := range ops {
		b.WriteString("\t{\n")
		if op.Command != "" {
			fmt.Fprintf(&b, "\t\tCommand: %q,\n", op.Command)
		}
		fmt.Fprintf(&b, "\t\tMethod: %q,\n", op.Method)
		fmt.Fprintf(&b, "\t\tPath: %q,\n", op.Path)
		fmt.Fprintf(&b, "\t\tSummary: %q,\n", op.Summary)
		if op.Description != "" {
			fmt.Fprintf(&b, "\t\tDescription: %q,\n", op.Description)
		}
		if len(op.PathParams) > 0 {
			fmt.Fprintf(&b, "\t\tPathParams: %s,\n", strSlice(op.PathParams))
		}
		if len(op.Query) > 0 {
			b.WriteString("\t\tQuery: []Param{\n")
			for _, q := range op.Query {
				fmt.Fprintf(&b, "\t\t\t{WireName: %q, Flag: %q, Type: %q", q.WireName, q.Flag, q.Type)
				if q.Repeatable {
					b.WriteString(", Repeatable: true")
				}
				if q.Required {
					b.WriteString(", Required: true")
				}
				if len(q.Enum) > 0 {
					fmt.Fprintf(&b, ", Enum: %s", strSlice(q.Enum))
				}
				if q.Description != "" {
					fmt.Fprintf(&b, ", Description: %q", q.Description)
				}
				b.WriteString("},\n")
			}
			b.WriteString("\t\t},\n")
		}
		if len(op.Body) > 0 {
			b.WriteString("\t\tBody: []BodyField{\n")
			for _, f := range op.Body {
				fmt.Fprintf(&b, "\t\t\t{Name: %q, Flag: %q, Type: %q", f.Name, f.Flag, f.Type)
				if f.Repeatable {
					b.WriteString(", Repeatable: true")
				}
				if f.Required {
					b.WriteString(", Required: true")
				}
				if len(f.Enum) > 0 {
					fmt.Fprintf(&b, ", Enum: %s", strSlice(f.Enum))
				}
				if f.Description != "" {
					fmt.Fprintf(&b, ", Description: %q", f.Description)
				}
				if f.FileToDataURI {
					b.WriteString(", FileToDataURI: true")
				}
				b.WriteString("},\n")
			}
			b.WriteString("\t\t},\n")
		}
		if op.BodyKind != registry.BodyNone {
			fmt.Fprintf(&b, "\t\tBodyKind: %q,\n", op.BodyKind)
		} else {
			fmt.Fprintf(&b, "\t\tBodyKind: %q,\n", registry.BodyNone)
		}
		fmt.Fprintf(&b, "\t\tEnvelope: %q,\n", op.Envelope)
		if op.Paginated {
			b.WriteString("\t\tPaginated: true,\n")
		}
		if op.Destructive {
			b.WriteString("\t\tDestructive: true,\n")
		}
		if len(op.GuardedFields) > 0 {
			fmt.Fprintf(&b, "\t\tGuardedFields: %s,\n", strSlice(op.GuardedFields))
		}
		if len(op.Examples) > 0 {
			fmt.Fprintf(&b, "\t\tExamples: %s,\n", strSlice(op.Examples))
		}
		b.WriteString("\t},\n")
	}
	b.WriteString("}\n")

	return format.Source(b.Bytes())
}

func strSlice(ss []string) string {
	parts := make([]string, len(ss))
	for i, s := range ss {
		parts[i] = fmt.Sprintf("%q", s)
	}
	return "[]string{" + strings.Join(parts, ", ") + "}"
}
