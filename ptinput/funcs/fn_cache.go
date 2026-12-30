package funcs

import (
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtime"
	"github.com/GuanceCloud/platypus/pkg/errchain"
)

const maxCacheCloneDepth = 64

type cacheCloneKey struct {
	ptr    uintptr
	length int
	isMap  bool
}

// cloneCacheValue deep-copies mutable composite values (map[string]any, []any)
// so concurrent scripts sharing a PlCache never race on shared containers.
func cloneCacheValue(v any, dtype ast.DType) any {
	if dtype != ast.Map && dtype != ast.List {
		return v
	}
	return cloneCacheValueRec(v, 0, nil, false)
}

// cloneCacheValueForStore deep-copies containers AND detaches strings/map keys
// via strings.Clone so cached entries never pin large transient log buffers.
func cloneCacheValueForStore(v any, dtype ast.DType) any {
	if dtype == ast.String {
		if s, ok := v.(string); ok {
			return strings.Clone(s)
		}
		return v
	}
	if dtype != ast.Map && dtype != ast.List {
		return v
	}
	return cloneCacheValueRec(v, 0, nil, true)
}

func cloneCacheValueRec(v any, depth int, seen map[cacheCloneKey]any, detachStrings bool) any {
	switch c := v.(type) {
	case string:
		if detachStrings {
			return strings.Clone(c)
		}
		return c
	case map[string]any:
		if depth >= maxCacheCloneDepth {
			return nil
		}
		var key cacheCloneKey
		if ptr := reflect.ValueOf(c).Pointer(); ptr != 0 {
			key = cacheCloneKey{ptr: ptr, isMap: true}
			if seen != nil {
				if existing, ok := seen[key]; ok {
					return existing
				}
			}
		}
		out := make(map[string]any, len(c))
		if key.ptr != 0 {
			if seen == nil {
				seen = make(map[cacheCloneKey]any, 4)
			}
			seen[key] = out
		}
		for k, elem := range c {
			if detachStrings {
				k = strings.Clone(k)
			}
			out[k] = cloneCacheValueRec(elem, depth+1, seen, detachStrings)
		}
		return out
	case []any:
		if depth >= maxCacheCloneDepth {
			return nil
		}
		var key cacheCloneKey
		if len(c) > 0 {
			if ptr := reflect.ValueOf(c).Pointer(); ptr != 0 {
				key = cacheCloneKey{ptr: ptr, length: len(c)}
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
				seen = make(map[cacheCloneKey]any, 4)
			}
			seen[key] = out
		}
		for i, elem := range c {
			out[i] = cloneCacheValueRec(elem, depth+1, seen, detachStrings)
		}
		return out
	default:
		return v
	}
}

type cachedValue struct {
	val   any
	dtype ast.DType
}

func CacheGetChecking(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if len(funcExpr.Param) != 1 {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"func %s expects 1 arg", funcExpr.Name), funcExpr.NamePos)
	}
	return nil
}

func CacheGet(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if len(funcExpr.Param) != 1 {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"func %s expects 1 arg", funcExpr.Name), funcExpr.NamePos)
	}
	val, dtype, err := runtime.RunStmt(ctx, funcExpr.Param[0])
	if err != nil {
		return err
	}

	if dtype != ast.String {
		return runtime.NewRunError(ctx, "param data type expect string",
			funcExpr.Param[0].StartPos())
	}
	keyStr, ok := val.(string)
	if !ok {
		return runtime.NewRunError(ctx, "param data type expect string",
			funcExpr.Param[0].StartPos())
	}

	pt, errP := getPoint(ctx.InData())
	if errP != nil {
		ctx.Regs.ReturnAppend(nil, ast.Nil)
		return nil
	}

	c := pt.GetCache()
	if c == nil {
		ctx.Regs.ReturnAppend(nil, ast.Nil)
		return nil
	}

	v, exist, errG := c.Get(keyStr)
	if !exist || errG != nil {
		ctx.Regs.ReturnAppend(nil, ast.Nil)
		return nil
	}

	if cv, ok := v.(cachedValue); ok {
		ctx.Regs.ReturnAppend(cloneCacheValue(cv.val, cv.dtype), cv.dtype)
		return nil
	}

	vtype := getValDtype(v)
	if vtype == ast.Invalid {
		ctx.Regs.ReturnAppend(nil, ast.Nil)
		return nil
	}
	ctx.Regs.ReturnAppend(cloneCacheValue(v, vtype), vtype)

	return nil
}

func CacheSetChecking(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if err := normalizeFuncArgsDeprecated(funcExpr, []string{
		"key", "value", "exp",
	}, 2); err != nil {
		return runtime.NewRunError(ctx, err.Error(), funcExpr.NamePos)
	}

	return nil
}

func CacheSet(ctx *runtime.Task, funcExpr *ast.CallExpr) *errchain.PlError {
	if len(funcExpr.Param) < 2 {
		return runtime.NewRunError(ctx, "func cache_set expects at least 2 args", funcExpr.NamePos)
	}
	key, keyType, err := runtime.RunStmt(ctx, funcExpr.Param[0])
	if err != nil {
		return err
	}
	if keyType != ast.String {
		return runtime.NewRunError(ctx, "param data type expect string",
			funcExpr.Param[0].StartPos())
	}
	keyStr, ok := key.(string)
	if !ok {
		return runtime.NewRunError(ctx, "param data type expect string",
			funcExpr.Param[0].StartPos())
	}
	if len(keyStr) > maxCacheStringBytes {
		return runtime.NewRunError(ctx, fmt.Sprintf(
			"cache_set key exceeds max size %d bytes", maxCacheStringBytes), funcExpr.Param[0].StartPos())
	}

	value, valType, err := runtime.RunStmt(ctx, funcExpr.Param[1])
	if err != nil {
		return err
	}
	if errB := checkCompositeBounds(value, maxCacheCloneDepth, maxCacheCloneNodes, maxCacheStringBytes); errB != nil {
		return runtime.NewRunError(ctx, fmt.Sprintf("cache_set value invalid: %s", errB.Error()), funcExpr.Param[1].StartPos())
	}

	var expiration int64 = 100
	if len(funcExpr.Param) > 2 && funcExpr.Param[2] != nil {
		exp, expType, err := runtime.RunStmt(ctx, funcExpr.Param[2])
		if err != nil {
			return err
		}
		if expType != ast.Int {
			return runtime.NewRunError(ctx, "param data type expect int or nil",
				funcExpr.Param[2].StartPos())
		}
		expVal, ok := exp.(int64)
		if !ok {
			return runtime.NewRunError(ctx, "param data type expect int or nil",
				funcExpr.Param[2].StartPos())
		}
		expiration = expVal
	}
	if expiration > maxCacheExpirationSeconds {
		expiration = maxCacheExpirationSeconds
	}

	pt, errP := getPoint(ctx.InData())
	if errP != nil {
		return nil
	}

	c := pt.GetCache()
	if c == nil {
		return nil
	}
	_ = c.Set(strings.Clone(keyStr), cachedValue{val: cloneCacheValueForStore(value, valType), dtype: valType}, time.Second*time.Duration(expiration))

	return nil
}
