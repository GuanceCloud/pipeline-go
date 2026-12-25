package trigger

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"sync"
)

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
		Result:        result,
		Status:        status,
		DimensionTags: tags,
		RelatedData:   maps.Clone(relatedData),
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
		result[i].RelatedData = maps.Clone(result[i].RelatedData)
		result[i].DimensionTags = maps.Clone(result[i].DimensionTags)
	}
	return result
}
