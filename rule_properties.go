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
	value                 any
	memo                  map[visit]any
	seeded, present, item bool
}

type ruleValue struct {
	prior  rulePrior
	sticky any
	node   *handlerNode
	cut    bool
}

type ruleWalk struct {
	handler  *handlerRecord
	seeds    map[visit]any
	args     map[visit]any
	report   map[visit]any
	resolved map[visit]ruleValue
	captured map[visit]ruleValue
	prior    rulePrior
	opaque   int
	cutSeed  bool
	shadow   bool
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
	}
	if len(seeds) != 0 {
		rule.report = seeds[len(seeds)-1].memo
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
		merged, keep := rule.merge(out[key], delivered)
		if keep {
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

func (rule *ruleWalk) splitSeeds(memo map[visit]any) {
	rule.seeds = map[visit]any{}
	for key, value := range memo {
		if key.typ != ruleMapType && key.typ != ruleListType {
			continue
		}
		if rule.handler == nil {
			if _, omit := value.(omitRuleSeed); omit {
				continue
			}
		} else if rule.handler.nodes[key] == nil {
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
		key, _ := serializerIdentity(value)
		info, marked := rule.resolved[key]
		if !marked {
			return w.captureTyped(value)
		}
		return w.copyRuleValue(value, info)
	}
	key, stable := serializerIdentity(value)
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
		if rule.prior.seeded && !ruleScalar(value) {
			if !rule.prior.present {
				w.omitted, w.rejected, w.written = true, false, nil
				return nil, false
			}
			w.omitted, w.rejected, w.written = false, false, nil
			if old, reused := rule.prior.memo[key]; rule.prior.item && stable && reused {
				if seed, omit := old.(omitRuleSeed); omit {
					w.propertySeedHits++
					old = seed.value
				}
				return old, true
			}
			return rule.prior.value, true
		}
		rule.opaque++
		defer func() { rule.opaque-- }()
		return w.captureTyped(value)
	}
	prior := rule.prior
	defer func() { rule.prior = prior }()
	info := ruleValue{}
	if rule.handler != nil {
		info.node = rule.handler.nodes[key]
	}
	if old, seeded := rule.seeds[key]; stable && seeded {
		if seed, omit := old.(omitRuleSeed); omit {
			old = seed.value
		}
		memo := rule.report
		if _, present := memo[key]; !present {
			memo = rule.args
		}
		info.prior = rulePrior{value: old, memo: memo, seeded: true, present: true}
		info.sticky = old
		if atStart, present := rule.args[key]; present {
			info.sticky = atStart
		}
		rule.prior = info.prior
	} else {
		rule.prior = rulePrior{seeded: prior.seeded, memo: prior.memo}
	}
	cuts := w.cuts
	out, keep := w.captureTyped(value)
	if copied, ok := serializerIdentity(reflect.ValueOf(out)); keep && ok && (info.node != nil || info.prior.seeded) {
		info.cut = cuts != w.cuts || rule.resolved[copied].cut
		rule.resolved[copied] = info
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

func (w *walk) ruleChild(value reflect.Value, key string, index int) (any, bool) {
	if w.rule == nil || !w.resolve || !w.rule.prior.seeded {
		return w.typed(value)
	}
	prior := w.rule.prior
	defer func() { w.rule.prior = prior }()
	w.rule.prior = rulePrior{seeded: true, memo: prior.memo, item: index >= 0}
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
	start, cuts := w.nodes, w.cuts
	shadow := info.prior.seeded && !w.rule.shadow
	if shadow {
		w.rule.shadow = true
	}
	out, keep := w.captureTyped(value)
	info.cut = info.cut || cuts != w.cuts
	if shadow {
		w.rule.shadow = false
		// A deletion must not let a later value through a budget main already spent.
		previous := &walk{path: map[visit]bool{}, legacy: w.legacy, preserve: true, budget: true, nodes: start,
			depth: w.depth, layouts: w.layouts, countsLeftOut: true}
		previous.strip(info.prior.value)
		w.nodes = max(w.nodes, previous.nodes)
		w.rule.cutSeed = w.rule.cutSeed || previous.cuts != 0
	}
	if info.prior.seeded && w.rule.handler == nil {
		if object, ok := out.(map[string]any); ok {
			old, _ := info.sticky.(map[string]any)
			if info.sticky == nil || w.isBytes(old) {
				return nil, false
			}
			kind, _ := old["type"].(string)
			w.cutPayload(object, mediaMap(old), kind == "blob" || kind == "image-data" || kind == "file-data")
		}
	}
	if key, ok := serializerIdentity(reflect.ValueOf(out)); keep && ok && info.node != nil {
		w.rule.captured[key] = info
	}
	return out, keep
}

type handlerRecord struct {
	nodes      map[visit]*handlerNode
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
	object    map[string]any
	items     []any
	value     any
}

func recordRuleHandler(original, delivered any) *handlerRecord {
	record := &handlerRecord{nodes: map[visit]*handlerNode{}, delivered: delivered, remaining: maxWalkNodes}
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
	if record.exceeded || !ruleContainer(rv) || rv.IsNil() || rv.Kind() == reflect.Slice && rv.Cap() == 0 {
		return
	}
	key, _ := serializerIdentity(rv)
	if previous := record.nodes[key]; previous != nil {
		previous.shared = true
		return
	}
	record.remaining -= rv.Len()
	if record.remaining < 1 || depth >= maxWalkDepth {
		record.exceeded = true
		return
	}
	node := &handlerNode{parent: parent, key: name, index: index, underList: index >= 0 || parent != nil && parent.underList, value: value}
	record.nodes[key] = node
	switch value := value.(type) {
	case map[string]any:
		node.object = maps.Clone(value)
		for name, child := range value {
			record.add(child, node, name, -1, depth+2)
		}
	case []any:
		node.items = slices.Clone(value)
		for index, child := range value {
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

func sameRuleEntry(before, after any) bool {
	left, right := reflect.ValueOf(before), reflect.ValueOf(after)
	if !left.IsValid() || !right.IsValid() {
		return !left.IsValid() && !right.IsValid()
	}
	if left.Type() != right.Type() {
		return false
	}
	if ruleScalar(left) {
		if left.Kind() == reflect.Float64 || left.Kind() == reflect.Float32 {
			return math.Float64bits(left.Float()) == math.Float64bits(right.Float())
		}
		return left.Equal(right)
	}
	if key, stable := serializerIdentity(left); stable {
		other, _ := serializerIdentity(right)
		return key == other
	}
	return left == right
}

func (record *handlerRecord) unchanged(value any) bool {
	key, _ := serializerIdentity(reflect.ValueOf(value))
	node := record.nodes[key]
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
			if now, ok := value[key]; !ok || !sameRuleEntry(old, now) || !record.unchanged(now) {
				return false
			}
		}
	case []any:
		for index, old := range node.items {
			if now := value[index]; !sameRuleEntry(old, now) || !record.unchanged(now) {
				return false
			}
		}
	}
	return true
}

func (rule *ruleWalk) merge(value, delivered any) (any, bool) {
	key, _ := serializerIdentity(reflect.ValueOf(value))
	info := rule.captured[key]
	node := info.node
	if node != nil && (node.underList || info.cut) {
		return nil, false
	}
	switch live := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(live))
		if node != nil {
			return rule.mergeObject(out, live, delivered, info)
		}
		for key, child := range live {
			merged, keep := rule.merge(child, delivered)
			if !keep {
				return nil, false
			}
			out[key] = merged
		}
		return out, true
	case []any:
		if node != nil {
			list, ok := node.delivered(delivered).([]any)
			return list, ok && rule.handler.unchanged(node.value)
		}
		out := make([]any, len(live))
		for index, child := range live {
			merged, keep := rule.merge(child, delivered)
			if !keep {
				return nil, false
			}
			out[index] = merged
		}
		return out, true
	default:
		return value, true
	}
}

func (rule *ruleWalk) mergeObject(out, live map[string]any, delivered any, info ruleValue) (any, bool) {
	node := info.node
	visible, ok := node.delivered(delivered).(map[string]any)
	if !ok {
		return nil, false
	}
	matched := false
	current := node.value.(map[string]any)
	for key, value := range visible {
		_, existed := node.object[key]
		matched = matched || existed
		if _, present := current[key]; !existed && !present {
			out[key] = value
		}
	}
	if !matched {
		return nil, false
	}
	for key, child := range live {
		if old, existed := node.object[key]; existed && sameRuleEntry(old, current[key]) {
			visibleChild, present := visible[key]
			if !present {
				continue
			}
			childKey, _ := serializerIdentity(reflect.ValueOf(child))
			if rule.captured[childKey].node == nil {
				if text, ok := old.(string); !ok || child == text {
					child = visibleChild
				}
				out[key] = child
				continue
			}
		}
		merged, keep := rule.merge(child, delivered)
		if !keep {
			return nil, false
		}
		out[key] = merged
	}
	legacy := !cfg().emitSpans
	if !legacy {
		if isBytes(out) {
			return nil, false
		}
		out = inlineFree(out)
	}
	stripping := walk{legacy: legacy}
	stripping.cutPayload(out, mediaMap(live) || mediaMap(visible), false)
	return stripMap(out), true
}
