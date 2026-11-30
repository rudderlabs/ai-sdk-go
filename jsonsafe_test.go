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
