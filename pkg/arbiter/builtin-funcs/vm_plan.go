package funcs

import (
	"fmt"

	"github.com/GuanceCloud/platypus/pkg/ast"
	"github.com/GuanceCloud/platypus/pkg/engine/runtimev2"
	"github.com/GuanceCloud/platypus/pkg/token"
	"github.com/GuanceCloud/platypus/pkg/vm"
)

type viewOnly struct{}

// PlanCalls keeps DQL results columnar when they cannot escape and
// arranges for Wave 1 expressions inside legacy calls to run on the VM.
// The AST belongs to this compilation and is immutable after lowering.
func PlanCalls(stmts ast.Stmts, fns map[string]*runtimev2.Fn, reg *vm.FunctionRegistry) (ast.Stmts, map[int]token.LnColPos) {
	var assignments map[int]token.LnColPos
	users := map[string]bool{}
	for _, stmt := range stmts {
		if stmt != nil && stmt.NodeType == ast.TypeFnDecl {
			users[stmt.FnDecl().Name] = true
		}
	}
	// Name collisions across scopes conservatively disable the optimization.
	unknownConsumer := fns["dql"] != standardFuncs["dql"] || users["dql"] || users["dql_series_first"] || users["dql_series_get"]
	var waveExpressions int
	var helpers ast.Stmts
	escape := map[string]bool{}
	candidates := map[*ast.CallExpr]string{}
	var walk func(...*ast.Node)
	block := func(b *ast.BlockStmt) {
		if b != nil {
			walk(b.Stmts...)
		}
	}
	isDQL := func(n *ast.Node) bool {
		return n != nil && n.NodeType == ast.TypeCallExpr && n.CallExpr().Name == "dql"
	}

	walk = func(nodes ...*ast.Node) {
		for _, n := range nodes {
			if n == nil {
				continue
			}
			switch n.NodeType {
			case ast.TypeIdentifier:
				escape[n.Identifier().Name] = true
			case ast.TypeIndexExpr:
				e := n.IndexExpr()
				if e.Obj != nil && !(len(e.Index) == 1 && e.Index[0].NodeType == ast.TypeStringLiteral && e.Index[0].StringLiteral().Val == "status_code") {
					escape[e.Obj.Name] = true
				}
				walk(e.Index...)
			case ast.TypeAssignmentExpr:
				e := n.AssignmentExpr()
				// Single-call assignment diagnostics in runtimev2 refer to the
				// assignment operator. Nested calls instead use GetRet errors.
				if reg != nil && len(e.RHS) == 1 && e.RHS[0].NodeType == ast.TypeCallExpr {
					if assignments == nil {
						assignments = map[int]token.LnColPos{}
					}
					assignments[int(e.RHS[0].StartPos().Pos)] = e.OpPos
				}
				if e.Op == ast.EQ && len(e.LHS) == 1 && e.LHS[0].NodeType == ast.TypeIdentifier && len(e.RHS) == 1 && isDQL(e.RHS[0]) {
					candidates[e.RHS[0].CallExpr()] = e.LHS[0].Identifier().Name
				} else {
					walk(e.LHS...)
				}
				walk(e.RHS...)
			case ast.TypeCallExpr:
				e := n.CallExpr()
				if users[e.Name] {
					waveExpressions++
					walk(e.Param...)
					continue
				}
				if fns[e.Name] != standardFuncs[e.Name] {
					unknownConsumer = true
				}
				before := waveExpressions
				for i, arg := range e.Param {
					series := i == 0
					if arg.NodeType == ast.TypeAssignmentExpr {
						a := arg.AssignmentExpr()
						if len(a.LHS) == 1 && len(a.RHS) == 1 {
							series = a.LHS[0].String() == "series"
							arg = a.RHS[0]
						}
					}
					if series && (e.Name == "dql_series_get" || e.Name == "dql_series_first") {
						if arg.NodeType == ast.TypeIdentifier {
							continue
						}
						if isDQL(arg) {
							candidates[arg.CallExpr()] = ""
						}
					}
					walk(arg)
				}
				if waveExpressions > before && reg != nil {
					if spec, ok := reg.Lookup(e.Name); ok && spec.RawInvoke != nil && fns[e.Name] == standardFuncs[e.Name] {
						helpers = append(helpers, bridgeHelper(n, e, len(helpers), len(fns[e.Name].Desc.Returns)))
					}
				}
			case ast.TypeQualifiedCallExpr:
				waveExpressions++
				unknownConsumer = true
				walk(n.QualifiedCallExpr().Param...)
			case ast.TypeListLiteral:
				walk(n.ListLiteral().List...)
			case ast.TypeMapLiteral:
				for _, kv := range n.MapLiteral().KeyValeList {
					walk(kv[0], kv[1])
				}
			case ast.TypeParenExpr:
				walk(n.ParenExpr().Param)
			case ast.TypeAttrExpr:
				e := n.AttrExpr()
				walk(e.Obj, e.Attr)
			case ast.TypeSubscriptExpr:
				waveExpressions++
				e := n.SubscriptExpr()
				walk(e.Obj, e.Index)
			case ast.TypeInExpr:
				e := n.InExpr()
				if e.Negated {
					waveExpressions++
				}
				walk(e.LHS, e.RHS)
			case ast.TypeArithmeticExpr:
				e := n.ArithmeticExpr()
				walk(e.LHS, e.RHS)
			case ast.TypeConditionalExpr:
				e := n.ConditionalExpr()
				walk(e.LHS, e.RHS)
			case ast.TypeUnaryExpr:
				walk(n.UnaryExpr().RHS)
			case ast.TypeSliceExpr:
				e := n.SliceExpr()
				walk(e.Obj, e.Start, e.End, e.Step)
			case ast.TypeBlockStmt:
				block(n.BlockStmt())
			case ast.TypeIfelseStmt:
				e := n.IfelseStmt()
				for _, branch := range e.IfList {
					walk(branch.Condition)
					block(branch.Block)
				}
				block(e.Else)
			case ast.TypeForStmt:
				e := n.ForStmt()
				walk(e.Init, e.Cond, e.Loop)
				block(e.Body)
			case ast.TypeForInStmt:
				e := n.ForInStmt()
				walk(e.Varb, e.ValVarb, e.Iter)
				block(e.Body)
			case ast.TypeFnDecl:
				e := n.FnDecl()
				for _, p := range e.Params {
					walk(p.Default)
				}
				block(e.Body)
			case ast.TypeReturnStmt:
				walk(n.ReturnStmt().Values...)
			case ast.TypeWhileStmt:
				e := n.WhileStmt()
				walk(e.Cond)
				block(e.Body)
			case ast.TypeNullCoalesceExpr:
				waveExpressions++
				e := n.NullCoalesceExpr()
				walk(e.LHS, e.RHS)
			case ast.TypeStringLiteral, ast.TypeIntegerLiteral, ast.TypeFloatLiteral, ast.TypeBoolLiteral, ast.TypeNilLiteral, ast.TypeBreakStmt, ast.TypeContinueStmt:
			default:
				unknownConsumer = true
			}
		}
	}
	walk(stmts...)
	if !unknownConsumer {
		for call, name := range candidates {
			if !escape[name] {
				call.PrivateData = viewOnly{}
			}
		}
	}
	return append(stmts, helpers...), assignments
}

// The runtimev2 bridge evaluates raw arguments using the legacy interpreter,
// which cannot call a user fn or evaluate ??, not in or a postfix subscript.
// Lower e.g. printf("%d", score(x)) to an internal fn with evaluated parameters
// whose body calls the original raw builtin. This also preserves lazy branches
// around the call and the scope of loop variables. NUL names are not script identifiers.
func bridgeHelper(node *ast.Node, call *ast.CallExpr, id, returns int) *ast.Node {
	pos := call.NamePos
	decl := &ast.FnDecl{Name: fmt.Sprintf("\x00bridge%d", id), NamePos: pos, FnPos: pos, Body: &ast.BlockStmt{}}
	outer := &ast.CallExpr{Name: decl.Name, NamePos: pos, LParen: call.LParen, RParen: call.RParen}
	for i, arg := range call.Param {
		name := fmt.Sprintf("\x00arg%d", i)
		decl.Params = append(decl.Params, &ast.FnParam{Name: name, NamePos: arg.StartPos()})
		param := ast.WrapIdentifier(&ast.Identifier{Name: name, Start: arg.StartPos()})
		if arg.NodeType == ast.TypeAssignmentExpr && len(arg.AssignmentExpr().RHS) == 1 {
			a := arg.AssignmentExpr()
			outer.Param = append(outer.Param, a.RHS[0])
			a.RHS[0] = param
		} else {
			outer.Param = append(outer.Param, arg)
			call.Param[i] = param
		}
	}
	inner := ast.WrapCallExpr(call)
	if returns == 0 {
		decl.Body.Stmts = ast.Stmts{inner}
	} else {
		names := make([]*ast.Node, returns)
		for i := range names {
			names[i] = ast.WrapIdentifier(&ast.Identifier{Name: fmt.Sprintf("\x00ret%d", i), Start: pos})
		}
		decl.Body.Stmts = ast.Stmts{
			ast.WrapAssignmentStmt(&ast.AssignmentExpr{LHS: names, RHS: []*ast.Node{inner}, Op: ast.EQ, OpPos: pos}),
			ast.WrapReturnStmt(&ast.ReturnStmt{Values: names, Start: pos}),
		}
	}
	*node = *ast.WrapCallExpr(outer)
	return ast.WrapFnDecl(decl)
}
