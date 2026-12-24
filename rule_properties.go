package rudderstackai

import (
	"cmp"
	"encoding/json"
	"hash/maphash"
	"maps"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unsafe"
	"weak"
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
	prior          rulePrior
	node           *handlerNode
	live           any
	cut            bool
	parentSeeded   bool
	restrictedData bool
	project        bool
	ruleRedactions
}

type ruleRedactions struct {
	payload rulePayload
	buffer  bool
	drop    bool
}

type intersectedRuleList []any

type ruleWalk struct {
	handler               *handlerRecord
	seeds                 map[visit]any
	args                  map[visit]any
	argBoxes, resultBoxes *boxedField
	result                map[visit]any
	resolved              map[visit]ruleValue
	captured              map[visit]ruleValue
	redactions            map[unsafe.Pointer]ruleRedactions
	prior                 rulePrior
	cutSeed               bool
	shadow                bool
	projecting            bool
	keepArgs              bool
	depthCuts             int
	seedDepth             bool
	blocked               map[string]bool
	roots                 map[visit]any
	liveContainers        map[visit]any
	payloadPriors         map[visit]ruleProjectionPrior
	origins               map[ruleObjectID]ruleObjectID
}

func captureRuleProperties(properties map[string]any, handler *handlerRecord, seeds ...captureSeed) (map[string]any, map[string]bool) {
	if len(properties) == 0 || handler != nil && handler.exceeded {
		return map[string]any{}, nil
	}
	rule := &ruleWalk{handler: handler, resolved: map[visit]ruleValue{}}
	if handler != nil {
		rule.captured = map[visit]ruleValue{}
	}
	if len(seeds) != 0 {
		if handler != nil {
			rule.resultBoxes = seeds[0].boxes
		} else {
			rule.args = seeds[0].memo
			rule.argBoxes = seeds[0].boxes
			rule.keepArgs = seeds[0].keepContainers
			if len(seeds) > 1 {
				rule.result = seeds[1].memo
				rule.resultBoxes = seeds[1].boxes
			}
			for _, seed := range seeds {
				if seed.boxes != nil && seed.boxes.intersect {
					root := reflect.ValueOf(seed.ruleRoot)
					key, stable := ruleIdentity(root)
					if prior, present := seed.memo[key]; stable && present && liveRuleContainer(root) {
						if rule.roots == nil {
							rule.roots = make(map[visit]any)
							rule.liveContainers = make(map[visit]any)
						}
						if _, exists := rule.roots[key]; !exists {
							rule.roots[key] = prior
						}
					}
				}
			}
		}
	}
	return captureProperties(properties, rule, seeds)
}

type boxedID struct {
	typ   uintptr
	data  uintptr
	owner weak.Pointer[byte]
}

type boxedSerializer struct {
	box  boxedID
	text bool
}

type boxedOutput struct {
	value  any
	kept   bool
	failed bool
}

type boxedField struct {
	outputs     map[boxedSerializer]boxedOutput
	inputs      map[boxedSerializer][]boxedInputPart
	containers  map[ruleObjectID]bool
	structs     map[reflect.Type]ruleRedactions
	serializers map[serializerDispatch]bool
	payloads    *rulePayloadSnapshot
	intersect   bool
}

type rulePayloadSnapshot struct {
	uris       map[*byte]ruleTextID
	shortURIs  map[ruleTextID]string
	text       map[ruleTextID]bool
	containers map[uintptr]weak.Pointer[byte]
	ranges     []rulePayloadRange
	origins    map[ruleObjectID]ruleObjectID
	stripped   map[ruleObjectID]bool
	remaining  int
	exceeded   bool
}

type ruleTextID struct {
	address uintptr
	size    int
}

func ruleText(text string) ruleTextID {
	return ruleTextID{uintptr(unsafe.Pointer(unsafe.StringData(text))), len(text)}
}

type rulePayloadRange struct {
	start, end uintptr
	owner      weak.Pointer[byte]
}

func (snapshot *rulePayloadSnapshot) recordURI(text, mime string) {
	if snapshot.uris == nil {
		snapshot.uris = make(map[*byte]ruleTextID)
	}
	id := ruleText(text)
	snapshot.uris[unsafe.StringData(mime)] = id
	if len(text) != 0 && len(text) <= 32 && snapshot.shortURIs[id] == "" {
		if snapshot.shortURIs == nil {
			snapshot.shortURIs = make(map[ruleTextID]string)
		}
		snapshot.shortURIs[id] = strings.Clone(text)
	}
	snapshot.recordText(text)
}

func (snapshot *rulePayloadSnapshot) recordText(text string) {
	if text != "" {
		if snapshot.text == nil {
			snapshot.text = make(map[ruleTextID]bool)
		}
		snapshot.text[ruleText(text)] = true
	}
}

func (w *walk) recordPayloadObject(object map[string]any, original reflect.Value) {
	record := func(key string) {
		if value := original.MapIndex(reflect.ValueOf(key)); value.IsValid() {
			w.recordPayload(value.Interface(), 0)
		}
	}
	payload := markerPayload(object)
	if isBytes(object) {
		record("data")
	}
	if mediaMap(object) || !w.legacy && payload&ruleURI != 0 {
		for key := range payloadKeys {
			record(key)
		}
	}
	if !w.legacy && payload&ruleBlob != 0 {
		record("content")
	}
}

func (w *walk) recordPayload(value any, depth int) {
	snapshot := w.rulePayloads
	w.payloadHits++
	if snapshot.exceeded {
		return
	}
	if raw, ok := value.(rawJSON); ok {
		if key, stable := ruleIdentity(raw.original); stable {
			w.rulePayloads.recordContainer(key)
		}
	}
	value = resolvedPayload(value)
	if key, stable := ruleIdentity(reflect.ValueOf(value)); stable {
		if w.payloadNodes[key] {
			return
		}
		if w.payloadNodes == nil {
			w.payloadNodes = make(map[visit]bool)
		}
		w.payloadNodes[key] = true
	}
	if depth >= maxWalkDepth || snapshot.remaining == 0 {
		snapshot.exceeded = true
		return
	}
	snapshot.remaining--
	switch child := value.(type) {
	case string:
		snapshot.recordText(child)
	case map[string]any:
		for _, entry := range child {
			w.recordPayload(entry, depth+1)
		}
	case []any:
		if isBufferData(child) {
			return
		}
		if len(child) > snapshot.remaining {
			snapshot.exceeded = true
			return
		}
		for _, entry := range child {
			w.recordPayload(entry, depth+1)
		}
	}
}

func resolvedPayload(value any) any {
	switch encoded := value.(type) {
	case serialized:
		return encoded.value
	case rawJSON:
		return encoded.value
	default:
		return value
	}
}

func (snapshot *rulePayloadSnapshot) recordContainer(key visit) {
	if snapshot.remaining == 0 {
		snapshot.exceeded = true
		return
	}
	snapshot.remaining--
	if start, end := ruleSliceRange(key); start < end {
		snapshot.ranges = append(snapshot.ranges, rulePayloadRange{start, end, weak.Make((*byte)(key.ptr))})
		return
	}
	if snapshot.containers == nil {
		snapshot.containers = make(map[uintptr]weak.Pointer[byte])
	}
	snapshot.containers[uintptr(key.ptr)] = weak.Make((*byte)(key.ptr))
}

func (snapshot *rulePayloadSnapshot) recordOrigins(memo map[visit]any, copies map[copyKey]copied, payloads map[ruleObjectID]bool) {
	sources := make(map[ruleObjectID]ruleObjectID)
	for source, value := range memo {
		if id := ruleContainerID(value); id.address != 0 && (source.typ.Kind() == reflect.Map || source.typ.Kind() == reflect.Slice) {
			sources[id] = ruleID(source)
		}
	}
	snapshot.origins = make(map[ruleObjectID]ruleObjectID)
	snapshot.stripped = make(map[ruleObjectID]bool)
	for key, value := range copies {
		id := ruleContainerID(value.out)
		if id.address != 0 {
			input := ruleID(key.visit)
			if source := sources[input]; source.address != 0 {
				snapshot.origins[id] = source
			}
			if payloads[input] {
				snapshot.stripped[id] = true
			}
		}
	}
}

func ruleSliceRange(key visit) (start, end uintptr) {
	start = uintptr(key.ptr)
	end = start
	if key.typ.Kind() == reflect.Slice {
		end += uintptr(key.n) * key.typ.Elem().Size()
	}
	return start, end
}

func (snapshot *rulePayloadSnapshot) finish() {
	slices.SortFunc(snapshot.ranges, func(left, right rulePayloadRange) int { return cmp.Compare(left.start, right.start) })
	merged := snapshot.ranges[:0]
	for _, current := range snapshot.ranges {
		if len(merged) != 0 && current.start < merged[len(merged)-1].end {
			last := &merged[len(merged)-1]
			last.end = max(last.end, current.end)
		} else {
			merged = append(merged, current)
		}
	}
	clear(snapshot.ranges[len(merged):])
	snapshot.ranges = merged
}

func (rule *ruleWalk) payloadSnapshots() (snapshots [2]*rulePayloadSnapshot) {
	if rule.argBoxes != nil {
		snapshots[0] = rule.argBoxes.payloads
	}
	if rule.resultBoxes != nil && rule.resultBoxes.payloads != snapshots[0] {
		snapshots[1] = rule.resultBoxes.payloads
	}
	return snapshots
}

func (rule *ruleWalk) keepPayloadRestrictions(value any) (any, bool) {
	snapshots := rule.payloadSnapshots()
	if len(rule.payloadPriors) == 0 && (snapshots[0] == nil || len(snapshots[0].text) == 0) &&
		(snapshots[1] == nil || len(snapshots[1].text) == 0) {
		return value, true
	}
	projection := ruleProjection{rule: rule, remaining: maxWalkNodes, seed: maphash.MakeSeed()}
	out, keep, _ := transformRuleValues(value, func(value any) (any, bool, bool, bool) {
		key, _ := ruleIdentity(reflect.ValueOf(value))
		if prior, present := rule.payloadPriors[key]; present {
			projection.selection = prior.selection
			out, keep := projection.intersect(value, prior.value)
			return out, keep, true, false
		}
		if text, ok := value.(string); ok {
			id := ruleText(text)
			for _, snapshot := range snapshots {
				if snapshot != nil && snapshot.text[id] {
					return nil, false, false, false
				}
			}
		}
		return value, true, false, true
	})
	return out, keep
}

func (rule *ruleWalk) restrictedContainer(key visit) bool {
	for _, snapshot := range rule.payloadSnapshots() {
		if snapshot != nil && snapshot.restrictedContainer(key) {
			return true
		}
	}
	return false
}

func (snapshot *rulePayloadSnapshot) restrictedContainer(key visit) bool {
	start, end := ruleSliceRange(key)
	end = max(end, start+1)
	if snapshot.containers[start].Value() != nil {
		return true
	}
	index, _ := slices.BinarySearchFunc(snapshot.ranges, start, func(current rulePayloadRange, start uintptr) int {
		if current.end <= start {
			return -1
		}
		return 0
	})
	for _, current := range snapshot.ranges[index:] {
		if current.start >= end {
			break
		}
		if current.owner.Value() != nil {
			return true
		}
	}
	return false
}

func (rule *ruleWalk) restoreRestrictedURI(live any, mime string) (any, bool) {
	for _, snapshot := range rule.payloadSnapshots() {
		if snapshot != nil {
			if original, found := snapshot.uris[unsafe.StringData(mime)]; found {
				text, ok := live.(string)
				if ok && (text == mime || ruleText(text) == original || text != "" && text == snapshot.shortURIs[original]) {
					return mime, true
				}
				return nil, false
			}
		}
	}
	return live, true
}

func (rule *ruleWalk) strippedSelection(value any) bool {
	id := ruleContainerID(value)
	for _, snapshot := range rule.payloadSnapshots() {
		if snapshot != nil && snapshot.stripped[id] {
			return true
		}
	}
	return false
}

func (rule *ruleWalk) hasRestrictedURI() bool {
	for _, snapshot := range rule.payloadSnapshots() {
		if snapshot != nil && len(snapshot.uris) != 0 {
			return true
		}
	}
	return false
}

type boxedStruct struct {
	typ   reflect.Type
	field *boxedField
}

type serializerDispatch struct {
	typ  reflect.Type
	text bool
}

func serializerDispatchFor(value, target reflect.Value) serializerDispatch {
	typ := value.Type()
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	return serializerDispatch{typ, textOverridesJSON(target)}
}

func (field *boxedField) recordSerializer(dispatch serializerDispatch) {
	if field.serializers == nil {
		field.serializers = make(map[serializerDispatch]bool)
	}
	field.serializers[dispatch] = true
}

func (rule *ruleWalk) restrictSerializer(dispatch serializerDispatch) bool {
	return rule.argBoxes != nil && rule.argBoxes.serializers[dispatch] ||
		rule.resultBoxes != nil && rule.resultBoxes.serializers[dispatch]
}

func (rule *ruleWalk) structRedactions(typ reflect.Type) (redactions ruleRedactions) {
	for _, field := range [...]*boxedField{rule.argBoxes, rule.resultBoxes} {
		if field != nil {
			prior := field.structs[typ]
			redactions.drop = redactions.drop || prior.drop
			redactions.payload |= prior.payload
		}
	}
	return redactions
}

func (field *boxedField) restrictStruct(typ reflect.Type, redactions ruleRedactions) {
	if !redactions.drop && redactions.payload == 0 {
		return
	}
	if field.structs == nil {
		field.structs = make(map[reflect.Type]ruleRedactions)
	}
	prior := field.structs[typ]
	prior.drop = prior.drop || redactions.drop
	prior.payload |= redactions.payload
	field.structs[typ] = prior
}

func originalStructRedactions(value reflect.Value) (redactions ruleRedactions) {
	var buffer bool
	var data reflect.Value
	for _, field := range cachedJSONFields(value.Type()) {
		original := fieldAt(value, field.index)
		if !original.IsValid() || field.omitEmpty && isEmptyValue(original) || field.omitZero && field.isZero == nil && original.IsZero() {
			continue
		}
		if field.name == "type" {
			kind, _ := typeText(original)
			if buffer = kind == "Buffer"; buffer {
				continue
			}
		}
		media, blob := markers(field.name, original)
		if media {
			redactions.payload |= ruleMedia
		}
		if blob {
			redactions.payload |= ruleBlob
		}
		switch field.name {
		case "data":
			data = original
		case "uri":
			if uri, _ := typeText(original); isDataURI(uri) {
				redactions.payload |= ruleURI
			}
		}
	}
	redactions.drop = buffer && originalBufferData(data)
	return redactions
}

func originalBufferData(value reflect.Value) bool {
	for range maxWalkDepth {
		if !value.IsValid() {
			return false
		}
		if _, custom := customTarget(value); custom {
			return true
		}
		switch value.Kind() {
		case reflect.Interface, reflect.Pointer:
			value = value.Elem()
			continue
		case reflect.Slice:
			if value.IsNil() || value.Type().Elem().Kind() == reflect.Uint8 {
				return false
			}
		case reflect.Array:
		default:
			return false
		}
		if value.Len() > maxWalkNodes {
			return true
		}
		for index := 0; index < value.Len(); index++ {
			if !originalBufferByte(value.Index(index)) {
				return false
			}
		}
		return true
	}
	return true
}

func originalBufferByte(value reflect.Value) bool {
	for range maxWalkDepth {
		if !value.IsValid() {
			return false
		}
		if _, custom := customTarget(value); custom {
			return true
		}
		switch value.Kind() {
		case reflect.Interface, reflect.Pointer:
			value = value.Elem()
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return isByte(value.Int())
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
			return value.Uint() <= 255
		case reflect.Float32, reflect.Float64:
			return isByte(value.Float())
		case reflect.String:
			return value.Type() == jsonNumberType && isByte(json.Number(value.String()))
		default:
			return false
		}
	}
	return true
}

func (rule *ruleWalk) boxedOutput(id boxedSerializer, input []boxedInputPart) (boxedOutput, bool) {
	first, second := rule.resultBoxes, rule.argBoxes
	if rule.prior.fromArgs {
		first, second = second, first
	}
	for _, field := range [...]*boxedField{first, second} {
		if field != nil {
			if output, seen := field.outputs[id]; seen {
				if !slices.Equal(input, field.inputs[id]) || output.failed && len(input) != 0 && !rule.prior.seeded {
					return boxedOutput{}, true
				}
				return output, true
			}
		}
	}
	return boxedOutput{}, false
}

type boxedInputPart struct {
	bits uint64
	text string
	ref  weak.Pointer[byte]
}

func boxedInput(parts []boxedInputPart, value reflect.Value) ([]boxedInputPart, bool) {
	if len(parts) >= 16 {
		return nil, false
	}
	var part boxedInputPart
	switch value.Kind() {
	case reflect.Struct, reflect.Array:
		parts = append(parts, part)
		size := value.Type().NumField
		child := value.Field
		if value.Kind() == reflect.Array {
			size = value.Len
			child = value.Index
		}
		for index := 0; index < size(); index++ {
			var ok bool
			if parts, ok = boxedInput(parts, child(index)); !ok {
				return nil, false
			}
		}
		return parts, true
	case reflect.Bool:
		if value.Bool() {
			part.bits = 1
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		part.bits = uint64(value.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		part.bits = value.Uint()
	case reflect.Float64:
		part.bits = math.Float64bits(value.Float())
	case reflect.String:
		if len(value.String()) > 256 {
			return nil, false
		}
		part.text = strings.Clone(value.String())
	case reflect.Pointer:
		part.ref = weak.Make((*byte)(value.UnsafePointer()))
	default:
		return nil, false
	}
	return append(parts, part), true
}

func boxedReceiver(value, target reflect.Value) (boxedSerializer, []boxedInputPart) {
	text := textOverridesJSON(target)
	if box := serializerBox(target); box.typ != 0 {
		return boxedSerializer{box, text}, nil
	}
	if !value.CanAddr() || value.Kind() == reflect.Pointer || value.Type().Size() == 0 {
		return boxedSerializer{}, nil
	}
	input, ok := boxedInput(nil, value)
	if !ok {
		return boxedSerializer{}, nil
	}
	address := value.Addr().UnsafePointer()
	return boxedSerializer{boxedID{uintptr(reflect.ValueOf(value.Type()).UnsafePointer()), uintptr(address), weak.Make((*byte)(address))}, text}, input
}

func serializerBox(value reflect.Value) boxedID {
	if value.Kind() == reflect.Interface {
		value = value.Elem()
	}
	if !value.IsValid() || value.Kind() == reflect.Pointer || value.CanAddr() || !value.CanInterface() {
		return boxedID{}
	}
	boxed := value.Interface()
	words := *(*struct {
		typ  uintptr
		data unsafe.Pointer
	})(unsafe.Pointer(&boxed))
	return boxedID{words.typ, uintptr(words.data), weak.Make((*byte)(words.data))}
}

type boxedSeed struct {
	id    boxedSerializer
	value any
}

func (w *walk) addBoxedSeed(seeds []boxedSeed, source reflect.Value, captured any) []boxedSeed {
	if source.Kind() == reflect.Interface {
		source = source.Elem()
	}
	if source.IsValid() && source.Type() == serializedType {
		if box := source.Interface().(serialized).box; box.box.typ != 0 {
			return append(seeds, boxedSeed{box, captured})
		}
	}
	if key, ok := serializerIdentity(reflect.ValueOf(captured)); ok && len(w.boxedCopies[key]) != 0 {
		return append(seeds, boxedSeed{value: key})
	}
	return seeds
}

func (w *walk) keepBoxedSeeds(captured any, seeds []boxedSeed) {
	if len(seeds) != 0 {
		key, _ := serializerIdentity(reflect.ValueOf(captured))
		w.boxedCopies[key] = seeds
	}
}

func (w *walk) fillBoxedOutputs(source, copied any, boxes map[boxedSerializer]boxedOutput) {
	seen := make(map[visit]bool)
	var collect func([]boxedSeed)
	collect = func(seeds []boxedSeed) {
		for _, seed := range seeds {
			if seed.id.box.typ == 0 {
				key := seed.value.(visit)
				if !seen[key] {
					seen[key] = true
					collect(w.boxedCopies[key])
				}
			} else if !boxes[seed.id].kept {
				boxes[seed.id] = boxedOutput{value: seed.value, kept: true, failed: boxes[seed.id].failed}
			}
		}
	}
	collect(w.addBoxedSeed(nil, reflect.ValueOf(source), copied))
}

func (w *walk) copyBoxedSnapshot(root any, field *boxedField) {
	if copied, keep := w.entry(root); keep && w.boxedCopies != nil {
		if field.outputs == nil {
			field.outputs = make(map[boxedSerializer]boxedOutput)
		}
		w.fillBoxedOutputs(root, copied, field.outputs)
	}
}

func ruleContainer(value reflect.Value) bool {
	return value.IsValid() && (value.Type() == ruleMapType || value.Type() == ruleListType)
}

func liveRuleContainer(value reflect.Value) bool {
	if value.Kind() != reflect.Map && value.Kind() != reflect.Slice || value.Type() == rawMessageType || ruleNativeBytes(value) {
		return false
	}
	_, custom := customTarget(value)
	return !custom
}

func (rule *ruleWalk) liveContainer(value reflect.Value, key visit) bool {
	if !rule.projecting {
		return false
	}
	_, root := rule.roots[key]
	return root || ruleContainer(value) || value.Kind() == reflect.Slice && value.Type().Elem().Kind() != reflect.Uint8 &&
		ruleScalar(reflect.Zero(value.Type().Elem())) && liveRuleContainer(value)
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
		root, projected := rule.roots[key]
		if key.typ != ruleMapType && key.typ != ruleListType && !projected {
			continue
		}
		if projected {
			value = root
		}
		if _, omit := value.(omitRuleSeed); omit {
			continue
		}
		if rule.handler == nil {
			if _, arg := rule.args[key]; arg && rule.keepArgs && !projected {
				continue
			}
		} else if rule.handler.nodes[ruleID(key)] == nil {
			continue
		}
		rule.seeds[key] = value
		delete(memo, key)
	}
}

func (w *walk) ruleTyped(value reflect.Value, boxed bool) (any, bool) {
	rule := w.rule
	if !value.IsValid() || value.Kind() == reflect.Interface {
		return w.captureTyped(value, boxed)
	}
	key, stable := ruleIdentity(value)
	_, projected := rule.roots[key]
	container := ruleContainer(value) || projected
	if !w.resolve {
		if value.Type() == reflect.TypeFor[opaqueRuleValue]() {
			return w.intersectOpaque(value.Interface().(opaqueRuleValue))
		}
		if !container {
			return w.captureTyped(value, boxed)
		}
		info, marked := rule.resolved[key]
		if !marked {
			return w.captureTyped(value, boxed)
		}
		return w.copyRuleValue(value, info)
	}
	if stable && rule.restrictedContainer(key) {
		w.omitted, w.rejected, w.written = true, false, nil
		return nil, false
	}
	var node *handlerNode
	if stable && rule.handler != nil {
		node = rule.handler.nodes[ruleID(key)]
		if node == nil && value.Kind() == reflect.Slice && rule.handler.slices[ruleSliceBacking(key)] {
			w.omitted, w.rejected, w.written = true, false, nil
			return nil, false
		}
		if _, unpaired := w.memo[key].(omitRuleSeed); unpaired && rule.prior.node != nil {
			w.omitted, w.rejected, w.written = true, false, nil
			return nil, false
		}
		if node == nil && value.Type() == ruleListType {
			node = rule.handler.copiedList(value.Interface().([]any))
		}
	}
	if !container {
		if rule.handler != nil && w.omitHandlerOpaque(value, key, node) {
			w.omitted, w.rejected, w.written = true, false, nil
			return nil, false
		}
		if rule.prior.seeded && rule.handler == nil && ruleNativeBytes(value) {
			w.omitted, w.rejected, w.written = true, false, nil
			return nil, false
		}
		if stable && rule.prior.seeded && rule.handler == nil && value.Kind() == reflect.Pointer {
			if seed, seen := w.memo[key]; seen && seed == nil && rule.structRedactions(value.Type().Elem()).drop {
				w.omitted, w.rejected, w.written = true, false, nil
				return nil, false
			}
		}
		if stable && rule.prior.fromArgs && !rule.liveContainer(value, key) {
			if old, reused := rule.args[key]; reused {
				w.omitted, w.rejected, w.written = false, false, nil
				if seed, omit := old.(omitRuleSeed); omit {
					w.propertySeedHits++
					old = seed.value
				}
				return old, true
			}
		}
		out, keep := w.captureTyped(value, boxed)
		if keep && node != nil && rule.prior.node == nil {
			out = opaqueRuleValue{out, node}
		}
		return out, keep
	}
	prior := rule.prior
	defer func() { rule.prior = prior }()
	info := ruleValue{node: node, parentSeeded: prior.seeded}
	if node != nil {
		info.live = value.Interface()
	}
	if old, seeded := rule.seeds[key]; stable && seeded {
		info.project = projected
		_, fromArgs := rule.args[key]
		_, fromResult := rule.result[key]
		preferArgs := fromArgs && !fromResult
		if args, result := rule.argBoxes, rule.resultBoxes; args != nil && result != nil && args.containers != nil && result.containers != nil {
			id := ruleID(key)
			preferArgs = args.containers[id] && !result.containers[id]
		}
		info.prior = rulePrior{value: old, seeded: true, fromArgs: preferArgs}
		if rule.handler == nil {
			info.rememberRedactions(w, old)
			if atStart, present := rule.args[key]; present && fromResult {
				info.rememberRedactions(w, atStart)
			}
			if info.drop && old == nil && !info.parentSeeded && value.Kind() == reflect.Map {
				if data, stable := ruleIdentity(reflect.ValueOf(value.Interface().(map[string]any)["data"])); stable {
					info.restrictedData = rule.restrictedContainer(data)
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
		projecting := rule.projecting
		rule.projecting = projecting || info.project
		out, keep = w.captureTyped(value, boxed)
		rule.projecting = projecting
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

func (info *ruleValue) rememberRedactions(w *walk, snapshot any) {
	redactions := w.snapshotRedactions(snapshot)
	info.drop = info.drop || redactions.drop
	info.buffer = info.buffer || redactions.buffer
	info.payload |= redactions.payload
}

func (w *walk) snapshotRedactions(snapshot any) ruleRedactions {
	object, ok := snapshot.(map[string]any)
	if !ok {
		return ruleRedactions{drop: snapshot == nil}
	}
	key := reflect.ValueOf(object).UnsafePointer()
	if redactions, seen := w.rule.redactions[key]; seen {
		return redactions
	}
	redactions := w.objectRedactions(object, key)
	if w.rule.redactions == nil {
		w.rule.redactions = make(map[unsafe.Pointer]ruleRedactions)
	}
	w.rule.redactions[key] = redactions
	return redactions
}

func (w *walk) objectRedactions(object map[string]any, key unsafe.Pointer) ruleRedactions {
	redactions := ruleRedactions{
		drop: (&walk{legacy: w.legacy}).isBytes(object), buffer: object["type"] == "Buffer", payload: markerPayload(object),
	}
	if lay := w.layouts[key]; lay != nil && lay.strippedURI {
		redactions.payload |= ruleURI
	}
	return redactions
}

func (w *walk) omitHandlerOpaque(value reflect.Value, key visit, node *handlerNode) bool {
	rule := w.rule
	if target, custom := customTarget(value); custom {
		if node == nil && key.ptr != nil {
			switch {
			case value.Kind() == reflect.Map && value.Type().ConvertibleTo(ruleMapType):
				key.typ = ruleMapType
			case value.Kind() == reflect.Slice && value.Type().ConvertibleTo(ruleListType):
				key.typ = ruleListType
			}
			node = rule.handler.nodes[ruleID(key)]
		}
		if node != nil || rule.prior.node != nil || rule.prior.seeded || rule.handler.boxes[serializerBox(target)] {
			memoKey, _ := serializerMemoIdentity(value, target)
			_, captured := w.memo[memoKey]
			seededRoot := node != nil && node.parent == nil && node.object == nil && node.items == nil
			return !captured || rule.handler.byteTransport && !seededRoot
		}
	}
	if node != nil && value.Kind() == reflect.Map {
		keyType := value.Type().Key()
		if keyType.Kind() != reflect.String && keyType.Implements(textType) {
			if _, present := node.delivered(rule.handler.delivered); !present {
				return true
			}
		}
	}
	if parent := rule.prior.node; parent != nil && rule.prior.seeded && !ruleScalar(value) {
		_, present := parent.delivered(rule.handler.delivered)
		_, captured := w.memo[key]
		return !present && !captured
	}
	return false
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
	prior := info.prior.value
	if shadow {
		w.rule.shadow = true
		previous = w.contentWalk()
		previous.nodes, previous.depth = w.nodes, w.depth
		if visible, keep := previous.strip(prior); info.project && (!keep || previous.cuts != 0) {
			prior = visible
		}
	}
	projecting := w.rule.projecting
	w.rule.projecting = projecting || info.project
	out, keep := w.captureTyped(value, false)
	w.rule.projecting = projecting
	info.cut = info.cut || cuts != w.cuts+w.rule.depthCuts
	if info.node != nil {
		out = identifiableRuleOutput(out)
	}
	if shadow {
		w.rule.shadow = false
		w.nodes = max(w.nodes, previous.nodes)
		w.rule.cutSeed = w.rule.cutSeed || w.rule.handler == nil && previous.cuts != 0 && info.cut
		if previous.cuts != 0 && info.buffer {
			info.payload |= ruleMedia
		}
	}
	if info.prior.seeded && w.rule.handler == nil {
		if info.drop && !info.parentSeeded && info.prior.value == nil {
			if info.restrictedData {
				return nil, true
			}
			if current, ok := value.Interface().(map[string]any); ok && isBufferData(current["data"]) {
				return nil, true
			}
		}
		if object, ok := out.(map[string]any); ok {
			previous, _ := info.prior.value.(map[string]any)
			if lay := w.layouts[reflect.ValueOf(previous).UnsafePointer()]; lay != nil {
				for _, name := range lay.names {
					if _, present := previous[name]; mediaKeys[name] && !present {
						delete(object, name)
					}
				}
			}
			if info.drop {
				if !w.legacy || w.depth != 0 || !info.buffer {
					w.omitted = true
					return nil, false
				}
				maps.DeleteFunc(object, func(key string, current any) bool {
					prior, present := previous[key]
					return !present || !ruleJSONEqual(prior, current)
				})
				info.payload |= ruleMedia
			}
			if previous != nil && info.payload&ruleBlob != 0 {
				oldType, _ := previous["type"].(string)
				if oldType != "" && object["type"] != oldType {
					delete(object, "type")
				}
			}
			info.payload.strip(w, object)
		}
	}
	if keep && info.prior.seeded && !projecting && !info.project && w.rule.hasRestrictedURI() {
		out, keep = w.rule.restoreRuleURIs(out, info.prior.value)
	}
	if keep && (info.project || info.prior.seeded && !projecting && w.rule.strippedSelection(prior)) {
		out = identifiableRuleOutput(out)
		if key, stable := ruleIdentity(reflect.ValueOf(out)); stable {
			if w.rule.payloadPriors == nil {
				w.rule.payloadPriors = make(map[visit]ruleProjectionPrior)
			}
			w.rule.payloadPriors[key] = ruleProjectionPrior{prior, !info.project}
		}
	}
	if key, ok := ruleIdentity(reflect.ValueOf(out)); keep && ok && info.node != nil {
		w.rule.captured[key] = info
	}
	return out, keep
}

func (rule *ruleWalk) restoreRuleURIs(live, prior any) (any, bool) {
	switch previous := prior.(type) {
	case map[string]any:
		if current, ok := live.(map[string]any); ok {
			for key, child := range current {
				if restored, keep := rule.restoreRuleURIs(child, previous[key]); keep {
					current[key] = restored
				} else {
					delete(current, key)
				}
			}
		}
	case []any:
		if current, ok := live.([]any); ok && len(current) == len(previous) {
			for index, child := range current {
				restored, keep := rule.restoreRuleURIs(child, previous[index])
				if !keep {
					return nil, false
				}
				current[index] = restored
			}
		}
	case string:
		return rule.restoreRestrictedURI(live, previous)
	}
	return live, true
}

func identifiableRuleOutput(value any) any {
	if list, ok := value.([]any); ok && cap(list) == 0 {
		return make([]any, 0, 1)
	}
	return value
}

type handlerRecord struct {
	nodes         map[ruleObjectID]*handlerNode
	slices        map[ruleObjectID]bool
	boxes         map[boxedID]bool
	delivered     any
	remaining     int
	exceeded      bool
	byteTransport bool
}

type handlerNode struct {
	parent    *handlerNode
	key       string
	index     int
	underList bool
	shared    bool
	listItem  weak.Pointer[byte]
	object    map[string]any
	items     []any
}

type ruleObjectID struct {
	address uintptr
	typ     reflect.Type
	length  int
}

func ruleID(key visit) ruleObjectID {
	return ruleObjectID{uintptr(key.ptr), key.typ, key.n}
}

func ruleContainerID(value any) ruleObjectID {
	rv := reflect.ValueOf(value)
	if ruleContainer(rv) {
		if key, ok := ruleIdentity(rv); ok {
			return ruleID(key)
		}
	}
	return ruleObjectID{}
}

func ruleSliceBacking(key visit) ruleObjectID {
	return ruleObjectID{address: uintptr(key.ptr), typ: key.typ}
}

type opaqueRuleValue struct {
	value any
	node  *handlerNode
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

func (record *handlerRecord) copiedList(list []any) *handlerNode {
	var parent *handlerNode
	for index, item := range list {
		key, stable := ruleIdentity(reflect.ValueOf(item))
		if !stable {
			return nil
		}
		node := record.nodes[ruleID(key)]
		if node == nil || node.shared || node.index != index || node.parent == nil || node.listItem.Value() != (*byte)(key.ptr) {
			return nil
		}
		if index == 0 {
			parent = node.parent
			if parent.shared || parent.underList || len(parent.items) != len(list) {
				return nil
			}
		} else if node.parent != parent {
			return nil
		}
	}
	return parent
}

func (record *handlerRecord) add(value any, parent *handlerNode, name string, index, depth int) {
	rv := reflect.ValueOf(value)
	if record.exceeded {
		return
	}
	key, stable := ruleIdentity(rv)
	if !stable {
		if rv.IsValid() {
			if target, custom := customTarget(rv); custom {
				if box := serializerBox(target); box.typ != 0 {
					if record.boxes == nil {
						record.boxes = map[boxedID]bool{}
					}
					record.boxes[box] = true
				}
			}
		}
		return
	}
	id := ruleID(key)
	if rv.Kind() == reflect.Slice {
		if record.slices == nil {
			record.slices = make(map[ruleObjectID]bool)
		}
		record.slices[ruleSliceBacking(key)] = true
	}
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
	if index >= 0 {
		node.listItem = weak.Make((*byte)(key.ptr))
	}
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
	output, keep := w.strip(value.value)
	delivered, present := value.node.delivered(w.rule.handler.delivered)
	if !keep || !present || value.node.underList || !ruleJSONEqual(output, delivered) {
		w.omitted = true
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
	case string:
		return live, !rule.blocked[live], false
	case map[string]any:
		out := make(map[string]any, len(live))
		changed := false
		for key, child := range live {
			intersection, keep, childChanged := rule.intersect(child, delivered)
			changed = changed || !keep || childChanged
			if keep {
				out[key] = intersection
			}
		}
		if changed {
			return out, true, true
		}
	case []any:
		out := make([]any, 0, len(live))
		changed := false
		for _, child := range live {
			intersection, keep, childChanged := rule.intersect(child, delivered)
			changed = changed || !keep || childChanged
			if keep {
				out = append(out, intersection)
			}
		}
		if changed {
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
		matched := len(node.object) == 0 && len(visible) == 0
		for key, value := range visible {
			old, existed := node.object[key]
			if !existed {
				old = struct{}{}
			}
			matched = matched || existed
			raw, present := current[key]
			if child, captured := live[key]; captured && present {
				if child, keep := rule.intersectEntry(child, value, raw, old, node, key, -1); keep {
					out[key] = child
				}
			} else if !existed && !present && !info.cut {
				if guarded, keep, _ := guardRuleStrings(value, func(text string) bool { return rule.blocked[text] }); keep {
					out[key] = guarded
				}
			}
		}
		return out, matched
	case []any:
		visible, ok := delivered.([]any)
		current := info.live.([]any)
		if !ok || len(current) != len(visible) || len(live) != len(visible) {
			return nil, false
		}
		out := make(intersectedRuleList, len(live))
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
		if _, text := old.(string); text && old == delivered {
			return delivered, true
		}
		guarded, keep, _ := guardRuleStrings(delivered, func(text string) bool { return rule.blocked[text] })
		return guarded, keep
	}
	if !ruleJSONEqual(live, delivered) {
		return nil, false
	}
	guarded, keep, _ := guardRuleStrings(live, func(text string) bool { return rule.blocked[text] })
	return guarded, keep
}

type handlerSlot struct {
	parent *handlerNode
	key    string
	index  int
}

func (rule *ruleWalk) blockedStrings() map[string]bool {
	record := rule.handler
	blocked := map[string]bool{}
	children := make(map[handlerSlot]*handlerNode, len(record.nodes))
	for _, node := range record.nodes {
		if node.parent != nil {
			children[handlerSlot{node.parent, node.key, node.index}] = node
		}
		for _, value := range node.object {
			addRuleString(blocked, value)
		}
		for _, value := range node.items {
			addRuleString(blocked, value)
		}
	}
	// A string delivered anywhere is allowed; past the record budget the rest stay blocked.
	remaining := maxWalkNodes
	var allow func(any, int)
	allow = func(value any, depth int) {
		remaining--
		if len(blocked) == 0 || remaining < 0 || depth >= maxWalkDepth {
			return
		}
		switch value := value.(type) {
		case string:
			delete(blocked, value)
		case map[string]any:
			for _, child := range value {
				allow(child, depth+1)
			}
		case []any:
			for _, child := range value {
				allow(child, depth+1)
			}
		}
	}
	allow(record.delivered, 0)
	collected := map[*handlerNode]bool{}
	var beneath func(*handlerNode)
	beneath = func(node *handlerNode) {
		if node == nil || collected[node] {
			return
		}
		collected[node] = true
		for key, value := range node.object {
			addRuleString(blocked, value)
			beneath(children[handlerSlot{node, key, -1}])
		}
		for index, value := range node.items {
			addRuleString(blocked, value)
			beneath(children[handlerSlot{node, "", index}])
		}
	}
	changed := func(old, current any, present bool, slot handlerSlot) {
		if text, ok := old.(string); ok {
			if now, same := current.(string); !present || !same || now != text {
				blocked[text] = true
			}
		} else if child := children[slot]; child != nil {
			if key, ok := ruleIdentity(reflect.ValueOf(current)); !present || !ok || record.nodes[ruleID(key)] != child {
				beneath(child)
			}
		}
	}
	compared := map[*handlerNode]bool{}
	for _, info := range rule.resolved {
		node := info.node
		if node == nil || compared[node] {
			continue
		}
		compared[node] = true
		switch live := info.live.(type) {
		case map[string]any:
			for key, old := range node.object {
				current, present := live[key]
				changed(old, current, present, handlerSlot{node, key, -1})
			}
		case []any:
			for index, old := range node.items {
				var current any
				present := index < len(live)
				if present {
					current = live[index]
				}
				changed(old, current, present, handlerSlot{node, "", index})
			}
		}
	}
	return blocked
}

func addRuleString(set map[string]bool, value any) {
	if text, ok := value.(string); ok {
		set[text] = true
	}
}

func guardRuleStrings(value any, blocked func(string) bool) (any, bool, bool) {
	return transformRuleValues(value, func(value any) (any, bool, bool, bool) {
		text, ok := value.(string)
		return value, !ok || !blocked(text), false, !ok
	})
}

func transformRuleValues(value any, transform func(any) (out any, keep, changed, descend bool)) (any, bool, bool) {
	value, keep, changed, descend := transform(value)
	if !keep || !descend {
		return value, keep, changed
	}
	switch value := value.(type) {
	case map[string]any:
		var out map[string]any
		for key, child := range value {
			guarded, keep, changed := transformRuleValues(child, transform)
			if !keep || changed {
				if out == nil {
					out = maps.Clone(value)
				}
				if keep {
					out[key] = guarded
				} else {
					delete(out, key)
				}
			}
		}
		if out != nil {
			return out, true, true
		}
	case []any:
		var out []any
		for index, child := range value {
			guarded, keep, changed := transformRuleValues(child, transform)
			if out == nil && (!keep || changed) {
				out = append(make([]any, 0, len(value)), value[:index]...)
			}
			if out != nil && keep {
				out = append(out, guarded)
			}
		}
		if out != nil {
			return out, true, true
		}
	}
	return value, true, changed
}

type ruleProjection struct {
	rule      *ruleWalk
	remaining int
	seed      maphash.Seed
	hashes    map[ruleObjectID]uint64
	selection bool
}

type ruleProjectionPrior struct {
	value     any
	selection bool
}

func (projection *ruleProjection) intersect(live, prior any) (any, bool) {
	if projection.remaining == 0 {
		return nil, false
	}
	projection.remaining--
	switch live := live.(type) {
	case map[string]any:
		previous, ok := prior.(map[string]any)
		if !ok || (live == nil) != (previous == nil) {
			return nil, false
		}
		out := make(map[string]any, min(len(live), len(previous)))
		for key, child := range live {
			if old, present := previous[key]; present {
				if child, keep := projection.intersect(child, old); keep {
					out[key] = child
				}
			}
		}
		return out, true
	case []any:
		previous, ok := prior.([]any)
		if !ok || (live == nil) != (previous == nil) {
			return nil, false
		}
		return projection.list(live, previous), true
	default:
		if projection.selection {
			return live, true
		}
		switch live.(type) {
		case nil, bool, string:
			return live, live == prior
		default:
			number := ruleJSONNumber(live)
			return live, number != "" && number == ruleJSONNumber(prior)
		}
	}
}

func (projection *ruleProjection) list(live, prior []any) []any {
	out := make([]any, 0, min(len(live), len(prior)))
	if len(live) == 0 || len(prior) == 0 || len(prior) > maxWalkNodes {
		return out
	}
	pairs, used := make([]int, len(live)), make([]bool, len(prior))
	identities := make(map[ruleObjectID][]int)
	for index, item := range prior {
		id := ruleContainerID(item)
		for _, snapshot := range projection.rule.payloadSnapshots() {
			if snapshot != nil {
				if source, ok := snapshot.origins[id]; ok {
					identities[source] = append(identities[source], index)
					break
				}
			}
		}
	}
	for index, item := range live {
		id := projection.rule.origins[ruleContainerID(item)]
		if slots, known := identities[id]; known {
			if len(slots) == 0 {
				pairs[index] = -1
			} else {
				pairs[index], used[slots[0]], identities[id] = slots[0]+1, true, slots[1:]
			}
		}
	}
	var equal map[uint64][]int
	budget := 2 * maxWalkNodes
	for index, item := range live {
		if pairs[index] != 0 {
			continue
		}
		if equal == nil {
			equal = make(map[uint64][]int)
			for slot, old := range prior {
				if !used[slot] {
					if hash, ok := projection.fingerprint(old, &budget); ok {
						equal[hash] = append(equal[hash], slot)
					}
				}
			}
		}
		if hash, ok := projection.fingerprint(item, &budget); ok {
			if slots := equal[hash]; len(slots) != 0 && ruleJSONEqual(item, prior[slots[0]]) {
				pairs[index], used[slots[0]], equal[hash] = slots[0]+1, true, slots[1:]
			}
		}
	}
	for index, item := range live {
		slot := pairs[index] - 1
		if pairs[index] == 0 && len(live) == len(prior) && !used[index] && ruleContainer(reflect.ValueOf(item)) {
			slot = index
		}
		if slot >= 0 {
			if child, keep := projection.intersect(item, prior[slot]); keep {
				out = append(out, child)
			}
		}
	}
	return out
}

func (projection *ruleProjection) fingerprint(value any, budget *int) (uint64, bool) {
	if *budget == 0 {
		return 0, false
	}
	*budget--
	id := ruleContainerID(value)
	if hash, ok := projection.hashes[id]; ok {
		return hash, true
	}
	var hash uint64
	switch value := value.(type) {
	case map[string]any:
		hash = 1
		for key, item := range value {
			child, ok := projection.fingerprint(item, budget)
			if !ok {
				return 0, false
			}
			hash ^= maphash.Comparable(projection.seed, [2]uint64{maphash.String(projection.seed, key), child})
		}
	case []any:
		hash = 2
		for _, item := range value {
			child, ok := projection.fingerprint(item, budget)
			if !ok {
				return 0, false
			}
			hash = maphash.Comparable(projection.seed, [2]uint64{hash, child})
		}
	case string:
		return maphash.String(projection.seed, value), true
	case nil, bool:
		return maphash.Comparable(projection.seed, value), true
	default:
		return maphash.Comparable(projection.seed, [2]string{"number", ruleJSONNumber(value)}), true
	}
	if id.address != 0 {
		if projection.hashes == nil {
			projection.hashes = make(map[ruleObjectID]uint64)
		}
		projection.hashes[id] = hash
	}
	return hash, true
}

func ruleJSONEqual(live, delivered any) bool {
	remaining := maxWalkNodes
	var equal func(any, any, int) bool
	equal = func(live, delivered any, depth int) bool {
		remaining--
		if remaining < 0 || depth >= maxWalkDepth {
			return false
		}
		switch value := live.(type) {
		case map[string]any:
			other, ok := delivered.(map[string]any)
			if !ok || (value == nil) != (other == nil) || len(value) != len(other) || len(value) > remaining {
				return false
			}
			for key, child := range value {
				if otherChild, present := other[key]; !present || !equal(child, otherChild, depth+1) {
					return false
				}
			}
		case []any:
			other, ok := delivered.([]any)
			if !ok || (value == nil) != (other == nil) || len(value) != len(other) || len(value) > remaining {
				return false
			}
			for index, child := range value {
				if !equal(child, other[index], depth+1) {
					return false
				}
			}
		case nil, bool, string:
			return reflect.DeepEqual(live, delivered)
		default:
			first, second := ruleJSONNumber(live), ruleJSONNumber(delivered)
			if first == second {
				return first != ""
			}
			left, right := ruleJSONDecimal(first), ruleJSONDecimal(second)
			return left != nil && right != nil && left.Cmp(right) == 0
		}
		return true
	}
	return equal(live, delivered, 0)
}

func ruleJSONDecimal(number string) *big.Rat {
	if len(number) == 0 || len(number) > 400 {
		return nil
	}
	if _, err := json.Marshal(json.Number(number)); err != nil {
		return nil
	}
	if exponent := strings.IndexAny(number, "eE"); exponent >= 0 {
		if _, err := strconv.ParseInt(number[exponent+1:], 10, 10); err != nil {
			return nil
		}
	}
	value, _ := new(big.Rat).SetString(number)
	return value
}

func ruleJSONNumber(value any) string {
	if number, ok := value.(json.Number); ok {
		return string(number)
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		value = rv.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		value = rv.Uint()
	case reflect.Float32:
		value = float32(rv.Float())
	case reflect.Float64:
		value = rv.Float()
	default:
		return ""
	}
	encoded, _ := json.Marshal(value)
	return string(encoded)
}
