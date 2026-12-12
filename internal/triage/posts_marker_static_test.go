package triage

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"strings"
	"testing"

	"agent-overflow/internal/store"
)

// wholeRowWritesWithoutPostsMark are the store methods taking a whole row
// that the router may call without markPostsRow, each with its reason.
var wholeRowWritesWithoutPostsMark = map[string]string{
	"ProbeWireItem":             "reads: it compares a row with history and writes nothing",
	"ListFirstChildWireAnchors": "reads: it lists rows by a child's position and writes nothing",
	"PlaceUserItemsAfterBoundary": "places a confirmed message in its turn; commitUserConfirmation passes the " +
		"turn's posts value, which the placement writes (TestPostsTurnPlacedWakeIsMarked)",
	"InsertPost": "writes only a row at PostsPost, which it checks (TestInsertPostRefusesWhatIsNotAPost)",
}

// TestWholeRowWritesMarkPostsRows holds the posts column's write rule: a
// router function that hands the store a whole row (a *store.Store method
// taking a store.Item or []store.Item) calls markPostsRow, or the method is
// listed above with the reason it need not. A store writer added later and
// used here fails this until it is one or the other.
func TestWholeRowWritesMarkPostsRows(t *testing.T) {
	takesRow := map[string]bool{}
	storeType := reflect.TypeOf(&store.Store{})
	itemType := reflect.TypeOf(store.Item{})
	for i := range storeType.NumMethod() {
		method := storeType.Method(i)
		for in := 1; in < method.Type.NumIn(); in++ {
			param := method.Type.In(in)
			if param == itemType || (param.Kind() == reflect.Slice && param.Elem() == itemType) {
				takesRow[method.Name] = true
			}
		}
	}
	for name := range wholeRowWritesWithoutPostsMark {
		if !takesRow[name] {
			t.Errorf("wholeRowWritesWithoutPostsMark lists %s, which takes no whole row", name)
		}
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fileSet := token.NewFileSet()
	used := map[string]bool{}
	checked := 0
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fileSet, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			var writes []*ast.SelectorExpr
			marks := false
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				sel, ok := node.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if sel.Sel.Name == "markPostsRow" {
					marks = true
				}
				if owner, ok := sel.X.(*ast.SelectorExpr); ok && owner.Sel.Name == "store" && takesRow[sel.Sel.Name] {
					writes = append(writes, sel)
				}
				return true
			})
			for _, write := range writes {
				method := write.Sel.Name
				used[method] = true
				if _, exempt := wholeRowWritesWithoutPostsMark[method]; exempt {
					continue
				}
				checked++
				if !marks {
					t.Errorf("%s: %s hands the store a whole row through %s without markPostsRow; "+
						"stamp the row after its parent is final, or list %s in wholeRowWritesWithoutPostsMark with the reason",
						fileSet.Position(write.Pos()), fn.Name.Name, method, method)
				}
			}
		}
	}
	for name := range wholeRowWritesWithoutPostsMark {
		if !used[name] {
			t.Errorf("wholeRowWritesWithoutPostsMark lists %s, which the router no longer calls", name)
		}
	}
	if checked == 0 {
		t.Fatal("found no whole-row write to check; the scan is broken")
	}
}
