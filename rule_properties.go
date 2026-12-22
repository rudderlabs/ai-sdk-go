package rudderstackai

import (
	"maps"
	"math"
	"reflect"
	"slices"
	"sort"
)

var (
	ruleMapType  = reflect.TypeFor[map[string]any]()
	ruleListType = reflect.TypeFor[[]any]()
)

type rulePrior struct {
	value                       any
	node                        *handlerNode
	seeded, fromArgs, unchanged bool
	present                     bool
}

type ruleValue struct {
	prior   rulePrior
	sticky  any
	node    *handlerNode
	live    any
	cut     bool
	payload rulePayload
}

type ruleWalk struct {
	handler   *handlerRecord
	seeds     map[visit]any
	args      map[visit]any
	resolved  map[visit]ruleValue
	captured  map[visit]ruleValue
	prior     rulePrior
	opaque    int
	cutSeed   bool
	shadow    bool
	keepArgs  bool
	depthCuts int
	seedDepth bool
}

func captureRuleProperties(properties map[string]any, handler *handlerRecord, seeds ...captureSeed) (map[string]any, map[string]bool) {
	if len(properties) == 0 {
		return map[string]any{}, nil
	}
	rule := &ruleWalk{handler: handler, resolved: map[visit]ruleValue{}}
	if handler != nil {
		rule.captured = map[visit]ruleValue{}
	}
	if handler == nil && len(seeds) != 0 {
		rule.args = seeds[0].memo
		rule.keepArgs = seeds[0].keepContainers
	}
	out, omitted := captureProperties(properties, rule, seeds)
	if handler == nil {
		return out, omitted
	}
	if handler.exceeded {
		clear(out)
		return out, nil
	}
	if len(rule.captured) == 0 {
		return out, omitted
	}
	delivered := ruleDeliveredValue(handler.delivered, handler.structured)
	sizes := wholeSizes{counts: map[visit]int{}}
	remaining := maxWalkNodes - 1
	for _, key := range slices.Sorted(maps.Keys(out)) {
		if remaining <= 0 {
			delete(out, key)
			continue
		}
		merged, keep, changed := rule.merge(out[key], delivered)
		if keep && changed {
			position := (&walk{}).contentWalk()
			position.nodes = maxWalkNodes - remaining
			merged, keep = position.entry(merged)
			remaining = maxWalkNodes - 1 - position.nodes
			keep = keep && position.cuts == 0
		} else if keep {
			remaining -= sizes.count(merged)
		}
		if !keep || remaining < 0 {
			delete(out, key)
			continue
		}
		out[key] = merged
	}
	return out, omitted
}

func ruleContainer(value reflect.Value) bool {
	return value.IsValid() && (value.Type() == ruleMapType || value.Type() == ruleListType)
}

func ruleIdentity(value reflect.Value) (visit, bool) {
	if value.Kind() == reflect.Slice && value.Cap() == 0 {
		return visit{}, false
	}
	return serializerIdentity(value)
}

func (rule *ruleWalk) splitSeeds(memo map[visit]any) {
	rule.seeds = map[visit]any{}
	for key, value := range memo {
		if key.typ != ruleMapType && key.typ != ruleListType {
			continue
		}
		if rule.handler == nil {
			if _, arg := rule.args[key]; arg && rule.keepArgs {
				continue
			}
			if _, omit := value.(omitRuleSeed); omit {
				continue
			}
		} else if rule.handler.nodes[ruleID(key)] == nil {
			continue
		}
		rule.seeds[key] = value
		delete(memo, key)
	}
}

func (w *walk) ruleTyped(value reflect.Value) (any, bool) {
	rule := w.rule
	if !value.IsValid() || value.Kind() == reflect.Interface {
		return w.captureTyped(value)
	}
	container := ruleContainer(value)
	if !w.resolve {
		if !container {
			return w.captureTyped(value)
		}
		key, _ := ruleIdentity(value)
		info, marked := rule.resolved[key]
		if !marked && rule.handler == nil {
			return w.captureTyped(value)
		}
		return w.copyRuleValue(value, info)
	}
	key, stable := ruleIdentity(value)
	if !container || rule.opaque != 0 {
		if container {
			if old, ok := rule.seeds[key]; ok {
				if seed, omit := old.(omitRuleSeed); omit {
					w.propertySeedHits++
					old = seed.value
				}
				return old, true
			}
		}
		if rule.prior.unchanged && !ruleScalar(value) {
			w.omitted, w.rejected, w.written = !rule.prior.present, false, nil
			return rule.prior.value, rule.prior.present
		}
		if rule.prior.seeded && rule.handler == nil && ruleNativeBytes(value) {
			w.omitted, w.rejected, w.written = true, false, nil
			return nil, false
		}
		if stable && rule.prior.fromArgs {
			if old, reused := rule.args[key]; reused {
				w.omitted, w.rejected, w.written = false, false, nil
				if seed, omit := old.(omitRuleSeed); omit {
					w.propertySeedHits++
					old = seed.value
				}
				return old, true
			}
		}
		rule.opaque++
		defer func() { rule.opaque-- }()
		return w.captureTyped(value)
	}
	prior := rule.prior
	defer func() { rule.prior = prior }()
	info := ruleValue{}
	if rule.handler != nil && stable {
		if info.node = rule.handler.nodes[ruleID(key)]; info.node != nil {
			info.live = value.Interface()
		}
	}
	if old, seeded := rule.seeds[key]; stable && seeded {
		if seed, omit := old.(omitRuleSeed); omit {
			old = seed.value
		}
		_, fromArgs := rule.args[key]
		info.prior = rulePrior{value: old, node: info.node, seeded: true, present: true, fromArgs: fromArgs}
		info.sticky = old
		if atStart, present := rule.args[key]; present {
			info.sticky = atStart
		}
		if old, ok := info.sticky.(map[string]any); ok {
			info.payload = markerPayload(old)
			if lay := w.layouts[reflect.ValueOf(old).UnsafePointer()]; lay != nil && lay.strippedURI {
				info.payload |= ruleURI
			}
		}
		rule.prior = info.prior
	} else {
		rule.prior = rulePrior{seeded: prior.seeded, fromArgs: prior.fromArgs}
	}
	if info.node != nil && info.prior.seeded && !rule.seedDepth {
		// A delivered seed enters the content walk without the resolve holder's depth.
		depth := w.depth
		w.depth = max(0, depth-holderDepth)
		rule.seedDepth = true
		defer func() { w.depth, rule.seedDepth = depth, false }()
	}
	cuts := w.cuts + rule.depthCuts
	out, keep := w.captureTyped(value)
	info.cut = cuts != w.cuts+rule.depthCuts
	if info.node != nil || info.cut && rule.handler != nil {
		out = identifiableRuleOutput(out)
	}
	if copied, ok := ruleIdentity(reflect.ValueOf(out)); keep && ok {
		info.cut = info.cut || rule.resolved[copied].cut
		if info.node != nil || info.prior.seeded || info.cut {
			rule.resolved[copied] = info
		}
	}
	return out, keep
}

func ruleScalar(value reflect.Value) bool {
	if value.Type().PkgPath() != "" {
		return false
	}
	switch value.Kind() {
	case reflect.Bool, reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr, reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

func ruleNativeBytes(value reflect.Value) bool {
	for range maxWalkDepth {
		switch value.Kind() {
		case reflect.Pointer, reflect.Interface:
			if value.IsNil() {
				return false
			}
		case reflect.Array, reflect.Slice:
			_, custom := customTarget(value)
			return !custom && binaryItem(value)
		default:
			return false
		}
		if _, custom := customTarget(value); custom {
			return false
		}
		value = value.Elem()
	}
	return false
}

func (w *walk) ruleChild(value reflect.Value, key string, index int) (any, bool) {
	if w.rule == nil || !w.resolve || !w.rule.prior.seeded {
		return w.typed(value)
	}
	prior := w.rule.prior
	defer func() { w.rule.prior = prior }()
	w.rule.prior = rulePrior{seeded: true, fromArgs: prior.fromArgs}
	if prior.node == nil {
		return w.typed(value)
	}
	if index < 0 {
		old, existed := prior.node.object[key]
		w.rule.prior.unchanged = existed && old.matches(value.Interface())
	} else if index < len(prior.node.items) {
		w.rule.prior.unchanged = prior.node.items[index].matches(value.Interface())
	}
	switch old := prior.value.(type) {
	case map[string]any:
		if index < 0 {
			w.rule.prior.value, w.rule.prior.present = old[key]
		}
	case []any:
		if index < 0 {
			break
		}
		lay := w.layouts[reflect.ValueOf(old).UnsafePointer()]
		if lay != nil {
			skipped := sort.Search(len(lay.skips), func(n int) bool { return lay.skips[n]+n >= index })
			if skipped < len(lay.skips) && lay.skips[skipped]+skipped == index {
				break
			}
			index -= skipped
		}
		if index < len(old) {
			w.rule.prior.value = old[index]
			w.rule.prior.present = true
		}
	}
	return w.typed(value)
}

func (w *walk) copyRuleValue(value reflect.Value, info ruleValue) (any, bool) {
	start, cuts := w.nodes, w.cuts+w.rule.depthCuts
	shadow := info.prior.seeded && !w.rule.shadow
	if shadow {
		w.rule.shadow = true
	}
	out, keep := w.captureTyped(value)
	info.cut = info.cut || cuts != w.cuts+w.rule.depthCuts
	if info.node != nil || info.cut && w.rule.handler != nil {
		out = identifiableRuleOutput(out)
	}
	if shadow {
		w.rule.shadow = false
		// A deletion must not let a later value through a budget main already spent.
		previous := &walk{path: map[visit]bool{}, legacy: w.legacy, preserve: true, budget: true, nodes: start,
			depth: w.depth, layouts: w.layouts, countsLeftOut: true}
		previous.strip(info.prior.value)
		w.nodes = max(w.nodes, previous.nodes)
		w.rule.cutSeed = w.rule.cutSeed || previous.cuts != 0 && (w.rule.handler != nil || info.cut)
		if object, _ := info.sticky.(map[string]any); previous.cuts != 0 && object["type"] == "Buffer" {
			info.payload |= ruleMedia
		}
	}
	if info.prior.seeded && w.rule.handler == nil {
		if object, ok := out.(map[string]any); ok {
			old, _ := info.sticky.(map[string]any)
			if info.sticky == nil || w.isBytes(old) {
				return nil, false
			}
			info.payload.strip(w, object)
		}
	}
	if key, ok := ruleIdentity(reflect.ValueOf(out)); keep && ok && w.rule.handler != nil && (info.node != nil || info.cut) {
		w.rule.captured[key] = info
	}
	return out, keep
}

func identifiableRuleOutput(value any) any {
	if list, ok := value.([]any); ok && cap(list) == 0 {
		return make([]any, 0, 1)
	}
	return value
}

type handlerRecord struct {
	nodes      map[ruleObjectID]*handlerNode
	delivered  any
	remaining  int
	exceeded   bool
	structured bool
}

type handlerNode struct {
	parent    *handlerNode
	key       string
	index     int
	underList bool
	shared    bool
	object    map[string]ruleEntry
	items     []ruleEntry
	payload   rulePayload
}

type ruleObjectID struct {
	address uintptr
	typ     reflect.Type
	length  int
}

func ruleID(key visit) ruleObjectID {
	return ruleObjectID{uintptr(key.ptr), key.typ, key.n}
}

func boxedRuleID(value reflect.Value) (visit, bool) {
	if value.Kind() != reflect.Interface || value.IsNil() {
		return visit{}, false
	}
	elem := value.Elem()
	target, custom := customTarget(elem)
	if !custom {
		return visit{}, false
	}
	if _, stable := serializerMemoIdentity(elem, target); stable {
		return visit{}, false
	}
	address := ruleBoxAddress(value)
	return visit{typ: elem.Type(), n: int(address)}, address != 0
}

func ruleBoxAddress(value reflect.Value) uintptr {
	//nolint:staticcheck // Use the interface word only as a non-pinning token, never as a pointer.
	return value.InterfaceData()[1]
}

func (w *walk) captureRuleBox(value reflect.Value, id visit) (any, bool) {
	old, seen := w.memo[id]
	if w.rule != nil && w.rule.prior.fromArgs {
		if original, ok := w.rule.args[id]; ok {
			old, seen = original, true
		}
	}
	if w.rule != nil && seen {
		if _, omitted := old.(omitRuleSeed); omitted {
			w.omitted = true
			return nil, false
		}
		return old, true
	}
	out, keep := w.typed(value.Elem())
	if keep && !seen {
		w.memo[id] = out
	}
	return out, keep
}

type ruleEntry struct {
	identity ruleObjectID
	scalar   any
}

func (entry ruleEntry) matches(value any) bool {
	id := entry.identity
	if id.address == 0 && (id.typ == ruleMapType || id.typ == ruleListType) {
		return false
	}
	return entry == recordRuleEntry(value)
}

func recordRuleEntry(value any) ruleEntry {
	rv := reflect.ValueOf(value)
	if !rv.IsValid() {
		return ruleEntry{}
	}
	if ruleScalar(rv) {
		if rv.Kind() == reflect.Float64 || rv.Kind() == reflect.Float32 {
			value = math.Float64bits(rv.Float())
		}
		return ruleEntry{identity: ruleObjectID{typ: rv.Type()}, scalar: value}
	}
	if key, stable := ruleIdentity(rv); stable {
		return ruleEntry{identity: ruleID(key)}
	}
	if ruleContainer(rv) {
		return ruleEntry{identity: ruleObjectID{typ: rv.Type()}}
	}
	return ruleEntry{identity: ruleObjectID{typ: rv.Type(), address: ruleBoxAddress(reflect.ValueOf(&value).Elem())}}
}

type rulePayload uint8

const (
	ruleMedia rulePayload = 1 << iota
	ruleBlob
	ruleURI
	ruleBuffer
)

func markerPayload(object map[string]any) (payload rulePayload) {
	if mediaMap(object) {
		payload |= ruleMedia
	}
	kind, _ := object["type"].(string)
	switch kind {
	case "blob", "image-data", "file-data":
		payload |= ruleBlob
	case "uri":
		if isDataURI(object["uri"]) {
			payload |= ruleBlob | ruleURI | ruleMedia
		}
	}
	return payload
}

func (payload rulePayload) strip(w *walk, object map[string]any) {
	w.cutPayload(object, payload&ruleMedia != 0, payload&ruleBlob != 0)
	if !w.legacy && payload&ruleURI != 0 {
		delete(object, "uri")
	}
}

func recordRuleHandler(original, delivered any) *handlerRecord {
	record := &handlerRecord{nodes: map[ruleObjectID]*handlerNode{}, delivered: delivered, remaining: maxWalkNodes}
	if envelope := mcpResultEnvelope(original); envelope.IsValid() {
		original = envelope.FieldByName("StructuredContent").Interface()
		if original == nil {
			original = envelope.FieldByName("Content").Interface()
		}
	} else if envelope, ok := original.(map[string]any); ok {
		if value := envelope["structuredContent"]; value != nil {
			original = value
		} else if value := envelope["content"]; value != nil {
			original = value
		}
	}
	record.add(original, nil, "", -1, 0)
	return record
}

func (record *handlerRecord) add(value any, parent *handlerNode, name string, index, depth int) {
	rv := reflect.ValueOf(value)
	if record.exceeded || !ruleContainer(rv) {
		return
	}
	key, stable := ruleIdentity(rv)
	if !stable {
		return
	}
	id := ruleID(key)
	if previous := record.nodes[id]; previous != nil {
		previous.shared = true
		return
	}
	record.remaining -= rv.Len()
	if record.remaining < 1 || depth >= maxWalkDepth {
		record.exceeded = true
		return
	}
	node := &handlerNode{parent: parent, key: name, index: index, underList: index >= 0 || parent != nil && parent.underList}
	record.nodes[id] = node
	switch value := value.(type) {
	case map[string]any:
		node.payload = markerPayload(value)
		if data, ok := value["data"].([]any); ok && value["type"] == "Buffer" {
			record.remaining -= len(data)
			if record.remaining < 1 {
				record.exceeded = true
				return
			}
			if isBytes(value) {
				node.payload |= ruleBuffer
			}
		}
		node.object = make(map[string]ruleEntry, len(value))
		for name, child := range value {
			node.object[name] = recordRuleEntry(child)
			record.add(child, node, name, -1, depth+2)
		}
	case []any:
		node.items = make([]ruleEntry, len(value))
		for index, child := range value {
			node.items[index] = recordRuleEntry(child)
			record.add(child, node, "", index, depth+2)
		}
	}
}

func ruleDeliveredValue(value any, structured bool) any {
	result, _ := value.(map[string]any)
	if structured {
		return result["structuredContent"]
	}
	return captureContent(toolResultValue(result))
}

func (node *handlerNode) delivered(root any) any {
	if node.shared {
		return nil
	}
	if node.parent == nil {
		return root
	}
	parent := node.parent.delivered(root)
	if node.index >= 0 {
		list, _ := parent.([]any)
		if node.index < len(list) {
			return list[node.index]
		}
		return nil
	}
	object, _ := parent.(map[string]any)
	return object[node.key]
}

func (record *handlerRecord) unchanged(value any) bool {
	key, _ := ruleIdentity(reflect.ValueOf(value))
	node := record.nodes[ruleID(key)]
	if node == nil {
		return true
	}
	if node.shared {
		return false
	}
	switch value := value.(type) {
	case map[string]any:
		if len(node.object) != len(value) {
			return false
		}
		for key, old := range node.object {
			if now, ok := value[key]; !ok || old != recordRuleEntry(now) || !record.unchanged(now) {
				return false
			}
		}
	case []any:
		if len(node.items) != len(value) {
			return false
		}
		for index, old := range node.items {
			if now := value[index]; old != recordRuleEntry(now) || !record.unchanged(now) {
				return false
			}
		}
	}
	return true
}

func (rule *ruleWalk) merge(value, delivered any) (any, bool, bool) {
	key, _ := ruleIdentity(reflect.ValueOf(value))
	info := rule.captured[key]
	node := info.node
	if node != nil && node.underList {
		return nil, false, false
	}
	switch live := value.(type) {
	case map[string]any:
		if node != nil {
			out, keep := rule.mergeObject(live, delivered, info)
			return out, keep, true
		}
		var out map[string]any
		for key, child := range live {
			merged, keep, changed := rule.merge(child, delivered)
			if !keep {
				return nil, false, false
			}
			if changed {
				if out == nil {
					out = maps.Clone(live)
				}
				out[key] = merged
			}
		}
		if out != nil {
			return out, true, true
		}
	case []any:
		if node != nil {
			list, ok := node.delivered(delivered).([]any)
			if !ok || !rule.handler.unchanged(info.live) {
				return nil, false, false
			}
			if info.cut {
				return deliveredWithinCut(live, list), true, true
			}
			return list, true, true
		}
		var out []any
		for index, child := range live {
			merged, keep, changed := rule.merge(child, delivered)
			if !keep {
				return nil, false, false
			}
			if changed {
				if out == nil {
					out = slices.Clone(live)
				}
				out[index] = merged
			}
		}
		if out != nil {
			return out, true, true
		}
	}
	return value, true, false
}

func deliveredWithinCut(live, delivered any) any {
	switch live := live.(type) {
	case map[string]any:
		visible, ok := delivered.(map[string]any)
		if !ok {
			return nil
		}
		out := make(map[string]any, min(len(live), len(visible)))
		for key, child := range live {
			if value, present := visible[key]; present {
				out[key] = deliveredWithinCut(child, value)
			}
		}
		return out
	case []any:
		visible, ok := delivered.([]any)
		if !ok {
			return nil
		}
		out := make([]any, min(len(live), len(visible)))
		for index := range out {
			out[index] = deliveredWithinCut(live[index], visible[index])
		}
		return out
	case nil:
		return nil
	default:
		switch delivered.(type) {
		case map[string]any, []any:
			return nil
		}
		return delivered
	}
}

func (rule *ruleWalk) mergeObject(live map[string]any, delivered any, info ruleValue) (any, bool) {
	node := info.node
	visible, ok := node.delivered(delivered).(map[string]any)
	legacy := !cfg().emitSpans
	if !ok || !legacy && node.payload&ruleBuffer != 0 {
		return nil, false
	}
	out := make(map[string]any, len(live))
	matched := false
	current := info.live.(map[string]any)
	for key, value := range visible {
		_, existed := node.object[key]
		matched = matched || existed
		if _, present := current[key]; !existed && !present && !info.cut {
			out[key] = value
		}
	}
	if !matched {
		return nil, false
	}
	for key, child := range live {
		if old, existed := node.object[key]; existed && old.matches(current[key]) {
			visibleChild, present := visible[key]
			if !present {
				continue
			}
			childKey, _ := ruleIdentity(reflect.ValueOf(child))
			childInfo := rule.captured[childKey]
			if childInfo.node == nil {
				if childInfo.cut {
					child = deliveredWithinCut(child, visibleChild)
				} else if text, ok := old.scalar.(string); !ok || child == text {
					child = visibleChild
				}
				out[key] = child
				continue
			}
		}
		merged, keep, _ := rule.merge(child, delivered)
		if !keep {
			return nil, false
		}
		out[key] = merged
	}
	if !legacy {
		if isBytes(out) {
			return nil, false
		}
		out = inlineFree(out)
	}
	(node.payload | info.payload | markerPayload(live) | markerPayload(visible)).strip(&walk{legacy: legacy}, out)
	return stripMap(out), true
}
