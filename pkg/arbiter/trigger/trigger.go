package trigger

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"sync"
)

const maxTriggerCloneDepth = 64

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

type Data struct {
	Result             any               `json:"result"`
	Status             string            `json:"status"`
	DimensionTags      map[string]string `json:"dimension_tags"`
	RelatedData        map[string]any    `json:"related_data"`
	CheckWorkspaceUUID string            `json:"check_workspace_uuid"`
}

type Trigger struct {
	vals    []Data
	rwMutex sync.RWMutex
}

func NewTr() *Trigger {
	return &Trigger{}
}

func (tr *Trigger) Trigger(result any, status string, dimTags, relatedData map[string]any, check_workspace_uuid string) {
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

func dimensionTagValueToString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case float64:
		if x == 0 {
			if math.Signbit(x) {
				return "-0"
			}
			return "0"
		}
		abs := math.Abs(x)
		if !math.IsNaN(x) && !math.IsInf(x, 0) && abs >= 1e-6 && abs < 1e21 {
			return strconv.FormatFloat(x, 'f', -1, 64)
		}
	case bool:
		return strconv.FormatBool(x)
	case nil:
		return "null"
	}

	b, err := json.Marshal(v)
	if err == nil {
		return string(b)
	}
	return fmt.Sprint(v)
}

func (tr *Trigger) Result() []Data {
	tr.rwMutex.RLock()
	defer tr.rwMutex.RUnlock()

	result := slices.Clone(tr.vals)
	for i := range result {
		result[i].Result = cloneTriggerValue(result[i].Result, 0, nil)
		result[i].RelatedData = cloneTriggerMap(result[i].RelatedData)
		result[i].DimensionTags = maps.Clone(result[i].DimensionTags)
	}
	return result
}
