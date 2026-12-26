// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package funcs

import (
	"fmt"
	"strings"
	"sync"

	"github.com/DataDog/datadog-agent/pkg/obfuscate"
	"github.com/GuanceCloud/pipeline-go/ptinput"
	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

var sqlObfuscatorPool = sync.Pool{
	New: func() any {
		return obfuscate.NewObfuscator(obfuscate.Config{})
	},
}

func SQLCoverChecking(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if len(funcExpr.Param) != 1 {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"func %s expects 1 args", funcExpr.Name), funcExpr.NamePos)
	}
	if _, err := getKeyName(funcExpr.Param[0]); err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}
	return nil
}

func SQLCover(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if len(funcExpr.Param) != 1 {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"func %s expects 1 args", funcExpr.Name), funcExpr.NamePos)
	}

	key, err := getKeyName(funcExpr.Param[0])
	if err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.Param[0].StartPos())
	}

	cont, err := ctx.GetKeyConv2Str(key)
	if err != nil {
		l.Debugf("key `%v' not exist, ignored", key)
		return nil //nolint:nilerr
	}
	if len(cont) > maxSQLCoverInputBytes {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"sql_cover input exceeds max size %d bytes", maxSQLCoverInputBytes), funcExpr.NamePos)
	}

	Type := "sql"

	v, err := obfuscatedResource(Type, cont)
	if err != nil {
		l.Debug(err)
		return nil
	}
	_ = addKey2PtWithVal(ctx.InData(), key, v, ast.String, ptinput.KindPtDefault)

	return nil
}

func obfuscatedResource(typ, resource string) (string, error) {
	if typ != "sql" {
		return resource, nil
	}
	// ObfuscateSQLString mutates unexported sqlLiteralEscapes on Obfuscator
	// only when a retry succeeds after scanning a backslash escape. Keep
	// pooled instances strictly pristine by using a fresh Obfuscator whenever
	// the input contains a backslash.
	var o *obfuscate.Obfuscator
	if strings.IndexByte(resource, '\\') >= 0 {
		o = obfuscate.NewObfuscator(obfuscate.Config{})
	} else {
		o = sqlObfuscatorPool.Get().(*obfuscate.Obfuscator)
		defer sqlObfuscatorPool.Put(o)
	}
	oq, err := o.ObfuscateSQLString(resource)
	if err != nil {
		err = fmt.Errorf("error obfuscating stats group resource %q: %w", resource, err)
		return "", err
	}
	return oq.Query, nil
}
