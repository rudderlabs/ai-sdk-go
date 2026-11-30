package rudderstackai

import (
	"reflect"
	"testing"
)

func TestAppValueMapScalarAllocations(t *testing.T) {
	for _, tc := range []struct {
		name string
		app  map[string]any
	}{
		{name: "nil"},
		{name: "empty", app: map[string]any{}},
		{name: "scalars", app: map[string]any{"text": "live", "number": 42, "bool": true, "null": nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roots := contextRoots(tc.app, tc.app, nil)
			for _, fn := range []struct {
				name string
				call func() map[string]any
			}{
				{name: "map", call: func() map[string]any { return appValueMap(tc.app) }},
				{name: "from", call: func() map[string]any { return appValueMapFrom(tc.app, tc.app) }},
				{name: "roots", call: func() map[string]any { return appValueMapRoots(tc.app, roots) }},
			} {
				t.Run(fn.name, func(t *testing.T) {
					var got map[string]any
					allocs := testing.AllocsPerRun(100, func() { got = fn.call() })
					if allocs != 0 {
						t.Fatalf("scalar app values allocated %g times per call", allocs)
					}
					if !reflect.DeepEqual(got, tc.app) {
						t.Fatalf("app values changed: got %v, want %v", got, tc.app)
					}
				})
			}
		})
	}
}

func TestAppValueMapCopiesOnlyCutPaths(t *testing.T) {
	shared := map[string]any{"value": 1}
	strings := []string{"keep"}
	array := []any{shared, shared}
	maps := []map[string]any{shared, shared}
	app := map[string]any{"map": shared, "array": array, "maps": maps, "strings": strings}
	got := appValueMap(app)
	if reflect.ValueOf(got).Pointer() != reflect.ValueOf(app).Pointer() {
		t.Fatal("legal root was copied")
	}
	for key, original := range app {
		if reflect.ValueOf(got[key]).Pointer() != reflect.ValueOf(original).Pointer() {
			t.Errorf("legal %s container was copied", key)
		}
	}

	cycle := map[string]any{"keep": shared}
	cycle["self"] = cycle
	cutArray := []any{shared, cycle, shared}
	cutMaps := []map[string]any{shared, cycle, shared}
	app["cutArray"], app["cutMaps"] = cutArray, cutMaps
	got = appValueMap(app)
	if reflect.ValueOf(got).Pointer() == reflect.ValueOf(app).Pointer() {
		t.Fatal("cut root aliases app map")
	}
	if reflect.ValueOf(got["array"]).Pointer() != reflect.ValueOf(array).Pointer() {
		t.Fatal("uncut sibling was copied")
	}
	for _, key := range []string{"cutArray", "cutMaps"} {
		if reflect.ValueOf(got[key]).Pointer() == reflect.ValueOf(app[key]).Pointer() {
			t.Errorf("cut %s aliases app slice", key)
		}
		var cut map[string]any
		if key == "cutArray" {
			cut = got[key].([]any)[1].(map[string]any)
		} else {
			cut = got[key].([]map[string]any)[1]
		}
		if _, has := cut["self"]; has {
			t.Errorf("%s retained cycle", key)
		}
		if reflect.ValueOf(cut["keep"]).Pointer() != reflect.ValueOf(shared).Pointer() {
			t.Errorf("%s copied legal descendant", key)
		}
	}
	if _, has := cycle["self"]; !has {
		t.Fatal("walk mutated app cycle")
	}
}

func TestAppValueMapSharedSubtreeMemoKeepsDepthAndRoot(t *testing.T) {
	leaf := map[string]any{"value": 1}
	deep := any(leaf)
	for range maxWalkDepth - 2 {
		deep = []any{deep}
	}
	app := map[string]any{"shallow": leaf, "deep": deep}
	got := appValueMap(app)
	if reflect.ValueOf(got["shallow"]).Pointer() != reflect.ValueOf(leaf).Pointer() {
		t.Fatal("shallow shared leaf was copied")
	}
	deep = got["deep"]
	for range maxWalkDepth - 2 {
		deep = deep.([]any)[0]
	}
	if !reflect.DeepEqual(deep, leaf) {
		t.Fatal("leaf at depth limit changed")
	}
	// The same leaf is legal at one depth and cut one level deeper, in either key order.
	app["deep"] = []any{app["deep"]}
	got = appValueMap(app)
	deep = got["deep"]
	for range maxWalkDepth - 2 {
		deep = deep.([]any)[0]
	}
	if len(deep.([]any)) != 0 {
		t.Fatal("memo retained leaf past depth limit")
	}

	root := map[string]any{"value": 1}
	shared := map[string]any{"root": root}
	merged := map[string]any{"legal": shared, "cut": shared}
	got = appValueMapRoots(merged, appRoots{"legal": merged, "cut": root})
	if reflect.ValueOf(got["legal"]).Pointer() != reflect.ValueOf(shared).Pointer() {
		t.Fatal("legal shared subtree changed")
	}
	if _, has := got["cut"].(map[string]any)["root"]; has {
		t.Fatal("memo lost supplying-root cycle")
	}
}
