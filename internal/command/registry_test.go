package command

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/infrabay/peopleforce-cli/internal/registry"
)

// The registry is the compiled contract with the spec: every operation
// mapped, curated commands mounted, golden snapshot in sync.
func TestRegistryCoversWholeSpec(t *testing.T) {
	if registry.Info.OpCount != len(registry.Ops) {
		t.Errorf("Info.OpCount = %d, len(Ops) = %d", registry.Info.OpCount, len(registry.Ops))
	}
	if len(registry.Ops) != 280 {
		t.Errorf("expected 280 operations from the vendored spec, got %d — regenerate with `make generate` and review the golden diff", len(registry.Ops))
	}

	curated := 0
	for i := range registry.Ops {
		op := &registry.Ops[i]
		if op.Command != "" {
			curated++
		}
		if op.Method == "DELETE" && !op.Destructive {
			t.Errorf("%s %s: DELETE must be destructive", op.Method, op.Path)
		}
		for _, q := range op.Query {
			if strings.ContainsAny(q.Flag, "[]_") {
				t.Errorf("%s %s: flag %q not normalized", op.Method, op.Path, q.Flag)
			}
			if strings.HasSuffix(q.WireName, "[]") && !q.Repeatable {
				t.Errorf("%s %s: %q must be repeatable", op.Method, op.Path, q.WireName)
			}
		}
	}
	if curated < 76 {
		t.Errorf("curated commands = %d, expected >= 76", curated)
	}
}

func TestV4RegistryCoversWholeSpec(t *testing.T) {
	if registry.InfoV4.OpCount != 74 || len(registry.OpsV4) != 74 {
		t.Errorf("expected 74 v4 operations, got OpCount %d and %d ops — regenerate with `make generate` and review the golden diff",
			registry.InfoV4.OpCount, len(registry.OpsV4))
	}
	curated := 0
	for i := range registry.OpsV4 {
		op := &registry.OpsV4[i]
		if op.Method == "DELETE" && !op.Destructive {
			t.Errorf("%s %s: DELETE must be destructive", op.Method, op.Path)
		}
		for _, q := range op.Query {
			if q.Type == registry.TypeArray || strings.HasSuffix(q.WireName, "[]") != q.Repeatable {
				t.Errorf("%s %s: array %q must be a repeatable name[]", op.Method, op.Path, q.WireName)
			}
		}
		if op.Command == "" {
			continue
		}
		curated++
		if op.Method != "GET" || !strings.HasPrefix(op.Command, "v4 ") {
			t.Errorf("%s %s: command %q must be a read under v4", op.Method, op.Path, op.Command)
		}
	}
	if curated != 15 {
		t.Errorf("curated v4 commands = %d, expected 15", curated)
	}
}

// Paginated gates --all, and the resume hint an interrupted --all prints tells
// the operator to re-run with --page. Nothing registers that flag except the
// query param, so a paginated op without one advertises a flag cobra rejects.
func TestPaginatedOpsExposePageParam(t *testing.T) {
	paginated := 0
	for i := range registry.Ops {
		op := &registry.Ops[i]
		if !op.Paginated {
			continue
		}
		paginated++
		hasPage := false
		for _, q := range op.Query {
			if q.WireName == "page" {
				hasPage = true
				break
			}
		}
		if !hasPage {
			t.Errorf("%s %s: Paginated but no page query param", op.Method, op.Path)
		}
	}
	// 72 operations declare ?page=; overrides.yaml adds it to /leave_policies.
	if paginated != 73 {
		t.Errorf("paginated operations = %d, expected 73", paginated)
	}
}

func TestGoldenSnapshotInSync(t *testing.T) {
	checkGolden(t, "commands.json", registry.V3)
	checkGolden(t, "commands-v4.json", registry.V4)
}

func checkGolden(t *testing.T, name string, api registry.API) {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/golden/" + name)
	if err != nil {
		t.Fatalf("golden snapshot missing — run `make generate`: %v", err)
	}
	var golden struct {
		Meta registry.Meta
		Ops  []registry.Op
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}

	current, err := json.Marshal(struct {
		Meta registry.Meta
		Ops  []registry.Op
	}{api.Info, api.Ops})
	if err != nil {
		t.Fatal(err)
	}
	goldenNorm, err := json.Marshal(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(current, goldenNorm) {
		t.Errorf("the registry and testdata/golden/%s are out of sync — run `make generate`", name)
	}
}

// `peopleforce commands` is the one-call onboarding surface; its structure
// is a contract agents rely on.
func TestCommandsDumpContract(t *testing.T) {
	stdout, stderr, code := runCLI(t, "", "commands")
	if code != 0 {
		t.Fatalf("exit = %d, stderr: %s", code, stderr)
	}
	// Meta commands honor the same {"data": ...} envelope as API responses.
	var wrapper struct {
		Data commandInfo `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &wrapper); err != nil {
		t.Fatalf("commands output is not valid JSON: %v", err)
	}
	tree := wrapper.Data
	if tree.Name != "peopleforce" || len(tree.Subcommands) == 0 {
		t.Fatalf("unexpected tree root: %+v", tree.Name)
	}

	var walk func(c commandInfo) int
	walk = func(c commandInfo) int {
		if c.Path == "" || c.Name == "" {
			t.Errorf("node missing path/name: %+v", c)
		}
		n := 1
		for _, sub := range c.Subcommands {
			if !strings.HasPrefix(sub.Path, c.Path+" ") {
				t.Errorf("subcommand path %q does not extend parent %q", sub.Path, c.Path)
			}
			n += walk(sub)
		}
		return n
	}
	total := walk(tree)
	if total < 80 {
		t.Errorf("command tree has %d nodes, expected at least 80 (65 curated ops + groups + meta)", total)
	}

	// Key agent entry points must exist.
	for _, path := range []string{
		"peopleforce employees list",
		"peopleforce api call",
		"peopleforce api ops",
		"peopleforce auth status",
	} {
		if !treeContains(tree, path) {
			t.Errorf("command %q missing from dump", path)
		}
	}
}

func treeContains(c commandInfo, path string) bool {
	if c.Path == path {
		return true
	}
	for _, sub := range c.Subcommands {
		if treeContains(sub, path) {
			return true
		}
	}
	return false
}
