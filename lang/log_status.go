package lang

import (
	"strings"

	"github.com/GuanceCloud/pipeline-go/constants"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	plast "github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

type LogOption struct {
	MaxFieldValLen        int // deprecated
	DisableAddStatusField bool
	IgnoreStatus          []string
	ScriptMap             map[string]string
}

var statusMap = map[string]string{
	"f":        "emerg",
	"emerg":    "emerg",
	"a":        "alert",
	"alert":    "alert",
	"c":        "critical",
	"critical": "critical",
	"e":        "error",
	"error":    "error",
	"w":        "warning",
	"warn":     "warning",
	"warning":  "warning",
	"n":        "notice",
	"notice":   "notice",
	"i":        "info",
	"info":     "info",
	"d":        "debug",
	"trace":    "debug",
	"verbose":  "debug",
	"debug":    "debug",
	"o":        "OK",
	"s":        "OK",
	"ok":       "OK",
}

func normalizeStatus(status string) string {
	switch status {
	case "info", "error", "warning", "debug", "OK", "notice", "critical", "alert", "emerg", "unknown":
		return status
	case "":
		return constants.DefaultStatus
	case "INFO", "i", "I":
		return "info"
	case "ERROR", "e", "E":
		return "error"
	case "WARN", "warn", "WARNING", "w", "W":
		return "warning"
	case "DEBUG", "d", "D", "trace", "TRACE", "verbose", "VERBOSE":
		return "debug"
	case "ok", "Ok", "oK", "o", "O", "s", "S":
		return "OK"
	case "NOTICE", "n", "N":
		return "notice"
	case "CRITICAL", "c", "C":
		return "critical"
	case "ALERT", "a", "A":
		return "alert"
	case "EMERG", "f", "F":
		return "emerg"
	}

	status = strings.ToLower(status)

	if s, ok := statusMap[status]; ok {
		status = s
	} else if status == "" {
		status = constants.DefaultStatus
	}

	return status
}

func filterByStatus(stats string, filterRule []string) bool {
	for _, v := range filterRule {
		if strings.EqualFold(v, stats) {
			return true
		}
	}
	return false
}

func ProcLoggingStatus(plpt ptinput.PlInputPt, disable bool, ignore []string) {
	status := constants.DefaultStatus

	if pv, ok := plpt.(*ptinput.PointView); ok {
		if slot, hasSlot := pv.StatusSlot(); hasSlot {
			if v, exists := pv.GetSlotValue(slot); exists && v.Kind == vm.KindString {
				status = v.Str
			}
			if !disable {
				status = normalizeStatus(status)
				pv.SetSlotValue(slot, vm.StringValue(status), false)
			}
			if filterByStatus(status, ignore) {
				pv.MarkDrop(true)
			}
			return
		}
	}

	if fpt, ok := plpt.(ptinput.FastVMPoint); ok {
		if v, exists := fpt.GetVMValue(constants.FieldStatus); exists && v.Kind == vm.KindString {
			status = v.Str
		}
		if !disable {
			status = normalizeStatus(status)
			fpt.SetVMValue(constants.FieldStatus, vm.StringValue(status), false)
		}
		if filterByStatus(status, ignore) {
			plpt.MarkDrop(true)
		}
		return
	}

	if s, _, err := plpt.Get(constants.FieldStatus); err == nil {
		if s, ok := s.(string); ok {
			status = s
		}
	}

	if !disable {
		status = normalizeStatus(status)
		_ = plpt.Set(constants.FieldStatus, status, plast.String)
	}

	if filterByStatus(status, ignore) {
		plpt.MarkDrop(true)
	}
}
