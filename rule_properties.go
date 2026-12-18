package rudderstackai

import (
	"maps"
	"math"
	"reflect"
	"strconv"
	"unsafe"
)

func captureRuleProperties(live map[string]any, sources *ruleSources, seeds ...captureSeed) (map[string]any, map[string]bool) {
	out, omitted, layouts := captureProperties(live, sources, true, seeds)
	if sources != nil {
		sources.retainReachable()
	}
	for name, value := range out {
		if omitted[name] {
			continue // Main's omission still counts toward event fit.
		}
		pass := deletions{done: map[prunedPair]any{}, layouts: layouts}
		if sources != nil {
			pass.matched = sources.keys
		}
		rv := reflect.ValueOf(live[name])
		pruned, _ := pass.prune(value, rv, 0)
		if pass.failed || sources != nil && !sources.allows(rv) {
			if omitted == nil {
				omitted = map[string]bool{}
			}
			omitted[name] = true
			delete(out, name)
		} else {
			out[name] = pruned
		}
	}
	return out, omitted
}

type ruleSources struct {
	handler any
	keys    map[visit]map[string]bool
	decoded map[visit]bool
	budget  int
	gated   bool
}

func newRuleSources(args, result, handler any, report captureReport, gated bool) *ruleSources {
	sources := &ruleSources{handler: handler, keys: map[visit]map[string]bool{}, decoded: map[visit]bool{}, budget: maxWalkNodes, gated: gated}
	// A gate could have inserted a handler reference into either decoded graph.
	if !gated {
		budget := maxWalkNodes
		remember := func(_ string, value reflect.Value) bool {
			if id, ok := serializerIdentity(value); ok {
				sources.decoded[id] = true
			}
			return true
		}
		walkRuleData(reflect.ValueOf(args), &budget, true, remember)
		walkRuleData(reflect.ValueOf(result), &budget, true, remember)
	}
	seedMCPResult(&walk{memo: report.memo, layouts: report.layouts, ruleSources: sources}, handler, report.whole)
	return sources
}

func deliveryWitness(live reflect.Value, wire any) bool {
	if live.Kind() == reflect.Interface {
		live = live.Elem()
	}
	if !live.IsValid() || !live.CanInterface() {
		return false
	}
	value := live.Interface()
	return plain(value) && value != nil && reflect.DeepEqual(value, wire)
}

func (s *ruleSources) allows(live reflect.Value) bool {
	budget := maxWalkNodes
	return walkRuleData(live, &budget, true, func(_ string, value reflect.Value) bool {
		if _, opaque := customTarget(value); opaque {
			return false
		}
		switch value.Kind() {
		case reflect.Map, reflect.Slice:
			id, _ := serializerIdentity(value)
			return s.decoded[id] || s.keys[id] != nil || value.Kind() == reflect.Slice && value.Cap() == 0
		case reflect.Pointer, reflect.Struct, reflect.Array:
			return false
		}
		return true
	})
}

func (s *ruleSources) retainReachable() {
	if len(s.keys) == 0 {
		return
	}
	seen := make(map[visit]bool, len(s.keys))
	budget := maxWalkNodes
	inspect := func(_ string, value reflect.Value) bool {
		if id, ok := serializerIdentity(value); ok && s.keys[id] != nil {
			seen[id] = true
		}
		return true
	}
	rv := reflect.ValueOf(s.handler)
	walkRuleData(rv, &budget, false, inspect)
	visitMCPResultFields(rv, func(value reflect.Value, _ string) { walkRuleData(value, &budget, false, inspect) })
	maps.DeleteFunc(s.keys, func(id visit, _ map[string]bool) bool { return !seen[id] })
}

func walkRuleData(root reflect.Value, budget *int, lists bool, inspect func(string, reflect.Value) bool) bool {
	var next func(string, reflect.Value, int) bool
	next = func(name string, value reflect.Value, depth int) bool {
		if !value.IsValid() {
			return true
		}
		if depth >= maxWalkDepth || *budget <= 0 {
			return false
		}
		*budget--
		if !inspect(name, value) {
			return false
		}
		if _, opaque := customTarget(value); opaque {
			return true
		}
		switch value.Kind() {
		case reflect.Interface, reflect.Pointer:
			return next("", value.Elem(), depth+1)
		case reflect.Map:
			if value.Len() > *budget {
				return false
			}
			for it := value.MapRange(); it.Next(); {
				key := it.Key()
				name, plainKey := jsonKeyName(key)
				if !plainKey && lists {
					name, plainKey = mapKey(key)
				}
				if !plainKey {
					*budget--
					continue
				}
				if !next(name, it.Value(), depth+1) {
					return false
				}
			}
		case reflect.Slice, reflect.Array:
			if lists && value.Type().Elem().Kind() != reflect.Uint8 {
				for index := range value.Len() {
					if !next("", value.Index(index), depth+1) {
						return false
					}
				}
			}
		case reflect.Struct:
			for _, field := range cachedJSONFields(value.Type()) {
				if !next(field.name, fieldAt(value, field.index), depth+1) {
					return false
				}
			}
		}
		return true
	}
	return next("", root, 0)
}

type deletions struct {
	layouts map[unsafe.Pointer]*layout
	matched map[visit]map[string]bool
	done    map[prunedPair]any
	scanned int  // entries visited or copied across the pass
	failed  bool // the budget ran out before every deletion was seen
}

type prunedPair struct {
	copied unsafe.Pointer
	live   visit
}

func (d *deletions) scan(entries int) bool {
	if d.failed || entries > maxWalkNodes-d.scanned {
		d.failed = true
		return false
	}
	d.scanned += entries
	return true
}

func (d *deletions) prune(captured any, live reflect.Value, depth int) (out any, changed bool) {
	if list, ok := captured.([]any); ok && d.listHasPayload(list) {
		budget := maxWalkNodes - d.scanned
		d.failed = !walkRuleData(live, &budget, true, func(name string, value reflect.Value) bool {
			media, _ := markers(name, value)
			return !media
		})
		d.scanned = maxWalkNodes - budget
	}
	c, ok := captured.(map[string]any)
	if !ok || c == nil || d.failed {
		return captured, false
	}
	copied := reflect.ValueOf(c).UnsafePointer()
	if lay := d.layouts[copied]; lay != nil && lay.opaque {
		return captured, false
	}
	// App serializer output is not the value's own keys: it is kept as captured.
	var key visit
	for ; depth < maxWalkDepth; depth++ {
		if !live.IsValid() {
			break
		}
		if _, custom := customTarget(live); custom {
			return captured, false
		}
		if id, stable := serializerIdentity(live); stable {
			key = id
		}
		if live.Kind() != reflect.Interface && live.Kind() != reflect.Pointer {
			break
		}
		if live.IsNil() {
			break
		}
		live = live.Elem()
	}
	if depth >= maxWalkDepth || live.Kind() != reflect.Map && live.Kind() != reflect.Struct {
		d.failed = true
		return captured, false
	}
	pair := prunedPair{copied, key}
	if key.ptr != nil {
		if pruned, seen := d.done[pair]; seen {
			if pruned == nil {
				return captured, false
			}
			return pruned, true
		}
		defer func() {
			d.done[pair] = nil
			if changed {
				d.done[pair] = out
			}
		}()
	}
	pruned := c
	set := func(name string, value any) {
		if !changed {
			if !d.scan(len(c)) {
				return
			}
			pruned, changed = maps.Clone(c), true
		}
		if value == nil {
			delete(pruned, name)
		} else {
			pruned[name] = value
		}
	}
	switch live.Kind() {
	case reflect.Map:
		keys := reflect.New(live.Type().Key()).Elem()
		if keys.Kind() != reflect.String && keys.Type().Implements(textType) {
			return captured, false // app code names its keys
		}
		if !d.scan(len(c)) {
			return captured, false
		}
		holds := func(name string) reflect.Value { return mapIndexByName(live, keys, name) }
		if keys.Kind() == reflect.Interface {
			if !d.scan(live.Len()) {
				return captured, false
			}
			index := make(map[string]reflect.Value)
			for it := live.MapRange(); it.Next(); {
				if name, named := mapKey(it.Key()); named {
					if _, present := c[name]; present || name == "uri" || name == "type" || mediaKeys[name] {
						if index[name].IsValid() {
							d.failed = true
							return captured, false
						}
						index[name] = it.Value()
					}
				}
			}
			holds = func(name string) reflect.Value { return index[name] }
		}
		matched, paired := d.matched[key]
		media, blob := markers("type", holds("type"))
		for marker := range mediaKeys {
			media = media || holds(marker).IsValid()
		}
		for name, child := range c {
			if d.failed {
				return captured, false
			}
			if held := holds(name); held.IsValid() {
				if (media && payloadKeys[name] || blob && name == "content" && cfg().emitSpans) && !provedReplacement(held, child) {
					set(name, nil)
					continue
				}
				if value, cut := d.prune(child, held, depth+1); cut {
					set(name, value)
				}
				continue
			}
			inlined := name == "mime_type" && c["type"] == "blob" && holds("uri").IsValid()
			if !inlined && (!paired || matched[name]) && (name != "NaN" || !keys.CanFloat()) {
				set(name, nil)
			}
		}
	case reflect.Struct:
		fields := cachedJSONFields(live.Type())
		if !d.scan(len(fields)) {
			return captured, false
		}
		media, blob := structMarkers(live)
		for _, f := range fields {
			if d.failed {
				return captured, false
			}
			if child, present := c[f.name]; present {
				held := fieldAt(live, f.index)
				if (media && payloadKeys[f.name] || blob && f.name == "content" && cfg().emitSpans) && !provedReplacement(held, child) {
					set(f.name, nil)
					continue
				}
				if value, cut := d.prune(child, held, depth+1); cut {
					set(f.name, value)
				}
			}
		}
	}
	if d.failed {
		return captured, false
	}
	return pruned, changed
}

func provedReplacement(live reflect.Value, captured any) bool {
	if live.Kind() == reflect.Interface {
		live = live.Elem()
	}
	return live.IsValid() && live.CanInterface() && plain(live.Interface()) && plain(captured) && !reflect.DeepEqual(live.Interface(), captured)
}

func (d *deletions) listHasPayload(value any) bool {
	if !d.scan(1) {
		return false
	}
	switch children := value.(type) {
	case map[string]any:
		for name, child := range children {
			if d.failed {
				break
			}
			if payloadKeys[name] || name == "content" && cfg().emitSpans || d.listHasPayload(child) {
				return true
			}
		}
	case []any:
		for _, child := range children {
			if d.failed {
				break
			}
			if d.listHasPayload(child) {
				return true
			}
		}
	}
	return false
}

func mapIndexByName(live, key reflect.Value, name string) reflect.Value {
	switch {
	case key.Kind() == reflect.String:
		key.SetString(name)
	case key.CanInt():
		value, err := strconv.ParseInt(name, 10, key.Type().Bits())
		if err != nil || strconv.FormatInt(value, 10) != name {
			return reflect.Value{}
		}
		key.SetInt(value)
	case key.CanUint():
		value, err := strconv.ParseUint(name, 10, key.Type().Bits())
		if err != nil || strconv.FormatUint(value, 10) != name {
			return reflect.Value{}
		}
		key.SetUint(value)
	case key.Kind() == reflect.Bool:
		if name != "true" && name != "false" {
			return reflect.Value{}
		}
		key.SetBool(name == "true")
	case key.CanFloat():
		value, err := strconv.ParseFloat(name, key.Type().Bits())
		if err != nil || primitiveFloatKey(value) != name || math.IsNaN(value) {
			return reflect.Value{}
		}
		key.SetFloat(value)
	default:
		return reflect.Value{}
	}
	return live.MapIndex(key)
}
