package rudderstackai

import (
	"encoding/json"
	"maps"
	"math"
	"reflect"
	"strconv"
	"unicode/utf8"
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
		pass := deletions{layouts: layouts, seeds: seeds, observed: sources != nil}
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
	handler  any
	keys     map[visit]map[string]bool
	decoded  map[visit]bool
	origins  map[visit]bool
	slices   []ruleSlice
	memo     map[visit]any
	layouts  map[unsafe.Pointer]*layout
	complete bool
	gated    bool
}

// After When, the argument root is still ours, but its children may have been replaced.
func decodedRuleContainers(args, result, whole any, gated bool) map[visit]bool {
	decoded := map[visit]bool{}
	remember := func(_ reflect.Value, _ string, value reflect.Value) ruleWalkStep {
		if id, ok := serializerIdentity(value); ok {
			if decoded[id] {
				return ruleWalkSkip
			}
			decoded[id] = true
		}
		return ruleWalkContinue
	}
	if gated {
		if id, ok := serializerIdentity(reflect.ValueOf(args)); ok {
			decoded[id] = true
		}
		object, _ := seedObject(whole)
		wire := object["structuredContent"]
		if wire == nil {
			wire = object["content"]
		}
		budget := maxWalkNodes
		if !matchesRuleWire(reflect.ValueOf(result), wire, &budget, 0) {
			return decoded
		}
		args = nil
	}
	for _, input := range []any{result, args} {
		budget := maxWalkNodes
		walkRuleData(reflect.ValueOf(input), &budget, true, remember)
	}
	return decoded
}

func newRuleSources(decoded map[visit]bool, handler any, report captureReport, gated bool) *ruleSources {
	sources := &ruleSources{handler: handler, keys: map[visit]map[string]bool{}, decoded: decoded, memo: report.memo,
		layouts: report.layouts, gated: gated, origins: map[visit]bool{}}
	budget := maxWalkNodes
	root := reflect.ValueOf(handler)
	sources.complete = sources.recordOrigins(root, &budget, 0)
	budget = maxWalkNodes
	object, _ := seedObject(report.whole)
	sources.prove(root, report.whole, &budget, 0)
	visitMCPResultFields(root, func(value reflect.Value, name string) { sources.prove(value, object[name], &budget, 0) })
	return sources
}

// A post-gate witness can authorize a main seed, but cannot give that seed a new value.
func (s *ruleSources) prove(value reflect.Value, wire any, budget *int, depth int) bool {
	if !value.IsValid() || depth >= maxWalkDepth || *budget <= 0 {
		return false
	}
	*budget--
	if _, opaque := customTarget(value); opaque {
		return false
	}
	switch value.Kind() {
	case reflect.Interface, reflect.Pointer:
		witness := s.prove(value.Elem(), wire, budget, depth+1)
		return value.Kind() == reflect.Interface && witness
	case reflect.Struct:
		if object, ok := wire.(map[string]any); ok {
			for _, field := range cachedJSONFields(value.Type()) {
				if child, present := object[field.name]; present {
					s.prove(fieldAt(value, field.index), child, budget, depth+1)
				}
			}
		}
	case reflect.Map:
		id, stable := serializerIdentity(value)
		object, ok := wire.(map[string]any)
		seed, seeded := s.memo[id].(map[string]any)
		if !ok || !stable || !seeded || len(object) > *budget || value.Len() > *budget || !matchesRuleWire(reflect.ValueOf(seed), object, budget, depth) {
			return false
		}
		if _, visited := s.keys[id]; visited {
			return s.keys[id] != nil
		}
		s.keys[id] = nil
		*budget -= value.Len()
		present := make(map[string]bool, min(len(object), value.Len()))
		witness := false
		for it := value.MapRange(); it.Next(); {
			if name, named := jsonKeyName(it.Key()); named {
				if child, exists := object[name]; exists {
					present[name] = true
					held := it.Value()
					witness = s.prove(held, child, budget, depth+1) || deliveryWitness(held, child) || witness
				}
			}
		}
		if witness && (!s.gated || len(present) == len(object)) {
			s.keys[id] = present
			return true
		}
	}
	return false
}

type ruleSlice struct {
	id    visit
	first uintptr
	end   uintptr
}

func (s *ruleSources) recordOrigins(value reflect.Value, budget *int, depth int) bool {
	if !value.IsValid() {
		return true
	}
	if *budget <= 0 || depth >= maxWalkDepth {
		return false
	}
	*budget--
	if id, stable := serializerIdentity(value); stable && (value.Kind() != reflect.Slice || value.Cap() != 0) {
		if s.origins[id] {
			return true
		}
		s.origins[id] = true
		if value.Kind() == reflect.Slice && value.Type().Elem().Size() != 0 {
			first := value.Pointer()
			s.slices = append(s.slices, ruleSlice{id, first, first + uintptr(value.Cap())*value.Type().Elem().Size()})
		}
	}
	switch value.Kind() {
	case reflect.Interface, reflect.Pointer:
		return s.recordOrigins(value.Elem(), budget, depth+1)
	case reflect.Map:
		if value.Len() > *budget {
			return false
		}
		for it := value.MapRange(); it.Next(); {
			if !s.recordOrigins(it.Key(), budget, depth+1) || !s.recordOrigins(it.Value(), budget, depth+1) {
				return false
			}
		}
	case reflect.Slice, reflect.Array:
		switch value.Type().Elem().Kind() {
		case reflect.Interface, reflect.Pointer, reflect.Map, reflect.Slice, reflect.Array, reflect.Struct:
			for index := range value.Len() {
				if !s.recordOrigins(value.Index(index), budget, depth+1) {
					return false
				}
			}
		}
	case reflect.Struct:
		for index := range value.NumField() {
			if !s.recordOrigins(value.Field(index), budget, depth+1) {
				return false
			}
		}
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return false
	}
	return true
}

func (s *ruleSources) canResolve(value reflect.Value) bool {
	if _, opaque := customTarget(value); opaque {
		return false
	}
	switch value.Kind() {
	case reflect.Pointer, reflect.Struct, reflect.Array:
		return false
	case reflect.Map, reflect.Slice:
		id, stable := serializerIdentity(value)
		return !stable || !s.origins[id] || value.Kind() == reflect.Slice && value.Len() == 0 && value.Cap() == 0
	default:
		return true
	}
}

func deliveryWitness(live reflect.Value, wire any) bool {
	if live.Kind() == reflect.Interface {
		live = live.Elem()
	}
	if !live.IsValid() || !live.CanInterface() {
		return false
	}
	if _, custom := customTarget(live); custom {
		return false
	}
	value := live.Interface()
	switch wire := wire.(type) {
	case string:
		if live.Kind() != reflect.String || live.Type() == jsonNumberType {
			return false
		}
		text := live.String()
		if !utf8.ValidString(text) {
			text = string([]rune(text))
		}
		return text == wire
	case bool:
		return live.Kind() == reflect.Bool && live.Bool() == wire
	case json.Number:
		if live.CanInt() || live.CanUint() || live.CanFloat() || live.Type() == jsonNumberType {
			encoded, err := json.Marshal(value)
			return err == nil && string(encoded) == string(wire)
		}
		return false
	}
	return plain(value) && value != nil && reflect.DeepEqual(value, wire)
}

func (s *ruleSources) allows(live reflect.Value) bool {
	budget := maxWalkNodes
	return walkRuleData(live, &budget, true, func(_ reflect.Value, _ string, value reflect.Value) ruleWalkStep {
		if _, opaque := customTarget(value); opaque {
			return ruleWalkReject
		}
		switch value.Kind() {
		case reflect.Map, reflect.Slice:
			id, _ := serializerIdentity(value)
			if s.keys[id] != nil {
				return ruleWalkSkip
			}
			if value.Kind() == reflect.Slice && value.Len() == 0 && value.Cap() == 0 {
				return ruleWalkSkip
			}
			if _, seeded := s.memo[id]; seeded || s.origins[id] {
				return ruleWalkReject
			}
			if s.decoded[id] {
				return ruleWalkContinue
			}
			if s.gated || !s.complete {
				return ruleWalkReject
			}
			if value.Kind() == reflect.Slice {
				if !s.safeSubslice(value, &budget) {
					return ruleWalkReject
				}
			} else if value.Type() == reflect.TypeFor[map[string]any]() {
				if object := value.Interface().(map[string]any); hasRulePayload(object, cfg().emitSpans) && ruleMediaObject(object) {
					return ruleWalkReject
				}
			}
		case reflect.Pointer, reflect.Struct, reflect.Array:
			return ruleWalkReject
		}
		return ruleWalkContinue
	})
}

func (s *ruleSources) safeSubslice(value reflect.Value, budget *int) bool {
	first, size := value.Pointer(), value.Type().Elem().Size()
	end := first + uintptr(value.Len())*size
	for _, origin := range s.slices {
		*budget--
		if *budget <= 0 {
			return false
		}
		if size == 0 || value.Type().Elem() != origin.id.typ.Elem() || end <= origin.first || first >= origin.end {
			continue
		}
		if first < origin.first {
			return false
		}
		start := int((first - origin.first) / size)
		wire, ok := s.memo[origin.id].([]any)
		if !ok || len(wire) != origin.id.n || value.Len() > len(wire)-start || value.Len() > *budget {
			return false
		}
		if lay := s.layouts[reflect.ValueOf(wire).UnsafePointer()]; lay != nil && len(lay.skips) != 0 {
			return false
		}
		*budget -= value.Len()
		for index := range value.Len() {
			if !deliveryWitness(value.Index(index), wire[start+index]) {
				return false
			}
		}
	}
	return true
}

func ruleMediaObject(object map[string]any) bool {
	for name, value := range object {
		media, blob := markers(name, reflect.ValueOf(value))
		if media || blob && cfg().emitSpans {
			return true
		}
	}
	return false
}

func (s *ruleSources) retainReachable() {
	if len(s.keys) == 0 {
		return
	}
	seen := make(map[visit]bool, len(s.keys))
	budget := maxWalkNodes
	inspect := func(_ reflect.Value, _ string, value reflect.Value) ruleWalkStep {
		if id, ok := serializerIdentity(value); ok && s.keys[id] != nil {
			seen[id] = true
		}
		return ruleWalkContinue
	}
	rv := reflect.ValueOf(s.handler)
	walkRuleData(rv, &budget, false, inspect)
	visitMCPResultFields(rv, func(value reflect.Value, _ string) { walkRuleData(value, &budget, false, inspect) })
	maps.DeleteFunc(s.keys, func(id visit, _ map[string]bool) bool { return !seen[id] })
}

type ruleWalkStep int

const (
	ruleWalkContinue ruleWalkStep = iota
	ruleWalkSkip
	ruleWalkReject
)

func walkRuleData(root reflect.Value, budget *int, lists bool, inspect func(reflect.Value, string, reflect.Value) ruleWalkStep) bool {
	var next func(reflect.Value, string, reflect.Value, int) bool
	next = func(parent reflect.Value, name string, value reflect.Value, depth int) bool {
		if !value.IsValid() {
			return true
		}
		if depth >= maxWalkDepth || *budget <= 0 {
			return false
		}
		*budget--
		switch inspect(parent, name, value) {
		case ruleWalkSkip:
			return true
		case ruleWalkReject:
			return false
		}
		if _, opaque := customTarget(value); opaque {
			return true
		}
		switch value.Kind() {
		case reflect.Interface, reflect.Pointer:
			return next(reflect.Value{}, "", value.Elem(), depth+1)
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
				if !next(value, name, it.Value(), depth+1) {
					return false
				}
			}
		case reflect.Slice, reflect.Array:
			if lists && value.Type().Elem().Kind() != reflect.Uint8 {
				for index := range value.Len() {
					if !next(reflect.Value{}, "", value.Index(index), depth+1) {
						return false
					}
				}
			}
		case reflect.Struct:
			for _, field := range cachedJSONFields(value.Type()) {
				if !next(value, field.name, fieldAt(value, field.index), depth+1) {
					return false
				}
			}
		}
		return true
	}
	return next(reflect.Value{}, "", root, 0)
}

type deletions struct {
	layouts  map[unsafe.Pointer]*layout
	matched  map[visit]map[string]bool
	seeds    []captureSeed
	observed bool
	scanned  int  // entries visited or copied across the pass
	failed   bool // the budget ran out before every deletion was seen
}

func (d *deletions) scan(entries int) bool {
	if d.failed || entries > maxWalkNodes-d.scanned {
		d.failed = true
		return false
	}
	d.scanned += entries
	return true
}

func (d *deletions) prune(captured any, live reflect.Value, depth int) (any, bool) {
	return d.pruneSeeded(captured, live, depth, false)
}

func (d *deletions) pruneSeeded(captured any, live reflect.Value, depth int, seeded bool) (any, bool) {
	if list, ok := captured.([]any); ok {
		if seeded || d.hasSeed(live) {
			d.checkListMedia(list, live)
		}
		return captured, false
	}
	c, ok := captured.(map[string]any)
	if !ok || c == nil || d.failed {
		return captured, false
	}
	copied := reflect.ValueOf(c).UnsafePointer()
	lay := d.layouts[copied]
	if lay != nil && lay.opaque {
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
			_, found := d.seed(id)
			seeded = seeded || found
		}
		if live.Kind() != reflect.Interface && live.Kind() != reflect.Pointer {
			break
		}
		if live.IsNil() {
			break
		}
		live = live.Elem()
	}
	if depth >= maxWalkDepth {
		d.failed = true
		return captured, false
	}
	if live.Kind() != reflect.Map && live.Kind() != reflect.Struct || live.Kind() == reflect.Map && live.IsNil() {
		return captured, false
	}
	pruned := c
	changed := false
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
				if value, cut := d.pruneSeeded(child, held, depth+1, seeded); cut {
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
				if value, cut := d.pruneSeeded(child, held, depth+1, seeded); cut {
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

func (d *deletions) checkListMedia(list []any, live reflect.Value) {
	if !d.listHasPayload(list) || d.failed {
		return
	}
	budget := maxWalkNodes - d.scanned
	suspect := false
	d.failed = !walkRuleData(live, &budget, true, func(parent reflect.Value, name string, value reflect.Value) ruleWalkStep {
		media, blob := markers(name, value)
		if media || blob && cfg().emitSpans {
			if !d.observed && parent.Kind() == reflect.Map {
				id, _ := serializerIdentity(parent)
				seed, _ := d.seed(id)
				if owner, ok := seed.(map[string]any); ok && !hasRulePayload(owner, cfg().emitSpans) {
					return ruleWalkContinue
				}
			}
			suspect = true
			return ruleWalkReject
		}
		return ruleWalkContinue
	})
	if suspect && d.observed {
		d.failed = !matchesRuleWire(live, list, &budget, 0)
	}
	d.scanned = maxWalkNodes - budget
}

func (d *deletions) seed(id visit) (any, bool) {
	for index := len(d.seeds) - 1; index >= 0; index-- {
		if value, exists := d.seeds[index].memo[id]; exists {
			return value, true
		}
	}
	return nil, false
}

func (d *deletions) hasSeed(value reflect.Value) bool {
	for depth := 0; value.Kind() == reflect.Interface || value.Kind() == reflect.Pointer; depth++ {
		if depth == maxWalkDepth {
			return true
		}
		if id, stable := serializerIdentity(value); stable {
			if _, exists := d.seed(id); exists {
				return true
			}
		}
		value = value.Elem()
	}
	id, _ := serializerIdentity(value)
	_, exists := d.seed(id)
	return exists
}

func matchesRuleWire(live reflect.Value, wire any, budget *int, depth int) bool {
	if *budget <= 0 || depth >= maxWalkDepth {
		return false
	}
	*budget--
	if live.Kind() == reflect.Interface {
		live = live.Elem()
	}
	if !live.IsValid() {
		return wire == nil
	}
	if _, opaque := customTarget(live); opaque {
		return false
	}
	switch wire := wire.(type) {
	case []any:
		if live.Kind() != reflect.Slice && live.Kind() != reflect.Array || live.Len() != len(wire) {
			return false
		}
		for index, child := range wire {
			if !matchesRuleWire(live.Index(index), child, budget, depth+1) {
				return false
			}
		}
		return true
	case map[string]any:
		if live.Kind() != reflect.Map || live.Type().Key().Kind() != reflect.String || live.Len() != len(wire) || len(wire) > *budget {
			return false
		}
		if live.UnsafePointer() == reflect.ValueOf(wire).UnsafePointer() {
			return true
		}
		key := reflect.New(live.Type().Key()).Elem()
		for name, child := range wire {
			key.SetString(name)
			item := live.MapIndex(key)
			if !item.IsValid() || !matchesRuleWire(item, child, budget, depth+1) {
				return false
			}
		}
		return true
	default:
		return deliveryWitness(live, wire)
	}
}

func (d *deletions) listHasPayload(value any) bool {
	if !d.scan(1) {
		return false
	}
	switch children := value.(type) {
	case map[string]any:
		if hasRulePayload(children, cfg().emitSpans) {
			return true
		}
		for _, child := range children {
			if d.failed {
				break
			}
			if d.listHasPayload(child) {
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

func hasRulePayload(object map[string]any, spans bool) bool {
	if spans {
		if _, ok := object["content"]; ok {
			return true
		}
	}
	for name := range payloadKeys {
		if _, ok := object[name]; ok {
			return true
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
