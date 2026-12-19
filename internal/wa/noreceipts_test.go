package wa

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// forbiddenSelectors are the whatsmeow methods and receipt types that would
// tell contacts the user read a message or is online: no code may call or
// reference them. SendAppState is banned outright: no code needs it, and a
// syntax check cannot see which patch is sent. DangerousInternals is banned
// too: it sends raw nodes, a read receipt among them.
var forbiddenSelectors = []string{
	"MarkRead", "SendPresence", "SendChatPresence", "SubscribePresence", "SetPassive",
	"SetForceActiveDeliveryReceipts", "SendAppState", "DangerousInternals",
	"ReceiptTypeRead", "ReceiptTypeReadSelf", "ReceiptTypePlayed",
}

// reflectSelectors would reach a forbidden method by name, out of the gate's
// sight: MethodByName is banned everywhere, Method in files importing reflect.
var reflectSelectors = []string{"MethodByName", "reflect.Method"}

// containerRule allows a selector only in the listed files: everything that
// builds a whatsmeow device or client must go through the encrypting wrapper
// (securestore), which only these files apply.
type containerRule struct {
	selector string
	allowed  []string
}

var containerRules = []containerRule{
	// The store opens whatsmeow's container; the wa package wraps it (OpenContainer);
	// rekey only upgrades the schema before rewriting sealed columns in SQL.
	{"WhatsmeowContainer", []string{"internal/store/whatsmeow.go", "internal/wa/client.go", "cmd/whatsapp-mcp/rekey.go"}},
	{"NewWithDB", []string{"internal/store/whatsmeow.go"}},
	{"go.mau.fi/whatsmeow.NewClient", []string{"internal/wa/client.go"}},
	{"WrapContainer", []string{"internal/wa/client.go", "internal/wa/securestore/container.go"}},
	// whatsmeow's Container.LIDMap is one table and one cache for every account
	// of the server: reading or writing it crosses the tenant boundary (audit
	// finding WA-1). Devices hold the account's own store (store.AccountLIDs);
	// no file may name the shared one, so no allowed list.
	{"LIDMap", nil},
}

// gateFixtures are the positive controls: together they must trip every rule.
var gateFixtures = []string{"internal/wa/testdata/gate_fixture.go", "internal/wa/testdata/gate_fixture_alias.go"}

// repoRoot walks up from the package directory to the directory holding go.mod.
func repoRoot(t *testing.T) string {
	t.Helper()

	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}

	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the package directory")
		}

		dir = parent
	}
}

// selectorsIn returns every selector name used in the Go file at path (calls
// and plain references alike, build tags ignored). When the selector's left
// side is a plain identifier it adds "ident.Name"; when that identifier names
// an import, under its own name or an alias, it adds "importpath.Name" too, so
// an aliased import cannot hide a call. A file importing reflect also gets
// "reflect.Method" for any Method selector.
func selectorsIn(t *testing.T, path string) []string {
	t.Helper()

	f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}

	imports := make(map[string]string) // local name -> import path
	usesReflect := false

	for _, imp := range f.Imports {
		path := strings.Trim(imp.Path.Value, `"`)
		name := path[strings.LastIndex(path, "/")+1:]

		if imp.Name != nil {
			name = imp.Name.Name
		}

		imports[name] = path
		usesReflect = usesReflect || path == "reflect"
	}

	var names []string

	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}

		names = append(names, sel.Sel.Name)

		if x, ok := sel.X.(*ast.Ident); ok {
			names = append(names, x.Name+"."+sel.Sel.Name)
			if path, ok := imports[x.Name]; ok {
				names = append(names, path+"."+sel.Sel.Name)
			}
		}

		if usesReflect && sel.Sel.Name == "Method" {
			names = append(names, "reflect.Method")
		}

		return true
	})

	return names
}

// nonTestGoFiles lists every non-test Go file under root, relative to it,
// skipping testdata, node_modules, dist and hidden directories.
func nonTestGoFiles(t *testing.T, root string) []string {
	t.Helper()

	var files []string

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			name := d.Name()
			if path != root && (name == "testdata" || name == "node_modules" || name == "dist" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}

			// spike/ is a gitignored local scratch directory that may exist on one machine only.
			if path == filepath.Join(root, "spike") {
				return filepath.SkipDir
			}

			return nil
		}

		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}

			files = append(files, filepath.ToSlash(rel))
		}

		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}

	return files
}

func forbiddenIn(names []string) []string {
	var hits []string

	for _, n := range names {
		if slices.Contains(forbiddenSelectors, n) || slices.Contains(reflectSelectors, n) {
			hits = append(hits, n)
		}
	}

	return hits
}

// fixtureSelectors returns the selectors of every gate fixture.
func fixtureSelectors(t *testing.T, root string) map[string][]string {
	t.Helper()

	out := make(map[string][]string)
	for _, rel := range gateFixtures {
		out[rel] = selectorsIn(t, filepath.Join(root, rel))
	}

	return out
}

func TestNoReadReceiptCalls(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)

	files := nonTestGoFiles(t, root)
	if !slices.Contains(files, "internal/wa/securestore/container.go") || !slices.Contains(files, "internal/wa/client.go") {
		t.Fatalf("positive control: the walk missed known files, got %d files", len(files))
	}

	for _, rel := range files {
		if hits := forbiddenIn(selectorsIn(t, filepath.Join(root, rel))); len(hits) > 0 {
			t.Errorf("%s uses read-receipt or presence calls: %v", rel, hits)
		}
	}

	var fixture []string
	for _, names := range fixtureSelectors(t, root) {
		fixture = append(fixture, forbiddenIn(names)...)
	}

	for _, name := range slices.Concat(forbiddenSelectors, reflectSelectors) {
		if !slices.Contains(fixture, name) {
			t.Errorf("positive control: the fixtures' %s was not flagged", name)
		}
	}
}

func containerViolations(rel string, names []string) []string {
	var hits []string

	for _, r := range containerRules {
		if slices.Contains(names, r.selector) && !slices.Contains(r.allowed, rel) {
			hits = append(hits, r.selector)
		}
	}

	return hits
}

func TestOnlyWrappedWhatsmeowContainer(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)

	for _, rel := range nonTestGoFiles(t, root) {
		if hits := containerViolations(rel, selectorsIn(t, filepath.Join(root, rel))); len(hits) > 0 {
			t.Errorf("%s reaches whatsmeow's container or client outside the wrapper: %v", rel, hits)
		}
	}

	var fixture []string
	for rel, names := range fixtureSelectors(t, root) {
		fixture = append(fixture, containerViolations(rel, names)...)
	}

	for _, r := range containerRules {
		if !slices.Contains(fixture, r.selector) {
			t.Errorf("positive control: the fixture's %s was not flagged", r.selector)
		}
	}
}
