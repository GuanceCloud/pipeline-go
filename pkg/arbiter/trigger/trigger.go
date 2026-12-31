package trigger

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"strconv"
	"sync"
)

const (
	// DefaultMaxTriggers caps the number of trigger items retained per execution.
	DefaultMaxTriggers = 1000
	// DefaultMaxTriggerBytes caps the serialized payload size retained per execution (2 MiB).
	DefaultMaxTriggerBytes = 2 * 1024 * 1024
	maxTriggerDepth        = 64
	maxTriggerCloneDepth   = 64
)

type triggerCloneKey struct {
	ptr    uintptr
	length int
	kind   uint8 // 1=map[string]any, 2=[]any, 3=map[string]string
}

func cloneTriggerMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out, _ := cloneTriggerValue(m, 0, nil).(map[string]any)
	return out
}

func cloneTriggerValue(v any, depth int, seen map[triggerCloneKey]any) any {
	switch c := v.(type) {
	case map[string]any:
		if c == nil {
			return map[string]any(nil)
		}
		if depth >= maxTriggerCloneDepth {
			return nil
		}
		var key triggerCloneKey
		if ptr := reflect.ValueOf(c).Pointer(); ptr != 0 {
			key = triggerCloneKey{ptr: ptr, kind: 1}
			if seen != nil {
				if existing, ok := seen[key]; ok {
					return existing
				}
			}
		}
		out := make(map[string]any, len(c))
		if key.ptr != 0 {
			if seen == nil {
				seen = make(map[triggerCloneKey]any, 4)
			}
			seen[key] = out
		}
		for k, elem := range c {
			out[k] = cloneTriggerValue(elem, depth+1, seen)
		}
		return out
	case []any:
		if c == nil {
			return []any(nil)
		}
		if depth >= maxTriggerCloneDepth {
			return nil
		}
		var key triggerCloneKey
		if len(c) > 0 {
			if ptr := reflect.ValueOf(c).Pointer(); ptr != 0 {
				key = triggerCloneKey{ptr: ptr, length: len(c), kind: 2}
				if seen != nil {
					if existing, ok := seen[key]; ok {
						return existing
					}
				}
			}
		}
		out := make([]any, len(c))
		if key.ptr != 0 {
			if seen == nil {
				seen = make(map[triggerCloneKey]any, 4)
			}
			seen[key] = out
		}
		for i, elem := range c {
			out[i] = cloneTriggerValue(elem, depth+1, seen)
		}
		return out
	case map[string]string:
		if c == nil {
			return map[string]string(nil)
		}
		return maps.Clone(c)
	default:
		return v
	}
}

var (
	// ErrTriggerLimitExceeded indicates the trigger item count cap was reached.
	ErrTriggerLimitExceeded = errors.New("trigger item limit exceeded")
	// ErrTriggerBytesExceeded indicates the trigger byte budget cap was reached.
	ErrTriggerBytesExceeded = errors.New("trigger byte budget exceeded")
	// ErrTriggerInvalidPayload indicates the trigger payload is cyclic, too deep, or not JSON-serializable.
	ErrTriggerInvalidPayload = errors.New("trigger invalid payload")
)

type Data struct {
	Result             any               `json:"result"`
	Status             string            `json:"status"`
	DimensionTags      map[string]string `json:"dimension_tags"`
	RelatedData        map[string]any    `json:"related_data"`
	CheckWorkspaceUUID string            `json:"check_workspace_uuid"`
}

type Trigger struct {
	vals      []Data
	rwMutex   sync.RWMutex
	bounded   bool
	maxItems  int
	maxBytes  int
	usedBytes int
	dropped   int
}

// NewTr returns an unbounded legacy Trigger preserving original Trigger() semantics
// (no silent item/byte truncation or per-call JSON marshaling overhead).
// Callers wanting enforced caps should use NewTrWithLimits or TriggerChecked.
func NewTr() *Trigger {
	return &Trigger{}
}

// NewTrWithLimits returns a Trigger bounded by maxItems and maxBytes.
// Non-positive values fall back to DefaultMaxTriggers / DefaultMaxTriggerBytes.
func NewTrWithLimits(maxItems int, maxBytes int) *Trigger {
	if maxItems <= 0 {
		maxItems = DefaultMaxTriggers
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxTriggerBytes
	}
	return &Trigger{
		bounded:  true,
		maxItems: maxItems,
		maxBytes: maxBytes,
	}
}

func (tr *Trigger) effectiveLimits() (int, int) {
	maxItems := tr.maxItems
	if maxItems <= 0 {
		maxItems = DefaultMaxTriggers
	}
	maxBytes := tr.maxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxTriggerBytes
	}
	return maxItems, maxBytes
}

func (tr *Trigger) Trigger(result any, status string, dimTags, relatedData map[string]any, check_workspace_uuid string) {
	if tr.bounded {
		_ = tr.TriggerChecked(result, status, dimTags, relatedData, check_workspace_uuid)
		return
	}

	tr.rwMutex.Lock()
	defer tr.rwMutex.Unlock()

	tags := make(map[string]string, len(dimTags))
	for k, v := range dimTags {
		tags[k] = dimensionTagValueToString(v)
	}
	data := Data{
		Result:        cloneTriggerValue(result, 0, nil),
		Status:        status,
		DimensionTags: tags,
		RelatedData:   cloneTriggerMap(relatedData),
	}
	if check_workspace_uuid != "" {
		data.CheckWorkspaceUUID = check_workspace_uuid
	}
	tr.vals = append(tr.vals, data)
}

// BuildData deep-copies, strictly validates, and JSON-measures a trigger payload
// without mutating a Trigger container. Shared by TriggerChecked and DecisionSession.StageTrigger.
func BuildData(result any, status string, dimTags, relatedData map[string]any, checkWorkspaceUUID string) (Data, int, error) {
	resultCopy, err := deepCopyTriggerValue(result, 0, make(map[uintptr]bool))
	if err != nil {
		return Data{}, 0, fmt.Errorf("%w: result: %v", ErrTriggerInvalidPayload, err)
	}

	var relatedCopy map[string]any
	if relatedData != nil {
		relatedCopy, err = deepCopyTriggerMap(relatedData, 0, make(map[uintptr]bool))
		if err != nil {
			return Data{}, 0, fmt.Errorf("%w: related_data: %v", ErrTriggerInvalidPayload, err)
		}
	}

	tags := make(map[string]string, len(dimTags))
	for k, v := range dimTags {
		valCopy, verr := deepCopyTriggerValue(v, 0, make(map[uintptr]bool))
		if verr != nil {
			return Data{}, 0, fmt.Errorf("%w: dimension_tags[%q]: %v", ErrTriggerInvalidPayload, k, verr)
		}
		strVal, serr := dimensionTagValueToStringStrict(valCopy)
		if serr != nil {
			return Data{}, 0, fmt.Errorf("%w: dimension_tags[%q]: %v", ErrTriggerInvalidPayload, k, serr)
		}
		tags[k] = strVal
	}

	data := Data{
		Result:        resultCopy,
		Status:        status,
		DimensionTags: tags,
		RelatedData:   relatedCopy,
	}
	if checkWorkspaceUUID != "" {
		data.CheckWorkspaceUUID = checkWorkspaceUUID
	}

	encoded, err := json.Marshal(data)
	if err != nil {
		return Data{}, 0, fmt.Errorf("%w: %v", ErrTriggerInvalidPayload, err)
	}
	return data, len(encoded), nil
}

// TriggerChecked appends a deep-copied, JSON-validated trigger result if within
// item and byte caps, otherwise increments DroppedCount and returns an error.
func (tr *Trigger) TriggerChecked(result any, status string, dimTags, relatedData map[string]any, check_workspace_uuid string) error {
	tr.rwMutex.Lock()
	defer tr.rwMutex.Unlock()

	maxItems, maxBytes := tr.effectiveLimits()
	if len(tr.vals) >= maxItems {
		tr.dropped++
		return fmt.Errorf("%w: limit %d", ErrTriggerLimitExceeded, maxItems)
	}

	data, itemBytes, err := BuildData(result, status, dimTags, relatedData, check_workspace_uuid)
	if err != nil {
		tr.dropped++
		return err
	}
	if tr.usedBytes+itemBytes > maxBytes {
		tr.dropped++
		return fmt.Errorf("%w: used %d + item %d > limit %d", ErrTriggerBytesExceeded, tr.usedBytes, itemBytes, maxBytes)
	}

	tr.vals = append(tr.vals, data)
	tr.usedBytes += itemBytes
	return nil
}

// DroppedCount returns the number of triggers rejected due to item, byte, or payload errors.
func (tr *Trigger) DroppedCount() int {
	tr.rwMutex.RLock()
	defer tr.rwMutex.RUnlock()

	return tr.dropped
}

func dimensionTagValueToStringStrict(v any) (string, error) {
	switch x := v.(type) {
	case string:
		return x, nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case int:
		return strconv.Itoa(x), nil
	case float64:
		if x == 0 {
			if math.Signbit(x) {
				return "-0", nil
			}
			return "0", nil
		}
		abs := math.Abs(x)
		if !math.IsNaN(x) && !math.IsInf(x, 0) && abs >= 1e-6 && abs < 1e21 {
			return strconv.FormatFloat(x, 'f', -1, 64), nil
		}
	case bool:
		return strconv.FormatBool(x), nil
	case nil:
		return "null", nil
	}

	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func dimensionTagValueToString(v any) string {
	if s, err := dimensionTagValueToStringStrict(v); err == nil {
		return s
	}
	return fmt.Sprint(v)
}

func (tr *Trigger) Result() []Data {
	tr.rwMutex.RLock()
	defer tr.rwMutex.RUnlock()

	if tr.vals == nil {
		return nil
	}
	out := make([]Data, len(tr.vals))
	for i, d := range tr.vals {
		out[i] = cloneData(d)
	}
	return out
}

func cloneData(d Data) Data {
	return Data{
		Result:             cloneTriggerValue(d.Result, 0, nil),
		Status:             d.Status,
		DimensionTags:      maps.Clone(d.DimensionTags),
		RelatedData:        cloneTriggerMap(d.RelatedData),
		CheckWorkspaceUUID: d.CheckWorkspaceUUID,
	}
}

func deepCopyTriggerMap(in map[string]any, depth int, active map[uintptr]bool) (map[string]any, error) {
	if in == nil {
		return nil, nil
	}
	if depth > maxTriggerDepth {
		return nil, fmt.Errorf("max nesting depth (%d) exceeded", maxTriggerDepth)
	}
	ptr := reflect.ValueOf(in).Pointer()
	if ptr != 0 {
		if active[ptr] {
			return nil, errors.New("cyclic reference detected")
		}
		active[ptr] = true
		defer delete(active, ptr)
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		cv, err := deepCopyTriggerValue(v, depth+1, active)
		if err != nil {
			return nil, err
		}
		out[k] = cv
	}
	return out, nil
}

func deepCopyTriggerValue(v any, depth int, active map[uintptr]bool) (any, error) {
	if v == nil {
		return nil, nil
	}
	if depth > maxTriggerDepth {
		return nil, fmt.Errorf("max nesting depth (%d) exceeded", maxTriggerDepth)
	}
	switch tv := v.(type) {
	case bool, string,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64:
		return tv, nil
	case map[string]any:
		return deepCopyTriggerMap(tv, depth, active)
	case map[string]string:
		cp := make(map[string]string, len(tv))
		for k, val := range tv {
			cp[k] = val
		}
		return cp, nil
	case []any:
		ptr := reflect.ValueOf(tv).Pointer()
		if ptr != 0 && len(tv) > 0 {
			if active[ptr] {
				return nil, errors.New("cyclic reference detected")
			}
			active[ptr] = true
			defer delete(active, ptr)
		}
		cp := make([]any, len(tv))
		for i, elem := range tv {
			cv, err := deepCopyTriggerValue(elem, depth+1, active)
			if err != nil {
				return nil, err
			}
			cp[i] = cv
		}
		return cp, nil
	case []string:
		return append([]string(nil), tv...), nil
	case []byte:
		return append([]byte(nil), tv...), nil
	default:
		rv := reflect.ValueOf(v)
		switch rv.Kind() {
		case reflect.Map:
			if rv.IsNil() {
				return nil, nil
			}
			ptr := rv.Pointer()
			if ptr != 0 {
				if active[ptr] {
					return nil, errors.New("cyclic reference detected")
				}
				active[ptr] = true
				defer delete(active, ptr)
			}
			if rv.Type().Key().Kind() != reflect.String {
				return nil, fmt.Errorf("unsupported map key type %s", rv.Type().Key())
			}
			out := make(map[string]any, rv.Len())
			iter := rv.MapRange()
			for iter.Next() {
				cv, err := deepCopyTriggerValue(iter.Value().Interface(), depth+1, active)
				if err != nil {
					return nil, err
				}
				out[iter.Key().String()] = cv
			}
			return out, nil
		case reflect.Slice:
			if rv.IsNil() {
				return nil, nil
			}
			ptr := rv.Pointer()
			if ptr != 0 && rv.Len() > 0 {
				if active[ptr] {
					return nil, errors.New("cyclic reference detected")
				}
				active[ptr] = true
				defer delete(active, ptr)
			}
			out := make([]any, rv.Len())
			for i := 0; i < rv.Len(); i++ {
				cv, err := deepCopyTriggerValue(rv.Index(i).Interface(), depth+1, active)
				if err != nil {
					return nil, err
				}
				out[i] = cv
			}
			return out, nil
		case reflect.Func, reflect.Chan, reflect.UnsafePointer:
			return nil, fmt.Errorf("unsupported non-JSON type %T", v)
		default:
			if _, err := json.Marshal(v); err != nil {
				return nil, err
			}
			return v, nil
		}
	}
}
