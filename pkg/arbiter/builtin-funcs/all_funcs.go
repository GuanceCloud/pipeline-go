package funcs

import (
	"embed"
	"fmt"
	"reflect"

	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/errchain"
	"github.com/GuanceCloud/platypus/pkg/token"
)

//go:embed docs
var FnDocs embed.FS

var Funcs = map[string]*runtimev2.Fn{
	FnAppendDesc.Name: {
		CallCheck: FnAppendCheck,
		Call:      FnAppend,
		Desc:      FnAppendDesc,
	},
	FnCallFuncDesc.Name: {
		CallCheck: FnCallFuncCheck,
		Call:      FnCallFunc,
		Desc:      FnCallFuncDesc,
	},
	FnCastDesc.Name: {
		CallCheck: FnCastCheck,
		Call:      FnCast,
		Desc:      FnCastDesc,
	},
	FnCIDRDesc.Name: {
		CallCheck: FnCIDRCheck,
		Call:      FnCIDR,
		Desc:      FnCIDRDesc,
	},
	FnDeleteDesc.Name: {
		CallCheck: FnDeleteCheck,
		Call:      FnDelete,
		Desc:      FnDeleteDesc,
	},
	FnDQLDesc.Name: {
		CallCheck: FnDQLCheck,
		Call:      FnDQL,
		Desc:      FnDQLDesc,
	},
	FnDQLSeriesGetDesc.Name: {
		CallCheck: FnDQLSeriesGetCheck,
		Call:      FnDQLSeriesGet,
		Desc:      FnDQLSeriesGetDesc,
	},
	FnDQLSeriesFirstDesc.Name: {
		CallCheck: FnDQLSeriesFirstCheck,
		Call:      FnDQLSeriesFirst,
		Desc:      FnDQLSeriesFirstDesc,
	},
	FnDQLTimerangeGetDesc.Name: {
		CallCheck: FnDQLTimerangeGetCheck,
		Call:      FnDQLTimerangeGet,
		Desc:      FnDQLTimerangeGetDesc,
	},
	FnB64DecDesc.Name: {
		CallCheck: FnB64DecCheck,
		Call:      FnB64Dec,
		Desc:      FnB64DecDesc,
	},
	FnB64EncDesc.Name: {
		CallCheck: FnB64EncCheck,
		Call:      FnB64Enc,
		Desc:      FnB64EncDesc,
	},
	FnExitDesc.Name: {
		CallCheck: FnExitCheck,
		Call:      FnExit,
		Desc:      FnExitDesc,
	},
	FnGeoIPDesc.Name: {
		CallCheck: FnGeoIPCheck,
		Call:      FnGeoIP,
		Desc:      FnGeoIPDesc,
	},
	FnGJSONDesc.Name: {
		CallCheck: FnGJSONCheck,
		Call:      FnGJSON,
		Desc:      FnGJSONDesc,
	},
	FnGrokDesc.Name: {
		CallCheck: FnGrokCheck,
		Call:      FnGrok,
		Desc:      FnGrokDesc,
	},
	FnHashDesc.Name: {
		CallCheck: FnHashCheck,
		Call:      FnHash,
		Desc:      FnHashDesc,
	},
	FnHTTPRequestDesc.Name: {
		CallCheck: FnHTTPRequestChecking,
		Call:      FnHTTPRequest,
		Desc:      FnHTTPRequestDesc,
	},
	FnLenDesc.Name: {
		CallCheck: FnLenCheck,
		Call:      FnLen,
		Desc:      FnLenDesc,
	},
	FnLoadJSONDesc.Name: {
		CallCheck: FnLoadJSONCheck,
		Call:      FnLoadJSON,
		Desc:      FnLoadJSONDesc,
	},
	FnDumpJSONDesc.Name: {
		CallCheck: FnDumpJSONCheck,
		Call:      FnDumpJSON,
		Desc:      FnDumpJSONDesc,
	},
	FnLowercaseDesc.Name: {
		CallCheck: FnLowercaseCheck,
		Call:      FnLowercase,
		Desc:      FnLowercaseDesc,
	},
	FnMatchDesc.Name: {
		CallCheck: FnMatchCheck,
		Call:      FnMatch,
		Desc:      FnMatchDesc,
	},
	FnParseDateDesc.Name: {
		CallCheck: FnParseDateCheck,
		Call:      FnParseDate,
		Desc:      FnParseDateDesc,
	},
	FnParseDurationDesc.Name: {
		CallCheck: FnParseDurationCheck,
		Call:      FnParseDuration,
		Desc:      FnParseDurationDesc,
	},
	FnParseIntDesc.Name: {
		CallCheck: FnParseIntCheck,
		Call:      FnParseInt,
		Desc:      FnParseIntDesc,
	},
	FnPushLogDesc.Name: {
		CallCheck: FnPushLogCheck,
		Call:      FnPushLog,
		Desc:      FnPushLogDesc,
	},
	FnFormatIntDesc.Name: {
		CallCheck: FnFormatIntChecking,
		Call:      FnFormatInt,
		Desc:      FnFormatIntDesc,
	},
	FnPrintfDesc.Name: {
		CallCheck: FnPrintfCheck,
		Call:      FnPrintf,
		Desc:      FnPrintfDesc,
	},
	FnReplaceDesc.Name: {
		CallCheck: FnReplaceCheck,
		Call:      FnReplace,
		Desc:      FnReplaceDesc,
	},
	FnSetoptDesc.Name: {
		CallCheck: FnSetoptCheck,
		Call:      FnSetopt,
		Desc:      *FnSetoptDesc,
	},
	FnSQLCoverDesc.Name: {
		CallCheck: FnSQLCoverCheck,
		Call:      FnSQLCover,
		Desc:      FnSQLCoverDesc,
	},
	FnStrFmtDesc.Name: {
		CallCheck: FnStrFmtCheck,
		Call:      FnStrFmt,
		Desc:      FnStrFmtDesc,
	},
	FnStrJoinDesc.Name: {
		CallCheck: FnStrJoinCheck,
		Call:      FnStrJoin,
		Desc:      FnStrJoinDesc,
	},
	FnStrSplitDesc.Name: {
		CallCheck: FnStrSplitCheck,
		Call:      FnStrSplit,
		Desc:      FnStrSplitDesc,
	},
	FnTimeNowDesc.Name: {
		CallCheck: FnTimeNowCheck,
		Call:      FnTimenow,
		Desc:      FnTimeNowDesc,
	},
	FnTriggerDesc.Name: {
		CallCheck: FnTriggerCheck,
		Call:      FnTrigger,
		Desc:      FnTriggerDesc,
	},
	FnTrimDesc.Name: {
		CallCheck: FnTrimCheck,
		Call:      FnTrim,
		Desc:      FnTrimDesc,
	},
	FnUppercaseDesc.Name: {
		CallCheck: FnUppercaseCheck,
		Call:      FnUppercase,
		Desc:      FnUppercaseDesc,
	},
	FnURLParseDesc.Name: {
		CallCheck: FnURLParseCheck,
		Call:      FnURLParse,
		Desc:      FnURLParseDesc,
	},
	FnURLDecodeDesc.Name: {
		CallCheck: FnURLDecodeCheck,
		Call:      FnURLDecode,
		Desc:      FnURLDecodeDesc,
	},
	FnUserAgentDesc.Name: {
		CallCheck: FnUserAgentCheck,
		Call:      FnUserAgent,
		Desc:      FnUserAgentDesc,
	},
	FnValidJSONDesc.Name: {
		CallCheck: FnValidJSONCheck,
		Call:      FnValidJSON,
		Desc:      FnValidJSONDesc,
	},
	FnValueTypeDesc.Name: {
		CallCheck: FnValueTypeCheck,
		Call:      FnValueType,
		Desc:      FnValueTypeDesc,
	},
	FnXMLDesc.Name: {
		CallCheck: FnXMLChecking,
		Call:      FnXML,
		Desc:      FnXMLDesc,
	},
}

// statefulFuncs holds the 10 profile-gated stateful/modeling/signal builtins
// (excluded from unprofiled Legacy Funcs).
var statefulFuncs = map[string]*runtimev2.Fn{
	FnExecContextDesc.Name: {
		CallCheck: FnExecContextCheck,
		Call:      FnExecContext,
		Desc:      FnExecContextDesc,
	},
	FnStateGetDesc.Name: {
		CallCheck: FnStateGetCheck,
		Call:      FnStateGet,
		Desc:      FnStateGetDesc,
	},
	FnStatePutDesc.Name: {
		CallCheck: FnStatePutCheck,
		Call:      FnStatePut,
		Desc:      FnStatePutDesc,
	},
	FnStateDelDesc.Name: {
		CallCheck: FnStateDelCheck,
		Call:      FnStateDel,
		Desc:      FnStateDelDesc,
	},
	FnWinSumDesc.Name: {
		CallCheck: FnWinSumCheck,
		Call:      FnWinSum,
		Desc:      FnWinSumDesc,
	},
	FnWinUniqDesc.Name: {
		CallCheck: FnWinUniqCheck,
		Call:      FnWinUniq,
		Desc:      FnWinUniqDesc,
	},
	FnModelEvalDesc.Name: {
		CallCheck: FnModelEvalCheck,
		Call:      FnModelEval,
		Desc:      FnModelEvalDesc,
	},
	FnModelEvalUpdateDesc.Name: {
		CallCheck: FnModelEvalUpdateCheck,
		Call:      FnModelEvalUpdate,
		Desc:      FnModelEvalUpdateDesc,
	},
	FnModelDriftDesc.Name: {
		CallCheck: FnModelDriftCheck,
		Call:      FnModelDrift,
		Desc:      FnModelDriftDesc,
	},
	FnSignalEmitDesc.Name: {
		CallCheck: FnSignalEmitCheck,
		Call:      FnSignalEmit,
		Desc:      FnSignalEmitDesc,
	},
}

// StatefulFnDescs provides read-only FnDesc metadata for the 10 stateful builtins.
var StatefulFnDescs = map[string]runtimev2.FnDesc{
	FnExecContextDesc.Name:     FnExecContextDesc,
	FnStateGetDesc.Name:        FnStateGetDesc,
	FnStatePutDesc.Name:        FnStatePutDesc,
	FnStateDelDesc.Name:        FnStateDelDesc,
	FnWinSumDesc.Name:          FnWinSumDesc,
	FnWinUniqDesc.Name:         FnWinUniqDesc,
	FnModelEvalDesc.Name:       FnModelEvalDesc,
	FnModelEvalUpdateDesc.Name: FnModelEvalUpdateDesc,
	FnModelDriftDesc.Name:      FnModelDriftDesc,
	FnSignalEmitDesc.Name:      FnSignalEmitDesc,
}

// StatefulFuncs returns a shallow map copy of the 10 stateful builtins
// (preserving pointer identity for VM registry/cache checks).
func StatefulFuncs() map[string]*runtimev2.Fn {
	out := make(map[string]*runtimev2.Fn, len(statefulFuncs))
	for k, v := range statefulFuncs {
		out[k] = v
	}
	return out
}

func RunFnPTypErr(ctx *runtimev2.Task, p *runtimev2.Param, pos token.LnColPos) *errchain.PlError {
	return runtimev2.NewRunError(ctx,
		fmt.Sprintf("parameter `%s` expected to be of type `%s`", p.Name, p.TypStr()), pos)
}

func isNilContextValue(v any) bool {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	}
	return false
}
