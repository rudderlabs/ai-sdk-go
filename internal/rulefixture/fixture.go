// Package rulefixture runs the shared tool-rule properties fixture's Go inputs.
package rulefixture

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Case is a shared tool-rule-properties fixture case.
type Case struct {
	ID        string   `json:"id"`
	AppliesTo []string `json:"applies_to"`
	Config    struct {
		CaptureContent *bool `json:"capture_content"`
		EmitSpans      bool  `json:"emit_spans"`
	} `json:"config"`
	Setup struct {
		Scenario  string           `json:"scenario"`
		Arguments any              `json:"arguments"`
		Result    any              `json:"result"`
		Handler   any              `json:"handler"`
		Delivered any              `json:"delivered"`
		Edits     []map[string]any `json:"edits"`
		Returns   map[string]any   `json:"returns"`
	} `json:"setup"`
	Expect struct {
		Properties map[string]any `json:"properties"`
	} `json:"expect"`
}

// known makes a newly added applicable case fail until a driver covers it.
var known = map[string]bool{
	"A1-delete-nested-key":                 true,
	"A2-two-properties-share-a-report":     true,
	"A3-result-is-the-arguments-object":    true,
	"A5-rule-built-object":                 true,
	"A7-refilled-list":                     true,
	"A8-changed-scalar-and-replaced-child": true,
	"B1-marker-deleted-map":                true,
	"B1-marker-deleted-list-item":          true,
	"B2-marker-added-data-replaced":        true,
	"B4-list-item-removed":                 true,
	"M1-deleted-key-through-handler":       true,
	"M1-deleted-key-through-result":        true,
	"M2-middleware-replaced-object":        true,
	"M4-masked-field-through-handler":      true,
	"M4-masked-field-through-result":       true,
	"M5-dropped-list-item":                 true,
	"M6-replaced-list-item":                true,
	"M7-under-dropped-item":                true,
	"M7-under-item-replaced-by-string":     true,
	"M7-under-removed-key":                 true,
	"M8-first-item-removed":                true,
	"M9-bytes-first-list":                  true,
	"M20-middleware-added-key":             true,
	"S1-fits-after-deletions":              true,
}

// Load reads the cases that apply to Go and fails on one no driver knows.
func Load(path string) ([]Case, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var fixture struct {
		Cases []Case `json:"cases"`
	}
	if err = json.Unmarshal(raw, &fixture); err != nil {
		return nil, err
	}
	var cases []Case
	for _, c := range fixture.Cases {
		if !slices.Contains(c.AppliesTo, "go") {
			continue
		}
		if !known[c.ID] {
			return nil, fmt.Errorf("unknown applicable tool-rule properties case %q", c.ID)
		}
		cases = append(cases, c)
	}
	return cases, nil
}

// Captures is the capture_content settings the case runs with: both when it names none.
func (c Case) Captures() []bool {
	if c.Config.CaptureContent != nil {
		return []bool{*c.Config.CaptureContent}
	}
	return []bool{true, false}
}

// Materialize builds the live value of a fixture value, descriptors resolved.
func Materialize(v any) any {
	switch x := v.(type) {
	case map[string]any:
		if encoded, ok := x["$bytes"].(string); ok && len(x) == 1 {
			b, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				panic(err)
			}
			return b
		}
		if s, ok := x["$string"].(map[string]any); ok && len(x) == 1 {
			return strings.Repeat(s["repeat"].(string), int(s["count"].(float64)))
		}
		out := make(map[string]any, len(x))
		for k, e := range x {
			if strings.HasPrefix(k, "$") {
				panic("unknown fixture descriptor " + k)
			}
			out[k] = Materialize(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for n, e := range x {
			out[n] = Materialize(e)
		}
		return out
	}
	return v
}

// ResultOf is the case's direct-report result: none, the arguments object itself, or its own value.
func (c Case) ResultOf(arguments any) any {
	if m, ok := c.Setup.Result.(map[string]any); ok && m["$same"] == "arguments" {
		return arguments
	}
	return Materialize(c.Setup.Result)
}

// Properties is the rule's properties callback: it applies the edits to the live roots
// (arguments, result, handler), then builds what the rule returns.
func (c Case) Properties(roots map[string]any) map[string]any {
	for _, edit := range c.Setup.Edits {
		target := resolve(roots, edit["ref"].(string))
		switch op := edit["op"]; op {
		case "delete":
			delete(target.(map[string]any), edit["key"].(string))
		case "set":
			target.(map[string]any)[edit["key"].(string)] = Materialize(edit["value"])
		case "remove_index":
			// A Go slice cannot shrink in place: the later items move up and the freed slot is
			// cleared, as slices.Delete leaves the array the report holds.
			list, index := target.([]any), int(edit["index"].(float64))
			copy(list[index:], list[index+1:])
			list[len(list)-1] = nil
		case "replace_items":
			copy(target.([]any), Materialize(edit["value"]).([]any))
		default:
			panic(fmt.Sprintf("unknown fixture edit %v", op))
		}
	}
	out := make(map[string]any, len(c.Setup.Returns))
	for name, value := range c.Setup.Returns {
		descriptor, _ := value.(map[string]any)
		if ref, ok := descriptor["$ref"].(string); ok {
			out[name] = resolve(roots, ref)
		} else if ref, ok := descriptor["$copy"].(string); ok {
			copied := maps.Clone(resolve(roots, ref).(map[string]any))
			for _, key := range descriptor["without"].([]any) {
				delete(copied, key.(string))
			}
			out[name] = copied
		} else {
			out[name] = Materialize(value)
		}
	}
	return out
}

// resolve follows a dotted path from a root; a numeric segment is a list index.
func resolve(roots map[string]any, path string) any {
	segments := strings.Split(path, ".")
	value, ok := roots[segments[0]]
	if !ok {
		panic("unknown fixture root in " + path)
	}
	for _, segment := range segments[1:] {
		if list, ok := value.([]any); ok {
			index, err := strconv.Atoi(segment)
			if err != nil {
				panic(err)
			}
			value = list[index]
			continue
		}
		value = value.(map[string]any)[segment]
	}
	return value
}

// Check compares the rule properties of the decoded event with the case's expectation and returns
// what differs. emitted is everything the run sent: none of it may hold the private marker.
func (c Case) Check(properties map[string]any, emitted any) []string {
	var problems []string
	names := map[string]any{}
	maps.Copy(names, c.Setup.Returns)
	maps.Copy(names, c.Expect.Properties)
	for name := range names {
		want, expected := c.Expect.Properties[name]
		got, present := properties[name]
		switch {
		case expected != present:
			problems = append(problems, fmt.Sprintf("%s present = %t, want %t (value %s)", name, present, expected, encode(got)))
		case expected && encode(got) != encode(want):
			problems = append(problems, fmt.Sprintf("%s = %s, want %s", name, encode(got), encode(want)))
		}
	}
	if strings.Contains(encode(emitted), "PRIVATE_CANARY") {
		problems = append(problems, "an emitted event holds PRIVATE_CANARY")
	}
	return problems
}

// JSON is a fixture value's JSON text, as the handler's and the delivered text blocks carry it.
func JSON(v any) string { return encode(v) }

func encode(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "unencodable: " + err.Error()
	}
	return string(b)
}
