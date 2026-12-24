package trigger

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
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

	tags := map[string]string{}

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
	if v, ok := v.(string); ok {
		return v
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
