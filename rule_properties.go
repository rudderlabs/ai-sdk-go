package rudderstackai

import (
	"maps"
	"reflect"
	"slices"
)

var (
	ruleMapType  = reflect.TypeFor[map[string]any]()
	ruleListType = reflect.TypeFor[[]any]()
)

type rulePrior struct {
	value            any
	node             *handlerNode
	seeded, fromArgs bool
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
	if handler != nil && handler.exceeded {
		clear(out)
		return out, nil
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
		if key.typ.Implements(marshalerType) || key.typ.Implements(textType) {
			if rule.handler != nil && rule.handler.nodes[ruleID(key)] != nil {
				rule.seeds[key] = value
			}
			delete(memo, key)
			continue
		}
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
		if value.Type() == reflect.TypeFor[opaqueRuleValue]() {
			return w.intersectOpaque(value.Interface().(opaqueRuleValue))
		}
		if !container {
			return w.captureTyped(value)
		}
		key, _ := ruleIdentity(value)
		info, marked := rule.resolved[key]
		if !marked {
			return w.captureTyped(value)
		}
		return w.copyRuleValue(value, info)
	}
	key, stable := ruleIdentity(value)
	var node *handlerNode
	if stable && rule.handler != nil {
		node = rule.handler.nodes[ruleID(key)]
	}
	if !container || rule.opaque != 0 && node == nil {
		if container {
			if old, ok := rule.seeds[key]; ok && rule.handler == nil {
				if seed, omit := old.(omitRuleSeed); omit {
					w.propertySeedHits++
					old = seed.value
				}
				return old, true
			}
		}
		if rule.prior.seeded && rule.handler == nil && ruleNativeBytes(value) {
			w.omitted, w.rejected, w.written = true, false, nil
			return nil, false
		}
		if _, custom := customTarget(value); stable && rule.prior.fromArgs && !custom {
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
		out, keep := w.captureTyped(value)
		if keep && node != nil && rule.prior.node == nil {
			seed, seeded := rule.seeds[key]
			out = opaqueRuleValue{out, node, seed, seeded}
		}
		return out, keep
	}
	prior := rule.prior
	defer func() { rule.prior = prior }()
	info := ruleValue{node: node}
	if node != nil {
		info.live = value.Interface()
	}
	if old, seeded := rule.seeds[key]; stable && seeded {
		if seed, omit := old.(omitRuleSeed); omit {
			old = seed.value
		}
		_, fromArgs := rule.args[key]
		info.prior = rulePrior{value: old, seeded: true, fromArgs: fromArgs}
		if rule.handler == nil {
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
		}
		rule.prior = info.prior
	} else {
		rule.prior = rulePrior{seeded: prior.seeded, fromArgs: prior.fromArgs}
	}
	rule.prior.node = info.node
	if info.node != nil && info.prior.seeded && !rule.seedDepth {
		// A delivered seed enters the content walk without the resolve holder's depth.
		depth := w.depth
		w.depth = max(0, depth-holderDepth)
		rule.seedDepth = true
		defer func() { w.depth, rule.seedDepth = depth, false }()
	}
	cuts := w.cuts + rule.depthCuts
	var out any
	keep := true
	if info.prior.seeded && info.node != nil && (info.node.shared || info.node.underList && prior.node == nil) {
		if value.Kind() == reflect.Map {
			out = map[string]any{}
		} else {
			out = []any{}
		}
	} else {
		out, keep = w.captureTyped(value)
	}
	info.cut = cuts != w.cuts+rule.depthCuts
	if info.node != nil {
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

func (w *walk) copyRuleValue(value reflect.Value, info ruleValue) (any, bool) {
	cuts := w.cuts + w.rule.depthCuts
	shadow := info.prior.seeded && !w.rule.shadow
	var previous *walk
	if shadow {
		w.rule.shadow = true
		previous = w.contentWalk()
		previous.nodes, previous.depth = w.nodes, w.depth
		previous.strip(info.prior.value)
	}
	out, keep := w.captureTyped(value)
	info.cut = info.cut || cuts != w.cuts+w.rule.depthCuts
	if info.node != nil {
		out = identifiableRuleOutput(out)
	}
	if shadow {
		w.rule.shadow = false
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
	if key, ok := ruleIdentity(reflect.ValueOf(out)); keep && ok && info.node != nil {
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
	nodes     map[ruleObjectID]*handlerNode
	delivered any
	remaining int
	exceeded  bool
}

type handlerNode struct {
	parent    *handlerNode
	key       string
	index     int
	underList bool
	shared    bool
	object    map[string]any
	items     []any
}

type ruleObjectID struct {
	address uintptr
	typ     reflect.Type
}

func ruleID(key visit) ruleObjectID {
	return ruleObjectID{uintptr(key.ptr), key.typ}
}

type opaqueRuleValue struct {
	value  any
	node   *handlerNode
	seed   any
	seeded bool
}

func recordRuleScalar(value any) any {
	rv := reflect.ValueOf(value)
	if rv.IsValid() && !ruleScalar(rv) {
		return struct{}{}
	}
	return value
}

type rulePayload uint8

const (
	ruleMedia rulePayload = 1 << iota
	ruleBlob
	ruleURI
)

func markerPayload(object map[string]any) (payload rulePayload) {
	kind, _ := typeText(reflect.ValueOf(object["type"]))
	if mediaMap(object) || mediaTypes[kind] {
		payload |= ruleMedia
	}
	switch kind {
	case "blob", "image-data", "file-data":
		payload |= ruleBlob
	case "uri":
		if uri, _ := typeText(reflect.ValueOf(object["uri"])); isDataURI(uri) {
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
	record.add(original, nil, "", -1, 0)
	return record
}

func (record *handlerRecord) add(value any, parent *handlerNode, name string, index, depth int) {
	rv := reflect.ValueOf(value)
	if record.exceeded || parent == nil && !ruleContainer(rv) {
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
	if ruleContainer(rv) {
		record.remaining -= rv.Len()
		if record.remaining < 1 || depth >= maxWalkDepth {
			record.exceeded = true
			return
		}
	}
	node := &handlerNode{parent: parent, key: name, index: index, underList: index >= 0 || parent != nil && parent.underList}
	record.nodes[id] = node
	switch value := value.(type) {
	case map[string]any:
		node.object = make(map[string]any, len(value))
		for name, child := range value {
			node.object[name] = recordRuleScalar(child)
			record.add(child, node, name, -1, depth+2)
		}
	case []any:
		node.items = make([]any, len(value))
		for index, child := range value {
			node.items[index] = recordRuleScalar(child)
			record.add(child, node, "", index, depth+2)
		}
	}
}

func (node *handlerNode) delivered(root any) (any, bool) {
	if node.shared {
		return nil, false
	}
	if node.parent == nil {
		return root, root != nil
	}
	parent, _ := node.parent.delivered(root)
	if node.index >= 0 {
		list, _ := parent.([]any)
		if node.index < len(list) {
			return list[node.index], true
		}
		return nil, false
	}
	object, _ := parent.(map[string]any)
	value, ok := object[node.key]
	return value, ok
}

func (w *walk) intersectOpaque(value opaqueRuleValue) (any, bool) {
	var previous *walk
	if value.seeded && !w.rule.shadow {
		previous = w.contentWalk()
		previous.nodes, previous.depth = w.nodes, w.depth
		seed := value.seed
		if omitted, ok := seed.(omitRuleSeed); ok {
			seed = omitted.value
		}
		previous.strip(seed)
	}
	output, keep := w.strip(value.value)
	if previous != nil {
		w.nodes = max(w.nodes, previous.nodes)
	}
	delivered, present := value.node.delivered(w.rule.handler.delivered)
	if !keep || !present || value.node.underList || !reflect.DeepEqual(output, delivered) {
		w.rule.cutSeed = true
		return nil, false
	}
	return output, true
}

func (rule *ruleWalk) intersect(value, delivered any) (any, bool, bool) {
	key, _ := ruleIdentity(reflect.ValueOf(value))
	info := rule.captured[key]
	node := info.node
	if node != nil && node.underList {
		return nil, false, false
	}
	if node != nil {
		visible, present := node.delivered(delivered)
		if !present {
			return nil, false, false
		}
		out, keep := rule.intersectNode(value, visible, info)
		return out, keep, true
	}
	switch live := value.(type) {
	case map[string]any:
		var out map[string]any
		for key, child := range live {
			intersection, keep, changed := rule.intersect(child, delivered)
			if !keep {
				return nil, false, false
			}
			if changed {
				if out == nil {
					out = maps.Clone(live)
				}
				out[key] = intersection
			}
		}
		if out != nil {
			return out, true, true
		}
	case []any:
		var out []any
		for index, child := range live {
			intersection, keep, changed := rule.intersect(child, delivered)
			if !keep {
				return nil, false, false
			}
			if changed {
				if out == nil {
					out = slices.Clone(live)
				}
				out[index] = intersection
			}
		}
		if out != nil {
			return out, true, true
		}
	}
	return value, true, false
}

func (rule *ruleWalk) intersectNode(live, delivered any, info ruleValue) (any, bool) {
	node := info.node
	if node.shared {
		return nil, false
	}
	switch live := live.(type) {
	case map[string]any:
		visible, ok := delivered.(map[string]any)
		if !ok {
			return nil, false
		}
		out := make(map[string]any, len(live))
		current := info.live.(map[string]any)
		matched := false
		for key, value := range visible {
			old, existed := node.object[key]
			if !existed {
				old = struct{}{}
			}
			matched = matched || existed
			raw, present := current[key]
			if child, captured := live[key]; captured && present {
				childKey, _ := ruleIdentity(reflect.ValueOf(child))
				if recorded := rule.captured[childKey].node; recorded != nil && recorded.shared {
					return nil, false
				}
				if child, keep := rule.intersectEntry(child, value, raw, old, node, key, -1); keep {
					out[key] = child
				}
			} else if !existed && !present && !info.cut {
				out[key] = value
			}
		}
		return out, matched
	case []any:
		visible, ok := delivered.([]any)
		current := info.live.([]any)
		if !ok || len(current) != len(visible) || len(live) != len(visible) {
			return nil, false
		}
		out := make([]any, len(live))
		for index := range out {
			var old any = struct{}{}
			if index < len(node.items) {
				old = node.items[index]
			}
			child, keep := rule.intersectEntry(live[index], visible[index], current[index], old, node, "", index)
			if !keep {
				return nil, false
			}
			out[index] = child
		}
		return out, true
	}
	return nil, false
}

func (rule *ruleWalk) intersectEntry(live, delivered, raw, old any, parent *handlerNode, name string, index int) (any, bool) {
	key, _ := ruleIdentity(reflect.ValueOf(live))
	if child := rule.captured[key]; child.node != nil {
		if child.node.parent == parent && child.node.key == name && child.node.index == index {
			return rule.intersectNode(live, delivered, child)
		}
		if child.node.shared || child.node.underList {
			return nil, false
		}
	}
	if _, opaque := old.(struct{}); !opaque && reflect.DeepEqual(raw, old) && reflect.DeepEqual(live, old) {
		return delivered, true
	}
	return live, reflect.DeepEqual(live, delivered)
}
