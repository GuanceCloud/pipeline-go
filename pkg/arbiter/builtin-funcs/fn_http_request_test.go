package funcs

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp"
	"github.com/GuanceCloud/pipeline-go/internal/arbiterhttp/testserver"
	"github.com/GuanceCloud/pipeline-go/pkg/arbiter/request"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
)

func mockHTTPResp(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"code":200, "message":"success"}`))
}

func TestHTTPRequest(t *testing.T) {
	cases := []ProgCase{}
	defer request.SetTransport(nil)

	cases = append(cases, cHTTPRequest.Progs...)
	for _, tc := range cases {
		replaceStr := tc.privateData["replace"].(string)
		var blockedCIDRs []string
		if v, ok := tc.privateData["blockedCIDRs"]; ok {
			blockedCIDRs = v.([]string)
		}

		request.SetTransport(request.NewFilteringDialer(request.NewHostFilter(
			blockedCIDRs,
			nil,
			nil,
			nil,
			100, time.Second*5,
		)))

		url := "http://127.0.0.1:80"
		if len(blockedCIDRs) == 0 {
			url = testserver.Serve(t, arbiterhttp.RequestTransport.Load(), http.HandlerFunc(mockHTTPResp))
		}
		tc.Script = strings.ReplaceAll(tc.Script, replaceStr, url)
		tc.Stdout = strings.ReplaceAll(tc.Stdout, replaceStr, url)
		runCase(t, tc, map[runtimev2.TaskP]any{
			PHTTPClient: request.NewHTTPClient(0),
		})
	}
}
