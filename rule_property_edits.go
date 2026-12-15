package rudderstackai

import (
	"encoding/json"
	"maps"
	"math"
	"reflect"
	"strings"
	"unsafe"
)

type ruleSnapshot struct {
	nodes map[visit]ruleNode
	lists map[visit]bool
}

type ruleNode struct {
	source reflect.Value
	copy   map[string]any
	keys   map[string]ruleKey
}

type ruleKey struct {
	field  *jsonField
	before any
	plain  bool
}

func (s *ruleSnapshot) take(source any, report captureReport) {
	if len(report.memo) != 0 {
		value := reflect.ValueOf(source)
		reported := report.value
		if id, ok := serializerIdentity(value); ok {
			if seed, present := report.memo[id]; present {
				reported = seed
			}
		}
		s.pair(value, reported, report, 0)
	}
}

func (s *ruleSnapshot) pair(source reflect.Value, reported any, report captureReport, depth int) {
	if !source.IsValid() || depth >= maxWalkDepth {
		return
	}
	if _, custom := customTarget(source); custom {
		return
	}
	if id, stable := serializerIdentity(source); stable {
		if seed, present := report.memo[id]; present {
			if copyIdentity(reported) != copyIdentity(seed) {
				s.pairCopy(source, seed, report, depth)
			}
		}
	}
	s.pairCopy(source, reported, report, depth)
}

func copyIdentity(value any) visit {
	if value == nil {
		return visit{}
	}
	id, _ := serializerIdentity(reflect.ValueOf(value))
	return id
}

func (s *ruleSnapshot) pairCopy(source reflect.Value, reported any, report captureReport, depth int) {
	switch source.Kind() {
	case reflect.Interface, reflect.Pointer:
		if !source.IsNil() {
			s.pair(source.Elem(), reported, report, depth+1)
		}
	case reflect.Map, reflect.Struct:
		object, ok := reported.(map[string]any)
		if !ok || object == nil || source.Kind() == reflect.Map && (source.IsNil() || source.Type().Key().Kind() != reflect.String) {
			return
		}
		id := copyIdentity(object)
		if _, seen := s.nodes[id]; seen {
			return
		}
		if s.nodes == nil {
			s.nodes = map[visit]ruleNode{}
		}
		if source.Kind() == reflect.Map && source.CanAddr() {
			if !source.CanInterface() {
				return
			}
			source = reflect.ValueOf(source.Interface())
		}
		node := ruleNode{source: source, copy: object, keys: make(map[string]ruleKey, len(object))}
		s.nodes[id] = node
		remember := func(name string, field *jsonField, value reflect.Value) {
			if !value.IsValid() {
				return
			}
			before, plain := rulePlain(value)
			node.keys[name] = ruleKey{field: field, before: before, plain: plain}
			s.pair(value, object[name], report, depth+1)
		}
		if source.Kind() == reflect.Struct {
			fields := cachedJSONFields(source.Type())
			for index := range fields {
				field := &fields[index]
				remember(field.name, field, node.read(field.name, field))
			}
			return
		}
		for entries := source.MapRange(); entries.Next(); {
			remember(entries.Key().String(), nil, entries.Value())
		}
	case reflect.Slice, reflect.Array:
		list, ok := reported.([]any)
		if !ok || source.Type().Elem().Kind() == reflect.Uint8 {
			return
		}
		id := copyIdentity(list)
		if len(list) == 0 || s.lists[id] {
			return
		}
		if s.lists == nil {
			s.lists = map[visit]bool{}
		}
		s.lists[id] = true
		var skips []int
		if lay := report.layouts[id.ptr]; lay != nil {
			skips = lay.skips
		}
		if source.Len() != len(list)+len(skips) {
			return
		}
		var skipped int
		for index, child := range list {
			for len(skips) > 0 && skips[0] <= index {
				skipped++
				skips = skips[1:]
			}
			item := source.Index(index + skipped)
			if item.Kind() == reflect.Struct && item.CanAddr() && item.CanInterface() {
				if _, custom := customTarget(item); custom {
					continue
				}
				item = reflect.ValueOf(item.Interface())
			}
			s.pair(item, child, report, depth+1)
		}
	}
}

func (node ruleNode) read(name string, field *jsonField) reflect.Value {
	if field != nil {
		return fieldAt(node.source, field.index)
	}
	return node.source.MapIndex(reflect.ValueOf(name).Convert(node.source.Type().Key()))
}

func rulePlain(value reflect.Value) (any, bool) {
	if value.Kind() == reflect.Interface {
		if value.IsNil() {
			return nil, true
		}
		value = value.Elem()
	}
	if !value.CanInterface() || value.Type().PkgPath() != "" {
		return nil, false
	}
	switch value.Kind() {
	case reflect.String, reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return value.Interface(), true
	case reflect.Float32, reflect.Float64:
		number := value.Float()
		return value.Interface(), !math.IsInf(number, 0) && !math.IsNaN(number)
	}
	return nil, false
}

func (node ruleNode) edits() map[string]any {
	var edited map[string]any
	edit := func() map[string]any {
		if edited == nil {
			edited = maps.Clone(node.copy)
		}
		return edited
	}
	var media, blob bool
	for name, key := range node.keys {
		value := node.read(name, key.field)
		old, present := node.copy[name]
		if !value.IsValid() {
			if present && node.source.Kind() == reflect.Map {
				delete(edit(), name)
			}
			continue
		}
		next, plain := rulePlain(value)
		if !plain || key.plain && next == key.before {
			continue
		}
		if !present {
			marked, inline := markers(name, value)
			media, blob = media || marked, blob || inline
			continue
		}
		if text, ok := old.(string); ok && strings.HasPrefix(text, "data:") && !strings.Contains(text, ",") && dataURIPrefix.MatchString(text+",") {
			continue
		}
		if name == "type" && old == "blob" && key.before == "uri" {
			continue
		}
		if text, ok := next.(string); ok {
			if match := dataURIPrefix.FindStringSubmatch(text); match != nil {
				next = "data:" + match[1]
			} else {
				next = cutCodePoints(text, maxMaskedCodePoints)
			}
		}
		if key.field != nil && key.field.quoted && next != nil {
			encoded, _ := json.Marshal(next)
			next = string(encoded)
		}
		edit()[name] = next
	}
	if media || blob {
		(&walk{legacy: !cfg().emitSpans}).cutPayload(edit(), media, blob)
	}
	if edited != nil {
		stripMap(edited)
	}
	return edited
}

type editedRuleCopies struct {
	edits   map[visit]map[string]any
	changed map[visit]any
	layouts map[unsafe.Pointer]*layout
}

func (s ruleSnapshot) apply(seeds ...captureSeed) []captureSeed {
	var edits map[visit]map[string]any
	for id, node := range s.nodes {
		if edited := node.edits(); edited != nil {
			if edits == nil {
				edits = map[visit]map[string]any{}
			}
			edits[id] = edited
		}
	}
	if len(edits) == 0 || len(seeds) == 0 {
		return seeds
	}
	copies := editedRuleCopies{edits: edits, changed: map[visit]any{}, layouts: map[unsafe.Pointer]*layout{}}
	for _, seed := range seeds {
		maps.Copy(copies.layouts, seed.layouts)
	}
	for index, seed := range seeds {
		memo := maps.Clone(seed.memo)
		for id, value := range memo {
			memo[id] = copies.apply(value)
		}
		seeds[index].memo, seeds[index].layouts = memo, nil
	}
	seeds[0].layouts = copies.layouts
	return seeds
}

func (c *editedRuleCopies) apply(value any) any {
	id := copyIdentity(value)
	if id.ptr == nil {
		return value
	}
	if found, seen := c.changed[id]; seen {
		return found
	}
	out := value
	switch original := value.(type) {
	case map[string]any:
		edited, changed := c.edits[id]
		if !changed {
			edited = original
		}
		for name, child := range edited {
			if next := c.apply(child); copyIdentity(next) != copyIdentity(child) {
				if !changed {
					edited, changed = maps.Clone(original), true
				}
				edited[name] = next
			}
		}
		out = edited
	case []any:
		list := original
		for index, child := range original {
			if next := c.apply(child); copyIdentity(next) != copyIdentity(child) {
				if copyIdentity(list) == id {
					list = append([]any(nil), original...)
				}
				list[index] = next
			}
		}
		out = list
	}
	if next := copyIdentity(out); next != id {
		if lay := c.layouts[id.ptr]; lay != nil {
			c.layouts[next.ptr] = lay
		}
	}
	c.changed[id] = out
	return out
}
