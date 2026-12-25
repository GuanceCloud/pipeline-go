package dffunc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp"
)

var client = arbiterhttp.DFFunc

const ApiTmpl = "/api/v1/func/guance_siem__api.%s"

type DFCall interface {
	Call(name string, kwargs map[string]any) map[string]any
}

var _ DFCall = (*DFFunc)(nil)

type DFFunc struct {
	BaseURL string
}

func NewDFFunc(funcURL string) *DFFunc {
	return &DFFunc{
		BaseURL: funcURL,
	}
}

func (f *DFFunc) Call(name string, kwargs map[string]any) map[string]any {
	r := map[string]any{}
	if strings.Contains(name, "..") || strings.ContainsAny(name, "/\\%") {
		r["ok"] = false
		r["error"] = "invalid function name"
		return r
	}
	urlPath, err := url.JoinPath(f.BaseURL, fmt.Sprintf(ApiTmpl, url.PathEscape(name)))
	if err != nil {
		r["error"] = err.Error()
		return r
	}

	queryBody := map[string]any{
		"kwargs": kwargs,
	}
	b, err := json.Marshal(queryBody)
	if err != nil {
		r["error"] = err.Error()
		return r
	}

	req, err := http.NewRequest("POST", urlPath, bytes.NewBuffer(b))
	if err != nil {
		r["error"] = err.Error()
		return r
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		r["error"] = err.Error()
		return r
	}
	defer resp.Body.Close()

	buf, err := arbiterhttp.ReadBody(resp.Body)
	if err != nil {
		r["error"] = err.Error()
		return r
	}

	var body Body
	err = json.Unmarshal(buf, &body)
	if resp.StatusCode/100 != 2 || (err == nil && !body.Ok) {
		r["ok"] = false
		r["error"] = fmt.Sprintf("call function failed, api status code %d", resp.StatusCode)
		if err == nil {
			r["message"] = body.Message
			r["reason"] = body.Reason
			r["detail"] = map[string]any{
				"exception": body.Detail.Exeception,
			}
		}
		return r
	}
	if err != nil {
		r["error"] = err.Error()
		return r
	}

	r["ok"] = true
	r["message"] = ""
	r["reason"] = ""
	r["error"] = ""
	if v, ok := body.Data["result"]; ok {
		r["result"] = v
	}

	return r
}

type Body struct {
	Ok     bool    `json:"ok"`
	Error  float64 `json:"error"`
	Reason string  `json:"reason"`
	Detail struct {
		// Keep the exported Go field name for source compatibility.
		Exeception string `json:"exception"`
		Traceback  string `json:"traceback"`
	} `json:"detail"`

	Message string         `json:"message"`
	Data    map[string]any `json:"data"`
}
