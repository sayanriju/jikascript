package checker

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"jikascript/internal/ast"
	"jikascript/internal/naming"
	"jikascript/targets/ch32fun"
)

type functionTypeInfo struct {
	ParamTypes []string
	ReturnType string
}

// Check validates the initial JikaScript subset with minimal semantic checks.
func Check(program *ast.Program) error {
	functionTypes, err := resolveFunctionTypes(program)
	if err != nil {
		return err
	}
	if err := validateFunctionReturnConsistency(program); err != nil {
		return err
	}
	scopeStack := []map[string]string{{}}
	taskNames := map[string]string{}
	functionReturns := map[string]string{}
	functionArity := inferFunctionArity(program)
	seenFunctions := map[string]struct{}{}
	for _, stmt := range program.Statements {
		decl, ok := stmt.(*ast.FunctionDecl)
		if !ok {
			continue
		}
		if _, exists := seenFunctions[decl.Name]; exists {
			return fmt.Errorf("%d:%d: error: function '%s' already declared", decl.Pos.Line, decl.Pos.Column, decl.Name)
		}
		seenFunctions[decl.Name] = struct{}{}
		if builtin(decl.Name) {
			return fmt.Errorf("%d:%d: error: cannot redeclare predefined name '%s'", decl.Pos.Line, decl.Pos.Column, decl.Name)
		}
		info := functionTypes[decl.Name]
		functionReturns[decl.Name] = info.ReturnType
		scopeStack[0][decl.Name] = encodeFunctionBinding(info.ReturnType, info.ParamTypes...)
		decl.ParamTypes = append([]string(nil), info.ParamTypes...)
		decl.ReturnType = info.ReturnType
	}
	for _, stmt := range program.Statements {
		if err := checkStmt(stmt, scopeStack, taskNames, 0, 0, functionReturns, functionArity, functionTypes); err != nil {
			return err
		}
	}
	return nil
}

// functionLike describes a named function declaration or an arrow function
// bound to a variable, so the type resolver can treat both uniformly.
type functionLike struct {
	Name   string
	Params []string
	Body   []ast.Stmt
	Pos    ast.Position
}

// functionLikeFromStmt returns the function-like shape of a statement. Arrow
// functions bound with let/const are treated as named functions for type
// resolution and code generation.
func functionLikeFromStmt(stmt ast.Stmt) (functionLike, bool) {
	switch node := stmt.(type) {
	case *ast.FunctionDecl:
		return functionLike{Name: node.Name, Params: node.Params, Body: node.Body, Pos: node.Pos}, true
	case *ast.VarDecl:
		if arrow, ok := node.Value.(*ast.ArrowFunctionExpr); ok {
			return functionLike{Name: node.Name, Params: arrow.Params, Body: arrow.Body, Pos: node.Pos}, true
		}
	case *ast.ConstDecl:
		if arrow, ok := node.Value.(*ast.ArrowFunctionExpr); ok {
			return functionLike{Name: node.Name, Params: arrow.Params, Body: arrow.Body, Pos: node.Pos}, true
		}
	}
	return functionLike{}, false
}

func resolveFunctionTypes(program *ast.Program) (map[string]functionTypeInfo, error) {
	infos := map[string]functionTypeInfo{}
	for _, stmt := range program.Statements {
		if fn, ok := functionLikeFromStmt(stmt); ok {
			infos[fn.Name] = functionTypeInfo{ParamTypes: make([]string, len(fn.Params))}
		}
	}
	for pass := 0; pass < len(infos)+2; pass++ {
		scope := topLevelBindings(program, infos)
		changed := false
		var resolveErr error
		for _, stmt := range program.Statements {
			walkStatementExpressions(stmt, func(expr ast.Expr) {
				call, ok := expr.(*ast.CallExpr)
				if !ok {
					return
				}
				ident, ok := call.Function.(*ast.Identifier)
				if !ok {
					return
				}
				info, exists := infos[ident.Name]
				if !exists {
					return
				}
				for i, arg := range call.Args {
					if i >= len(info.ParamTypes) {
						continue
					}
					if typ, ok := inferLiteralType(arg, []map[string]string{scope}); ok {
						if info.ParamTypes[i] == "" {
							info.ParamTypes[i] = typ
							changed = true
						} else if !typeCompatible(info.ParamTypes[i], typ) {
							resolveErr = fmt.Errorf("%d:%d: error: incompatible argument types for function '%s': parameter %d receives both %s and %s", call.Pos.Line, call.Pos.Column, ident.Name, i+1, info.ParamTypes[i], typ)
						}
					}
				}
				infos[ident.Name] = info
			})
		}
		if resolveErr != nil {
			return nil, resolveErr
		}
		for _, stmt := range program.Statements {
			fn, ok := functionLikeFromStmt(stmt)
			if !ok {
				continue
			}
			info := infos[fn.Name]
			functionScope := map[string]string{}
			for i, param := range fn.Params {
				if i < len(info.ParamTypes) && info.ParamTypes[i] != "" {
					functionScope[param] = bindingForType(info.ParamTypes[i])
				}
			}
			for i, param := range fn.Params {
				if info.ParamTypes[i] == "" {
					if typ := inferParameterUsage(fn.Body, param); typ != "" {
						info.ParamTypes[i] = typ
						functionScope[param] = bindingForType(typ)
						changed = true
					}
				}
			}
			stack := []map[string]string{scope, functionScope}
			returns := collectReturns(fn.Body)
			if len(returns) == 0 && info.ReturnType == "" {
				info.ReturnType = "void"
				changed = true
			}
			for _, ret := range returns {
				if ret.Value == nil {
					if info.ReturnType == "" {
						info.ReturnType = "void"
						changed = true
					}
					continue
				}
				typ, known := inferLiteralType(ret.Value, stack)
				if !known {
					if binary, ok := ret.Value.(*ast.BinaryExpr); ok && isNumericOperator(binary.Op) {
						left, leftOK := inferLiteralType(binary.Left, stack)
						right, rightOK := inferLiteralType(binary.Right, stack)
						if leftOK && rightOK && (!isNumericType(left) || !isNumericType(right)) {
							return nil, fmt.Errorf("%d:%d: error: operator '%s' requires numeric operands", binary.Pos.Line, binary.Pos.Column, binary.Op)
						}
					}
					continue
				}
				if info.ReturnType == "" {
					info.ReturnType = typ
					changed = true
				} else if !returnTypeCompatible(info.ReturnType, typ) {
					return nil, fmt.Errorf("%d:%d: error: inconsistent return type in function '%s': expected %s, got %s", ret.Pos.Line, ret.Pos.Column, fn.Name, info.ReturnType, typ)
				} else if isNumericType(info.ReturnType) && isNumericType(typ) {
					merged := mergeNumericType(info.ReturnType, typ)
					if merged != info.ReturnType {
						info.ReturnType = merged
						changed = true
					}
				}
			}
			infos[fn.Name] = info
		}
		if !changed {
			break
		}
	}
	for _, stmt := range program.Statements {
		fn, ok := functionLikeFromStmt(stmt)
		if !ok {
			continue
		}
		info := infos[fn.Name]
		for i, typ := range info.ParamTypes {
			if typ == "" {
				return nil, fmt.Errorf("%d:%d: error: cannot resolve type of parameter '%s' in function '%s'", fn.Pos.Line, fn.Pos.Column, fn.Params[i], fn.Name)
			}
		}
		if info.ReturnType == "" {
			return nil, fmt.Errorf("%d:%d: error: cannot resolve return type of function '%s'", fn.Pos.Line, fn.Pos.Column, fn.Name)
		}
	}
	return infos, nil
}

func topLevelBindings(program *ast.Program, infos map[string]functionTypeInfo) map[string]string {
	scope := map[string]string{}
	for name, info := range infos {
		scope[name] = encodeFunctionBinding(info.ReturnType, info.ParamTypes...)
	}
	for _, stmt := range program.Statements {
		var name, declared string
		var value ast.Expr
		switch node := stmt.(type) {
		case *ast.VarDecl:
			name, declared, value = node.Name, node.Type, node.Value
		case *ast.ConstDecl:
			name, declared, value = node.Name, node.Type, node.Value
		default:
			continue
		}
		if declared == "" {
			if typ, ok := inferLiteralType(value, []map[string]string{scope}); ok && !strings.Contains(typ, ":") {
				declared = typ
			}
		}
		if declared == "" {
			if _, ok := value.(*ast.ObjectLiteralExpr); ok {
				declared = objectTypeFromLiteral(value.(*ast.ObjectLiteralExpr), []map[string]string{scope})
			}
		}
		if declared != "" {
			if strings.Contains(declared, ":") {
				scope[name] = encodeObjectBinding("var", declared)
			} else {
				scope[name] = bindingForType(declared)
			}
		}
	}
	return scope
}

func bindingForType(typ string) string {
	if strings.Contains(typ, ":") {
		return encodeObjectBinding("param", typ)
	}
	return encodeScalarBinding("param", typ)
}

func encodeFunctionBinding(returnType string, paramTypes ...string) string {
	return "function-" + returnType + "|" + strings.Join(paramTypes, ",")
}

func functionReturnType(binding string) (string, bool) {
	if !strings.HasPrefix(binding, "function-") {
		return "", false
	}
	value := strings.TrimPrefix(binding, "function-")
	if separator := strings.IndexByte(value, '|'); separator >= 0 {
		value = value[:separator]
	}
	return value, true
}

func functionParamTypes(binding string) ([]string, bool) {
	if !strings.HasPrefix(binding, "function-") {
		return nil, false
	}
	value := strings.TrimPrefix(binding, "function-")
	separator := strings.IndexByte(value, '|')
	if separator < 0 || separator == len(value)-1 {
		return []string{}, true
	}
	return strings.Split(value[separator+1:], ","), true
}

func inferParameterUsage(stmts []ast.Stmt, name string) string {
	var result string
	var visitExpr func(ast.Expr, string)
	visitExpr = func(expr ast.Expr, context string) {
		switch node := expr.(type) {
		case *ast.Identifier:
			if node.Name == name && result == "" {
				if context == "condition" || context == "logical" {
					result = "boolean"
				} else if context == "numeric" {
					result = "int32"
				}
			}
		case *ast.BinaryExpr:
			if node.Op == "&&" || node.Op == "||" || isEqualityOp(node.Op) {
				visitExpr(node.Left, "logical")
				visitExpr(node.Right, "logical")
			} else {
				visitExpr(node.Left, "numeric")
				visitExpr(node.Right, "numeric")
			}
		case *ast.ConditionalExpr:
			visitExpr(node.Cond, "logical")
			visitExpr(node.Then, context)
			visitExpr(node.Else, context)
		case *ast.UnaryExpr:
			visitExpr(node.Expr, "numeric")
		case *ast.CallExpr:
			for _, arg := range node.Args {
				visitExpr(arg, "")
			}
		case *ast.SelectorExpr:
			visitExpr(node.Object, "")
		}
	}
	var visitStmt func(ast.Stmt)
	visitStmt = func(stmt ast.Stmt) {
		switch node := stmt.(type) {
		case *ast.IfStmt:
			visitExpr(node.Cond, "condition")
			for _, s := range node.Then {
				visitStmt(s)
			}
			for _, s := range node.Else {
				visitStmt(s)
			}
		case *ast.WhileStmt:
			visitExpr(node.Cond, "condition")
			for _, s := range node.Body {
				visitStmt(s)
			}
		case *ast.DoWhileStmt:
			for _, s := range node.Body {
				visitStmt(s)
			}
			visitExpr(node.Cond, "condition")
		case *ast.ForStmt:
			if node.Init != nil {
				visitStmt(node.Init)
			}
			visitExpr(node.Cond, "condition")
			visitExpr(node.Post, "")
			for _, s := range node.Body {
				visitStmt(s)
			}
		case *ast.SwitchStmt:
			visitExpr(node.Expr, "")
			for _, c := range node.Cases {
				for _, s := range c.Body {
					visitStmt(s)
				}
			}
		case *ast.ReturnStmt:
			visitExpr(node.Value, "")
		case *ast.ExprStmt:
			visitExpr(node.Expr, "")
		case *ast.VarDecl:
			visitExpr(node.Value, "")
		case *ast.ConstDecl:
			visitExpr(node.Value, "")
		case *ast.AssignStmt:
			visitExpr(node.Value, "")
		case *ast.BlockStmt:
			for _, s := range node.Statements {
				visitStmt(s)
			}
		}
	}
	for _, stmt := range stmts {
		visitStmt(stmt)
	}
	return result
}

func walkStatementExpressions(stmt ast.Stmt, visit func(ast.Expr)) {
	var walkStmt func(ast.Stmt)
	var walkExpr func(ast.Expr)
	walkExpr = func(expr ast.Expr) {
		if expr == nil {
			return
		}
		visit(expr)
		switch node := expr.(type) {
		case *ast.CallExpr:
			walkExpr(node.Function)
			for _, arg := range node.Args {
				walkExpr(arg)
			}
		case *ast.SelectorExpr:
			walkExpr(node.Object)
		case *ast.IndexExpr:
			walkExpr(node.Object)
			walkExpr(node.Index)
		case *ast.BinaryExpr:
			walkExpr(node.Left)
			walkExpr(node.Right)
		case *ast.ConditionalExpr:
			walkExpr(node.Cond)
			walkExpr(node.Then)
			walkExpr(node.Else)
		case *ast.UnaryExpr:
			walkExpr(node.Expr)
		case *ast.ArrayLiteralExpr:
			for _, elem := range node.Elements {
				walkExpr(elem)
			}
		case *ast.ObjectLiteralExpr:
			for _, prop := range node.Properties {
				walkExpr(prop.Value)
			}
		case *ast.ArrowFunctionExpr:
			for _, body := range node.Body {
				walkStmt(body)
			}
		}
	}
	walkStmt = func(node ast.Stmt) {
		switch s := node.(type) {
		case *ast.VarDecl:
			walkExpr(s.Value)
		case *ast.ConstDecl:
			walkExpr(s.Value)
		case *ast.FunctionDecl:
			for _, body := range s.Body {
				walkStmt(body)
			}
		case *ast.ReturnStmt:
			walkExpr(s.Value)
		case *ast.ExprStmt:
			walkExpr(s.Expr)
		case *ast.AssignStmt:
			walkExpr(s.Value)
		case *ast.IfStmt:
			walkExpr(s.Cond)
			for _, b := range s.Then {
				walkStmt(b)
			}
			for _, b := range s.Else {
				walkStmt(b)
			}
		case *ast.WhileStmt:
			walkExpr(s.Cond)
			for _, b := range s.Body {
				walkStmt(b)
			}
		case *ast.DoWhileStmt:
			for _, b := range s.Body {
				walkStmt(b)
			}
			walkExpr(s.Cond)
		case *ast.ForStmt:
			walkStmt(s.Init)
			walkExpr(s.Cond)
			walkExpr(s.Post)
			for _, b := range s.Body {
				walkStmt(b)
			}
		case *ast.SwitchStmt:
			walkExpr(s.Expr)
			for _, c := range s.Cases {
				walkExpr(c.Value)
				for _, b := range c.Body {
					walkStmt(b)
				}
			}
		case *ast.TaskDecl:
			walkExpr(s.Interval)
			walkExpr(s.Callback)
		case *ast.BlockStmt:
			for _, b := range s.Statements {
				walkStmt(b)
			}
		}
	}
	walkStmt(stmt)
}

func validateFunctionReturnConsistency(program *ast.Program) error {
	for _, stmt := range program.Statements {
		fn, ok := functionLikeFromStmt(stmt)
		if !ok {
			continue
		}
		returns := collectReturns(fn.Body)
		seenBare := false
		var expectedType string
		for _, ret := range returns {
			if ret.Value == nil {
				seenBare = true
				continue
			}
			if seenBare {
				return fmt.Errorf("%d:%d: error: function '%s' mixes bare and value returns", ret.Pos.Line, ret.Pos.Column, fn.Name)
			}
			actualType, known := inferLiteralType(ret.Value, nil)
			if !known {
				continue
			}
			if expectedType == "" {
				expectedType = actualType
				continue
			}
			if !returnTypeCompatible(expectedType, actualType) {
				return fmt.Errorf("%d:%d: error: inconsistent return type in function '%s': expected %s, got %s", ret.Pos.Line, ret.Pos.Column, fn.Name, expectedType, actualType)
			}
			if isNumericType(expectedType) && isNumericType(actualType) {
				expectedType = mergeNumericType(expectedType, actualType)
			}
		}
		if seenBare {
			for _, ret := range returns {
				if ret.Value != nil {
					return fmt.Errorf("%d:%d: error: function '%s' mixes bare and value returns", ret.Pos.Line, ret.Pos.Column, fn.Name)
				}
			}
		}
	}
	return nil
}

func collectReturns(stmts []ast.Stmt) []*ast.ReturnStmt {
	out := make([]*ast.ReturnStmt, 0)
	var walk func(ast.Stmt)
	walk = func(stmt ast.Stmt) {
		switch node := stmt.(type) {
		case *ast.ReturnStmt:
			out = append(out, node)
		case *ast.IfStmt:
			for _, s := range node.Then {
				walk(s)
			}
			for _, s := range node.Else {
				walk(s)
			}
		case *ast.WhileStmt:
			for _, s := range node.Body {
				walk(s)
			}
		case *ast.DoWhileStmt:
			for _, s := range node.Body {
				walk(s)
			}
		case *ast.ForStmt:
			for _, s := range node.Body {
				walk(s)
			}
		case *ast.SwitchStmt:
			for _, c := range node.Cases {
				for _, s := range c.Body {
					walk(s)
				}
			}
		case *ast.BlockStmt:
			for _, s := range node.Statements {
				walk(s)
			}
		case *ast.TaskDecl:
			// Callback return statements are scoped to the callback, not enclosing function.
			return
		}
	}
	for _, stmt := range stmts {
		walk(stmt)
	}
	return out
}

// pushScope appends a fresh lexical scope. It copies the existing stack so
// callers never mutate a backing array shared with an outer frame.
func pushScope(scopeStack []map[string]string) []map[string]string {
	stack := make([]map[string]string, 0, len(scopeStack)+1)
	stack = append(stack, scopeStack...)
	return append(stack, map[string]string{})
}

// checkBlock checks each statement of a block body inside a new lexical scope.
func checkBlock(body []ast.Stmt, scopeStack []map[string]string, taskNames map[string]string, loopDepth int, switchDepth int, functionReturns map[string]string, functionArity map[string]int, functionTypes map[string]functionTypeInfo) error {
	inner := pushScope(scopeStack)
	for _, s := range body {
		if err := checkStmt(s, inner, taskNames, loopDepth, switchDepth, functionReturns, functionArity, functionTypes); err != nil {
			return err
		}
	}
	return nil
}

// checkArrowBinding registers an arrow function bound to a variable and checks
// its body in a fresh scope. It reports whether the value was an arrow
// function, so the caller can skip scalar binding classification.
func checkArrowBinding(name string, value ast.Expr, scopeStack []map[string]string, taskNames map[string]string, loopDepth int, switchDepth int, functionReturns map[string]string, functionArity map[string]int, functionTypes map[string]functionTypeInfo) (bool, error) {
	arrow, ok := value.(*ast.ArrowFunctionExpr)
	if !ok {
		return false, nil
	}
	info := functionTypes[name]
	scopeStack[len(scopeStack)-1][name] = encodeFunctionBinding(info.ReturnType, info.ParamTypes...)
	functionReturns[name] = info.ReturnType
	arrow.ParamTypes = append([]string(nil), info.ParamTypes...)
	arrow.ReturnType = info.ReturnType
	funcScope := map[string]string{}
	for i, param := range arrow.Params {
		paramType := "int32"
		if i < len(info.ParamTypes) {
			paramType = info.ParamTypes[i]
		}
		funcScope[param] = bindingForType(paramType)
	}
	stack := make([]map[string]string, 0, len(scopeStack)+1)
	stack = append(stack, scopeStack...)
	stack = append(stack, funcScope)
	for _, s := range arrow.Body {
		if err := checkStmt(s, stack, taskNames, loopDepth, switchDepth, functionReturns, functionArity, functionTypes); err != nil {
			return true, err
		}
	}
	return true, nil
}

func checkStmt(stmt ast.Stmt, scopeStack []map[string]string, taskNames map[string]string, loopDepth int, switchDepth int, functionReturns map[string]string, functionArity map[string]int, functionTypes map[string]functionTypeInfo) error {
	current := scopeStack[len(scopeStack)-1]
	switch node := stmt.(type) {
	case *ast.VarDecl:
		if _, ok := current[node.Name]; ok {
			return fmt.Errorf("%d:%d: error: variable '%s' already declared in this scope", node.Pos.Line, node.Pos.Column, node.Name)
		}
		if builtin(node.Name) {
			return fmt.Errorf("%d:%d: error: cannot redeclare predefined name '%s'", node.Pos.Line, node.Pos.Column, node.Name)
		}
		if handled, err := checkArrowBinding(node.Name, node.Value, scopeStack, taskNames, loopDepth, switchDepth, functionReturns, functionArity, functionTypes); handled {
			return err
		}
		bindingKind, err := classifyBinding("var", node.Type, node.ArrayCapacity, node.Value, scopeStack, functionReturns)
		if err != nil {
			return fmt.Errorf("%d:%d: error: %w", node.Pos.Line, node.Pos.Column, err)
		}
		if isArrayBinding(bindingKind) && len(scopeStack) > 1 {
			return fmt.Errorf("%d:%d: error: array declarations are only supported at top-level scope", node.Pos.Line, node.Pos.Column)
		}
		if isArrayBinding(bindingKind) {
			// For arrays, ResolvedType carries the element type so code
			// generation can emit the correct C element type for inferred
			// arrays (string, float, boolean, or record elements).
			node.ResolvedType = arrayElemType(bindingKind)
		} else if resolvedType, ok := scalarBindingType(bindingKind); ok {
			node.ResolvedType = resolvedType
		} else if isObjectBinding(bindingKind) {
			node.ResolvedType = objectShape(bindingKind)
		}
		current[node.Name] = bindingKind
		if node.Value != nil {
			if err := checkExpr(node.Value, scopeStack, functionArity); err != nil {
				return err
			}
		}
	case *ast.ConstDecl:
		if _, ok := current[node.Name]; ok {
			return fmt.Errorf("%d:%d: error: constant '%s' already declared in this scope", node.Pos.Line, node.Pos.Column, node.Name)
		}
		if builtin(node.Name) {
			return fmt.Errorf("%d:%d: error: cannot redeclare predefined name '%s'", node.Pos.Line, node.Pos.Column, node.Name)
		}
		if handled, err := checkArrowBinding(node.Name, node.Value, scopeStack, taskNames, loopDepth, switchDepth, functionReturns, functionArity, functionTypes); handled {
			return err
		}
		bindingKind, err := classifyBinding("const", node.Type, node.ArrayCapacity, node.Value, scopeStack, functionReturns)
		if err != nil {
			return fmt.Errorf("%d:%d: error: %w", node.Pos.Line, node.Pos.Column, err)
		}
		if isArrayBinding(bindingKind) && len(scopeStack) > 1 {
			return fmt.Errorf("%d:%d: error: array declarations are only supported at top-level scope", node.Pos.Line, node.Pos.Column)
		}
		if isArrayBinding(bindingKind) {
			// For arrays, ResolvedType carries the element type so code
			// generation can emit the correct C element type for inferred
			// arrays (string, float, boolean, or record elements).
			node.ResolvedType = arrayElemType(bindingKind)
		} else if resolvedType, ok := scalarBindingType(bindingKind); ok {
			node.ResolvedType = resolvedType
		} else if isObjectBinding(bindingKind) {
			node.ResolvedType = objectShape(bindingKind)
		}
		current[node.Name] = bindingKind
		if node.Value != nil {
			if err := checkExpr(node.Value, scopeStack, functionArity); err != nil {
				return err
			}
		}
	case *ast.FunctionDecl:
		if builtin(node.Name) {
			return fmt.Errorf("%d:%d: error: cannot redeclare predefined name '%s'", node.Pos.Line, node.Pos.Column, node.Name)
		}
		if existing, ok := current[node.Name]; ok && !strings.HasPrefix(existing, "function-") {
			return fmt.Errorf("%d:%d: error: function '%s' already declared", node.Pos.Line, node.Pos.Column, node.Name)
		}
		current[node.Name] = encodeFunctionBinding(node.ReturnType, node.ParamTypes...)
		funcScope := map[string]string{}
		for i, param := range node.Params {
			if _, exists := funcScope[param]; exists {
				return fmt.Errorf("%d:%d: error: parameter '%s' already declared", node.Pos.Line, node.Pos.Column, param)
			}
			paramType := "int32"
			if i < len(node.ParamTypes) {
				paramType = node.ParamTypes[i]
			}
			funcScope[param] = bindingForType(paramType)
		}
		stack := make([]map[string]string, 0, len(scopeStack)+1)
		stack = append(stack, scopeStack...)
		stack = append(stack, funcScope)
		for _, s := range node.Body {
			if err := checkStmt(s, stack, taskNames, loopDepth, switchDepth, functionReturns, functionArity, functionTypes); err != nil {
				return err
			}
		}
	case *ast.IfStmt:
		if err := checkExpr(node.Cond, scopeStack, functionArity); err != nil {
			return err
		}
		if err := checkValueExpression(node.Cond, scopeStack, node.Pos); err != nil {
			return err
		}
		if err := checkBlock(node.Then, scopeStack, taskNames, loopDepth, switchDepth, functionReturns, functionArity, functionTypes); err != nil {
			return err
		}
		if err := checkBlock(node.Else, scopeStack, taskNames, loopDepth, switchDepth, functionReturns, functionArity, functionTypes); err != nil {
			return err
		}
	case *ast.WhileStmt:
		if err := checkExpr(node.Cond, scopeStack, functionArity); err != nil {
			return err
		}
		if err := checkValueExpression(node.Cond, scopeStack, node.Pos); err != nil {
			return err
		}
		if err := checkBlock(node.Body, scopeStack, taskNames, loopDepth+1, switchDepth, functionReturns, functionArity, functionTypes); err != nil {
			return err
		}
	case *ast.DoWhileStmt:
		if err := checkBlock(node.Body, scopeStack, taskNames, loopDepth+1, switchDepth, functionReturns, functionArity, functionTypes); err != nil {
			return err
		}
		if err := checkExpr(node.Cond, scopeStack, functionArity); err != nil {
			return err
		}
		if err := checkValueExpression(node.Cond, scopeStack, node.Pos); err != nil {
			return err
		}
	case *ast.ForStmt:
		inner := pushScope(scopeStack)
		if node.Init != nil {
			if err := checkStmt(node.Init, inner, taskNames, loopDepth+1, switchDepth, functionReturns, functionArity, functionTypes); err != nil {
				return err
			}
		}
		if node.Cond != nil {
			if err := checkExpr(node.Cond, inner, functionArity); err != nil {
				return err
			}
			if err := checkValueExpression(node.Cond, inner, node.Pos); err != nil {
				return err
			}
		}
		for _, s := range node.Body {
			if err := checkStmt(s, inner, taskNames, loopDepth+1, switchDepth, functionReturns, functionArity, functionTypes); err != nil {
				return err
			}
		}
		if node.Post != nil {
			if err := checkExpr(node.Post, inner, functionArity); err != nil {
				return err
			}
		}
	case *ast.TaskDecl:
		key := naming.NormalizeIdentifier(node.Name)
		if existing, ok := taskNames[key]; ok {
			return fmt.Errorf("%d:%d: error: duplicate task name '%s' (collides with task '%s' after C identifier normalization)", node.Pos.Line, node.Pos.Column, node.Name, existing)
		}
		taskNames[key] = node.Name
		if err := checkExpr(node.Interval, scopeStack, functionArity); err != nil {
			return err
		}
		if err := rejectNonScalarValue(node.Interval, scopeStack); err != nil {
			return err
		}
		if err := checkTaskInterval(node.Interval, node.Pos); err != nil {
			return err
		}
		if node.Callback != nil {
			if len(node.Callback.Params) != 0 {
				return fmt.Errorf("%d:%d: error: task callback must not declare parameters", node.Callback.Pos.Line, node.Callback.Pos.Column)
			}
			callbackScope := map[string]string{}
			for _, param := range node.Callback.Params {
				callbackScope[param] = "callback-param"
			}
			stack := make([]map[string]string, 0, len(scopeStack)+1)
			stack = append(stack, scopeStack...)
			stack = append(stack, callbackScope)
			for _, s := range node.Callback.Body {
				if err := checkStmt(s, stack, taskNames, loopDepth, switchDepth, functionReturns, functionArity, functionTypes); err != nil {
					return err
				}
			}
		}
	case *ast.SwitchStmt:
		if err := checkExpr(node.Expr, scopeStack, functionArity); err != nil {
			return err
		}
		if err := rejectNonScalarValue(node.Expr, scopeStack); err != nil {
			return err
		}
		for _, c := range node.Cases {
			if c.Value != nil {
				if err := checkExpr(c.Value, scopeStack, functionArity); err != nil {
					return err
				}
				if err := rejectNonScalarValue(c.Value, scopeStack); err != nil {
					return err
				}
			}
			if err := checkBlock(c.Body, scopeStack, taskNames, loopDepth, switchDepth+1, functionReturns, functionArity, functionTypes); err != nil {
				return err
			}
		}
	case *ast.BreakStmt:
		if loopDepth == 0 && switchDepth == 0 {
			return fmt.Errorf("%d:%d: error: break is only valid inside loops or switch", node.Pos.Line, node.Pos.Column)
		}
	case *ast.ContinueStmt:
		if loopDepth == 0 {
			return fmt.Errorf("%d:%d: error: continue is only valid inside loops", node.Pos.Line, node.Pos.Column)
		}
	case *ast.BlockStmt:
		return checkBlock(node.Statements, scopeStack, taskNames, loopDepth, switchDepth, functionReturns, functionArity, functionTypes)
	case *ast.ReturnStmt:
		if node.Value != nil {
			if err := checkValueExpression(node.Value, scopeStack, node.Pos); err != nil {
				return err
			}
			return checkExpr(node.Value, scopeStack, functionArity)
		}
	case *ast.ExprStmt:
		return checkExpr(node.Expr, scopeStack, functionArity)
	case *ast.AssignStmt:
		binding, ok := lookup(scopeStack, node.Target)
		if !ok {
			return fmt.Errorf("%d:%d: error: undefined variable '%s'", node.Pos.Line, node.Pos.Column, node.Target)
		}
		if isConstBinding(scopeStack, node.Target) {
			return fmt.Errorf("%d:%d: error: cannot assign to constant variable '%s'", node.Pos.Line, node.Pos.Column, node.Target)
		}
		if err := checkExpr(node.Value, scopeStack, functionArity); err != nil {
			return err
		}
		if err := checkValueExpression(node.Value, scopeStack, node.Pos); err != nil {
			return err
		}
		expectedType, typed := scalarBindingType(binding)
		actualType, known := inferLiteralType(node.Value, scopeStack)
		if typed && known && !typeCompatible(expectedType, actualType) {
			return fmt.Errorf("%d:%d: error: type mismatch assigning '%s': expected %s, got %s", node.Pos.Line, node.Pos.Column, node.Target, expectedType, actualType)
		}
		return nil
	}
	return nil
}

func checkExpr(expr ast.Expr, scopeStack []map[string]string, functionArity map[string]int) error {
	switch node := expr.(type) {
	case *ast.Identifier:
		if isValueBuiltin(node.Name) {
			return nil
		}
		if builtin(node.Name) {
			return fmt.Errorf("%d:%d: error: builtin '%s' cannot be used as a value", node.Pos.Line, node.Pos.Column, node.Name)
		}
		if _, ok := lookup(scopeStack, node.Name); !ok {
			return fmt.Errorf("%d:%d: error: undefined identifier '%s'", node.Pos.Line, node.Pos.Column, node.Name)
		}
	case *ast.CallExpr:
		if err := checkBuiltinCall(node, scopeStack); err != nil {
			return err
		}
		if sel, ok := node.Function.(*ast.SelectorExpr); ok {
			if ident, ok := sel.Object.(*ast.Identifier); ok {
				if binding, exists := lookup(scopeStack, ident.Name); exists {
					if family := peripheralKindOf(binding); family != "" {
						if err := checkPeripheralMethodArity(family, sel.Field, len(node.Args), node.Pos); err != nil {
							return err
						}
						if err := checkPeripheralMethodType(family, sel.Field, node.Args, scopeStack, node.Pos); err != nil {
							return err
						}
					}
				}
				if binding, exists := lookup(scopeStack, ident.Name); exists && isArrayBinding(binding) {
					switch sel.Field {
					case "push":
						if len(node.Args) != 1 {
							return fmt.Errorf("%d:%d: error: push() expects one argument", node.Pos.Line, node.Pos.Column)
						}
						if err := checkExpr(node.Args[0], scopeStack, functionArity); err != nil {
							return err
						}
						argType, ok := inferLiteralType(node.Args[0], scopeStack)
						if ok && !typeCompatible(arrayElemType(binding), argType) && !literalFitsType(node.Args[0], arrayElemType(binding)) {
							return fmt.Errorf("%d:%d: error: push() type mismatch for array '%s'", node.Pos.Line, node.Pos.Column, ident.Name)
						}
						return nil
					case "pushFront":
						if len(node.Args) != 1 {
							return fmt.Errorf("%d:%d: error: pushFront() expects one argument", node.Pos.Line, node.Pos.Column)
						}
						if err := checkExpr(node.Args[0], scopeStack, functionArity); err != nil {
							return err
						}
						argType, ok := inferLiteralType(node.Args[0], scopeStack)
						if ok && !typeCompatible(arrayElemType(binding), argType) && !literalFitsType(node.Args[0], arrayElemType(binding)) {
							return fmt.Errorf("%d:%d: error: pushFront() type mismatch for array '%s'", node.Pos.Line, node.Pos.Column, ident.Name)
						}
						return nil
					case "pushAll":
						if len(node.Args) != 1 {
							return fmt.Errorf("%d:%d: error: pushAll() expects one argument", node.Pos.Line, node.Pos.Column)
						}
						src, ok := node.Args[0].(*ast.Identifier)
						if !ok {
							return fmt.Errorf("%d:%d: error: pushAll() expects an array identifier", node.Pos.Line, node.Pos.Column)
						}
						srcBinding, exists := lookup(scopeStack, src.Name)
						if !exists || !isArrayBinding(srcBinding) {
							return fmt.Errorf("%d:%d: error: pushAll() expects an array identifier", node.Pos.Line, node.Pos.Column)
						}
						if arrayElemType(srcBinding) != arrayElemType(binding) {
							return fmt.Errorf("%d:%d: error: pushAll() requires matching element types, got '%s' and '%s'", node.Pos.Line, node.Pos.Column, arrayElemType(binding), arrayElemType(srcBinding))
						}
						return nil
					case "pop":
						if len(node.Args) != 0 {
							return fmt.Errorf("%d:%d: error: pop() expects no arguments", node.Pos.Line, node.Pos.Column)
						}
						return nil
					case "popFront":
						if len(node.Args) != 0 {
							return fmt.Errorf("%d:%d: error: popFront() expects no arguments", node.Pos.Line, node.Pos.Column)
						}
						return nil
					case "clear":
						if len(node.Args) != 0 {
							return fmt.Errorf("%d:%d: error: clear() expects no arguments", node.Pos.Line, node.Pos.Column)
						}
						return nil
					case "peek":
						if len(node.Args) != 0 {
							return fmt.Errorf("%d:%d: error: peek() expects no arguments", node.Pos.Line, node.Pos.Column)
						}
						return nil
					case "reverse":
						if len(node.Args) != 0 {
							return fmt.Errorf("%d:%d: error: reverse() expects no arguments", node.Pos.Line, node.Pos.Column)
						}
						return nil
					case "fill":
						if len(node.Args) != 1 {
							return fmt.Errorf("%d:%d: error: fill() expects one argument", node.Pos.Line, node.Pos.Column)
						}
						if err := checkExpr(node.Args[0], scopeStack, functionArity); err != nil {
							return err
						}
						argType, ok := inferLiteralType(node.Args[0], scopeStack)
						if ok && !typeCompatible(arrayElemType(binding), argType) && !literalFitsType(node.Args[0], arrayElemType(binding)) {
							return fmt.Errorf("%d:%d: error: fill() type mismatch for array '%s'", node.Pos.Line, node.Pos.Column, ident.Name)
						}
						return nil
					case "indexOf":
						if len(node.Args) != 1 {
							return fmt.Errorf("%d:%d: error: indexOf() expects one argument", node.Pos.Line, node.Pos.Column)
						}
						elemType := arrayElemType(binding)
						if elemType == "string" {
							return fmt.Errorf("%d:%d: error: indexOf() is not supported for string arrays", node.Pos.Line, node.Pos.Column)
						}
						if strings.Contains(elemType, ":") {
							return fmt.Errorf("%d:%d: error: indexOf() is not supported for object arrays", node.Pos.Line, node.Pos.Column)
						}
						if !isNumericType(elemType) && elemType != "boolean" {
							return fmt.Errorf("%d:%d: error: indexOf() is not supported for %s arrays", node.Pos.Line, node.Pos.Column, elemType)
						}
						if err := checkExpr(node.Args[0], scopeStack, functionArity); err != nil {
							return err
						}
						argType, ok := inferLiteralType(node.Args[0], scopeStack)
						if ok && !typeCompatible(arrayElemType(binding), argType) && !literalFitsType(node.Args[0], arrayElemType(binding)) {
							return fmt.Errorf("%d:%d: error: indexOf() type mismatch for array '%s'", node.Pos.Line, node.Pos.Column, ident.Name)
						}
						return nil
					default:
						return fmt.Errorf("%d:%d: error: unsupported array method '%s'", node.Pos.Line, node.Pos.Column, sel.Field)
					}
				}
			} else if family, ok := peripheralTempFamily(sel.Object); ok {
				if !isValidPeripheralMethod(family, sel.Field) {
					return fmt.Errorf("%d:%d: error: unsupported %s method '%s'", node.Pos.Line, node.Pos.Column, family, sel.Field)
				}
				if err := checkPeripheralMethodArity(family, sel.Field, len(node.Args), node.Pos); err != nil {
					return err
				}
				if err := checkPeripheralMethodType(family, sel.Field, node.Args, scopeStack, node.Pos); err != nil {
					return err
				}
			}
		}
		if sel, ok := node.Function.(*ast.SelectorExpr); ok && isStringReceiver(sel.Object, scopeStack) {
			switch sel.Field {
			case "charAt":
				if len(node.Args) != 1 {
					return fmt.Errorf("%d:%d: error: charAt() expects exactly one argument, got %d", node.Pos.Line, node.Pos.Column, len(node.Args))
				}
				if err := checkExpr(node.Args[0], scopeStack, functionArity); err != nil {
					return err
				}
				if t, known := inferLiteralType(node.Args[0], scopeStack); known && !isNumericType(t) {
					return fmt.Errorf("%d:%d: error: charAt() argument 1 expects a number, got %s", node.Pos.Line, node.Pos.Column, t)
				}
				sel.StringCharAt = true
				return nil
			default:
				return fmt.Errorf("%d:%d: error: unsupported string method '%s'", node.Pos.Line, node.Pos.Column, sel.Field)
			}
		}
		skipFunctionCheck := false
		if sel, ok := node.Function.(*ast.SelectorExpr); ok {
			if ident, ok := sel.Object.(*ast.Identifier); ok && ident.Name == "scheduler" {
				if sel.Field != "start" {
					return fmt.Errorf("%d:%d: error: unsupported scheduler method '%s'", node.Pos.Line, node.Pos.Column, sel.Field)
				}
				skipFunctionCheck = true
			}
		}
		if !skipFunctionCheck {
			if fn, ok := node.Function.(*ast.Identifier); ok && builtin(fn.Name) {
				if !isCallableBuiltin(fn.Name) {
					return fmt.Errorf("%d:%d: error: builtin '%s' is not callable", node.Pos.Line, node.Pos.Column, fn.Name)
				}
			} else if err := checkExpr(node.Function, scopeStack, functionArity); err != nil {
				return err
			}
		}
		if fn, ok := node.Function.(*ast.Identifier); ok {
			if expected, known := functionArity[fn.Name]; known && len(node.Args) != expected {
				return fmt.Errorf("%d:%d: error: function '%s' expects %d argument(s), got %d", node.Pos.Line, node.Pos.Column, fn.Name, expected, len(node.Args))
			}
		}
		arrayArg := -1
		if sel, ok := node.Function.(*ast.SelectorExpr); ok {
			if ident, ok := sel.Object.(*ast.Identifier); ok {
				if binding, exists := lookup(scopeStack, ident.Name); exists {
					arrayArg = peripheralArrayArgIndex(peripheralKindOf(binding), sel.Field)
				}
			}
		}
		for i, arg := range node.Args {
			if err := checkExpr(arg, scopeStack, functionArity); err != nil {
				return err
			}
			if i != arrayArg {
				if err := rejectNonScalarValue(arg, scopeStack); err != nil {
					return err
				}
			}
		}
		if fn, ok := node.Function.(*ast.Identifier); ok {
			if binding, exists := lookup(scopeStack, fn.Name); exists {
				if params, isFunction := functionParamTypes(binding); isFunction {
					for i, expected := range params {
						actual, known := inferLiteralType(node.Args[i], scopeStack)
						if !known {
							return fmt.Errorf("%d:%d: error: cannot resolve type of argument %d to function '%s'", node.Pos.Line, node.Pos.Column, i+1, fn.Name)
						}
						if !typeCompatible(expected, actual) {
							return fmt.Errorf("%d:%d: error: argument %d to function '%s' expects %s, got %s", node.Pos.Line, node.Pos.Column, i+1, fn.Name, expected, actual)
						}
					}
				}
			}
		}
	case *ast.SelectorExpr:
		if _, ok := node.Object.(*ast.StringLiteral); ok {
			if node.Field != "length" {
				return fmt.Errorf("%d:%d: error: unsupported string property '%s'", node.Pos.Line, node.Pos.Column, node.Field)
			}
			node.StringLength = true
		}
		if ident, ok := node.Object.(*ast.Identifier); ok {
			if kind, exists := lookup(scopeStack, ident.Name); exists {
				if isObjectBinding(kind) {
					if _, ok := objectPropertyType(kind, node.Field); !ok {
						return fmt.Errorf("%d:%d: error: unknown property '%s' on object '%s'", node.Pos.Line, node.Pos.Column, node.Field, ident.Name)
					}
				}
				if isPinBinding(kind) {
					if !ch32fun.IsValidPinMethod(node.Field) {
						return fmt.Errorf("%d:%d: error: unsupported pin method '%s'", node.Pos.Line, node.Pos.Column, node.Field)
					}
				}
				if peripheralKindOf(kind) == "uart" {
					if !ch32fun.IsValidUARTMethod(node.Field) {
						return fmt.Errorf("%d:%d: error: unsupported uart method '%s'", node.Pos.Line, node.Pos.Column, node.Field)
					}
				}
				if peripheralKindOf(kind) == "pwm" {
					if !ch32fun.IsValidPWMMethod(node.Field) {
						return fmt.Errorf("%d:%d: error: unsupported pwm method '%s'", node.Pos.Line, node.Pos.Column, node.Field)
					}
				}
				if peripheralKindOf(kind) == "adc" {
					if !ch32fun.IsValidADCMethod(node.Field) {
						return fmt.Errorf("%d:%d: error: unsupported adc method '%s'", node.Pos.Line, node.Pos.Column, node.Field)
					}
				}
				if isArrayBinding(kind) {
					if node.Field != "length" && node.Field != "capacity" {
						return fmt.Errorf("%d:%d: error: unsupported array property '%s'", node.Pos.Line, node.Pos.Column, node.Field)
					}
				}
				if scalarType, isScalar := scalarBindingType(kind); isScalar {
					if scalarType == "string" && node.Field == "length" {
						node.StringLength = true
					} else {
						return fmt.Errorf("%d:%d: error: '%s' has type %s and no properties or methods", node.Pos.Line, node.Pos.Column, ident.Name, scalarType)
					}
				}
			}
		}
		if ident, ok := node.Object.(*ast.Identifier); ok && ident.Name == "scheduler" {
			return fmt.Errorf("%d:%d: error: scheduler.start is only valid as a call", node.Pos.Line, node.Pos.Column)
		}
		return checkExpr(node.Object, scopeStack, functionArity)
	case *ast.IndexExpr:
		ident, ok := node.Object.(*ast.Identifier)
		if !ok {
			return fmt.Errorf("%d:%d: error: array indexing requires an identifier target", node.Pos.Line, node.Pos.Column)
		}
		kind, exists := lookup(scopeStack, ident.Name)
		if !exists || !isArrayBinding(kind) {
			return fmt.Errorf("%d:%d: error: '%s' is not an array", node.Pos.Line, node.Pos.Column, ident.Name)
		}
		if err := checkExpr(node.Index, scopeStack, functionArity); err != nil {
			return err
		}
		if idx, ok := indexLiteral(node.Index); ok {
			if idx < 0 || idx >= arrayCapacity(kind) {
				return fmt.Errorf("%d:%d: error: array index %d out of bounds (capacity %d)", node.Pos.Line, node.Pos.Column, idx, arrayCapacity(kind))
			}
		}
		return nil
	case *ast.BinaryExpr:
		if !isAssignmentOp(node.Op) {
			if err := checkValueExpression(node.Left, scopeStack, node.Pos); err != nil {
				return err
			}
		}
		if err := checkValueExpression(node.Right, scopeStack, node.Pos); err != nil {
			return err
		}
		if err := checkExpr(node.Left, scopeStack, functionArity); err != nil {
			return err
		}
		leftType, leftKnown := inferLiteralType(node.Left, scopeStack)
		rightType, rightKnown := inferLiteralType(node.Right, scopeStack)
		if leftKnown && rightKnown && (isNumericOperator(node.Op) || isRelationalOperator(node.Op)) {
			if !isNumericType(leftType) || !isNumericType(rightType) {
				return fmt.Errorf("%d:%d: error: operator '%s' requires numeric operands", node.Pos.Line, node.Pos.Column, node.Op)
			}
		}
		if isEqualityOp(node.Op) {
			if leftKnown && rightKnown && !equalityComparable(leftType, rightType) {
				return fmt.Errorf("%d:%d: error: cannot compare %s and %s with %s", node.Pos.Line, node.Pos.Column, leftType, rightType, node.Op)
			}
			if leftKnown && rightKnown && leftType == "string" && rightType == "string" {
				node.StringCompare = true
			}
		}
		if isAssignmentOp(node.Op) {
			if ident, ok := node.Left.(*ast.Identifier); ok && isConstBinding(scopeStack, ident.Name) {
				return fmt.Errorf("%d:%d: error: cannot assign to constant variable '%s'", node.Pos.Line, node.Pos.Column, ident.Name)
			}
			if _, isArrayLiteral := node.Right.(*ast.ArrayLiteralExpr); isArrayLiteral {
				return fmt.Errorf("%d:%d: error: array literals are only supported in top-level declarations", node.Pos.Line, node.Pos.Column)
			}
			if sel, ok := node.Left.(*ast.SelectorExpr); ok {
				ident, ok := sel.Object.(*ast.Identifier)
				if !ok {
					return fmt.Errorf("%d:%d: error: property assignment requires an object identifier", node.Pos.Line, node.Pos.Column)
				}
				binding, exists := lookup(scopeStack, ident.Name)
				if !exists || !isObjectBinding(binding) {
					return fmt.Errorf("%d:%d: error: '%s' is not an object", node.Pos.Line, node.Pos.Column, ident.Name)
				}
				propertyType, exists := objectPropertyType(binding, sel.Field)
				if !exists {
					return fmt.Errorf("%d:%d: error: unknown property '%s' on object '%s'", node.Pos.Line, node.Pos.Column, sel.Field, ident.Name)
				}
				valueType, known := inferLiteralType(node.Right, scopeStack)
				if known && !typeCompatible(propertyType, valueType) {
					return fmt.Errorf("%d:%d: error: type mismatch assigning property '%s' of object '%s': expected %s, got %s", node.Pos.Line, node.Pos.Column, sel.Field, ident.Name, propertyType, valueType)
				}
			}
			if idxExpr, ok := node.Left.(*ast.IndexExpr); ok {
				ident, ok := idxExpr.Object.(*ast.Identifier)
				if !ok {
					return fmt.Errorf("%d:%d: error: indexed assignment requires identifier target", node.Pos.Line, node.Pos.Column)
				}
				binding, exists := lookup(scopeStack, ident.Name)
				if !exists || !isArrayBinding(binding) {
					return fmt.Errorf("%d:%d: error: '%s' is not an array", node.Pos.Line, node.Pos.Column, ident.Name)
				}
				if idx, ok := indexLiteral(idxExpr.Index); ok {
					if idx < 0 || idx >= arrayCapacity(binding) {
						return fmt.Errorf("%d:%d: error: array index %d out of bounds (capacity %d)", node.Pos.Line, node.Pos.Column, idx, arrayCapacity(binding))
					}
				}
				valueType, ok := inferLiteralType(node.Right, scopeStack)
				if ok && !typeCompatible(arrayElemType(binding), valueType) && !literalFitsType(node.Right, arrayElemType(binding)) {
					return fmt.Errorf("%d:%d: error: type mismatch for array '%s' assignment", node.Pos.Line, node.Pos.Column, ident.Name)
				}
			}
			if ident, ok := node.Left.(*ast.Identifier); ok {
				if binding, exists := lookup(scopeStack, ident.Name); exists {
					if isArrayBinding(binding) {
						return fmt.Errorf("%d:%d: error: cannot assign to array '%s'", node.Pos.Line, node.Pos.Column, ident.Name)
					}
					if isObjectBinding(binding) {
						return fmt.Errorf("%d:%d: error: cannot assign to object '%s'", node.Pos.Line, node.Pos.Column, ident.Name)
					}
					expectedType, typed := scalarBindingType(binding)
					actualType, known := inferLiteralType(node.Right, scopeStack)
					if typed && known && !typeCompatible(expectedType, actualType) && !literalFitsType(node.Right, expectedType) {
						return fmt.Errorf("%d:%d: error: type mismatch assigning '%s': expected %s, got %s", node.Pos.Line, node.Pos.Column, ident.Name, expectedType, actualType)
					}
				}
			}
		}
		if err := checkExpr(node.Right, scopeStack, functionArity); err != nil {
			return err
		}
	case *ast.ConditionalExpr:
		if err := checkExpr(node.Cond, scopeStack, functionArity); err != nil {
			return err
		}
		if err := checkValueExpression(node.Cond, scopeStack, node.Pos); err != nil {
			return err
		}
		if err := checkExpr(node.Then, scopeStack, functionArity); err != nil {
			return err
		}
		if err := checkExpr(node.Else, scopeStack, functionArity); err != nil {
			return err
		}
		if err := checkValueExpression(node.Then, scopeStack, node.Pos); err != nil {
			return err
		}
		if err := checkValueExpression(node.Else, scopeStack, node.Pos); err != nil {
			return err
		}
		thenType, thenKnown := inferLiteralType(node.Then, scopeStack)
		elseType, elseKnown := inferLiteralType(node.Else, scopeStack)
		if thenKnown && elseKnown && !typeCompatible(thenType, elseType) && !typeCompatible(elseType, thenType) {
			return fmt.Errorf("%d:%d: error: conditional branches have incompatible types %s and %s", node.Pos.Line, node.Pos.Column, thenType, elseType)
		}
	case *ast.UnaryExpr:
		if node.Op == "++" || node.Op == "--" {
			if !isIncrementTarget(node.Expr) {
				return fmt.Errorf("%d:%d: error: operator '%s' requires a variable or property target", node.Pos.Line, node.Pos.Column, node.Op)
			}
			if isConstBinding(scopeStack, renderUnaryTarget(node.Expr)) {
				return fmt.Errorf("%d:%d: error: cannot assign to constant variable '%s'", node.Pos.Line, node.Pos.Column, renderUnaryTarget(node.Expr))
			}
		}
		if err := checkValueExpression(node.Expr, scopeStack, node.Pos); err != nil {
			return err
		}
		return checkExpr(node.Expr, scopeStack, functionArity)
	case *ast.NumberLiteral, *ast.StringLiteral, *ast.BoolLiteral:
		return nil
	case *ast.ArrayLiteralExpr:
		if len(node.Elements) == 0 {
			return nil
		}
		for _, elem := range node.Elements {
			if err := rejectNonScalarValue(elem, scopeStack); err != nil {
				return err
			}
		}
		firstType, ok := inferLiteralType(node.Elements[0], scopeStack)
		if !ok {
			return fmt.Errorf("%d:%d: error: unsupported array element type", node.Pos.Line, node.Pos.Column)
		}
		for _, elem := range node.Elements[1:] {
			if err := checkExpr(elem, scopeStack, functionArity); err != nil {
				return err
			}
			elemType, ok := inferLiteralType(elem, scopeStack)
			if !ok || !typeCompatible(firstType, elemType) {
				return fmt.Errorf("%d:%d: error: array literal elements must be homogeneous", node.Pos.Line, node.Pos.Column)
			}
		}
		return nil
	case *ast.ObjectLiteralExpr:
		seen := map[string]struct{}{}
		for _, property := range node.Properties {
			if _, exists := seen[property.Name]; exists {
				return fmt.Errorf("%d:%d: error: duplicate object property '%s'", property.Pos.Line, property.Pos.Column, property.Name)
			}
			seen[property.Name] = struct{}{}
			if err := checkExpr(property.Value, scopeStack, functionArity); err != nil {
				return err
			}
			if err := rejectNonScalarValue(property.Value, scopeStack); err != nil {
				return err
			}
			if _, ok := inferLiteralType(property.Value, scopeStack); !ok {
				return fmt.Errorf("%d:%d: error: unsupported value for object property '%s'", property.Pos.Line, property.Pos.Column, property.Name)
			}
		}
		return nil
	case *ast.ArrowFunctionExpr:
		callbackScope := map[string]string{}
		for _, param := range node.Params {
			callbackScope[param] = "arrow-param"
		}
		stack := make([]map[string]string, 0, len(scopeStack)+1)
		stack = append(stack, scopeStack...)
		stack = append(stack, callbackScope)
		for _, s := range node.Body {
			if err := checkStmt(s, stack, map[string]string{}, 0, 0, map[string]string{}, map[string]int{}, map[string]functionTypeInfo{}); err != nil {
				return err
			}
		}
		return nil
	default:
		return nil
	}
	return nil
}

func lookup(scopeStack []map[string]string, name string) (string, bool) {
	for i := len(scopeStack) - 1; i >= 0; i-- {
		if val, ok := scopeStack[i][name]; ok {
			return val, true
		}
	}
	return "", false
}

func isConstBinding(scopeStack []map[string]string, name string) bool {
	for i := len(scopeStack) - 1; i >= 0; i-- {
		if val, ok := scopeStack[i][name]; ok {
			return val == "const" || strings.Contains(val, "-const")
		}
	}
	return false
}

func isAssignmentOp(op string) bool {
	switch op {
	case "=", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "<<=", ">>=":
		return true
	default:
		return false
	}
}

func renderUnaryTarget(expr ast.Expr) string {
	if ident, ok := expr.(*ast.Identifier); ok {
		return ident.Name
	}
	return ""
}

// isIncrementTarget reports whether expr can be the operand of ++ or --.
// Array elements are excluded because they lower to getter calls in C and are
// not assignable lvalues.
func isIncrementTarget(expr ast.Expr) bool {
	switch expr.(type) {
	case *ast.Identifier, *ast.SelectorExpr:
		return true
	default:
		return false
	}
}

func classifyBinding(baseKind string, declaredType string, declaredCapacity int, value ast.Expr, scopeStack []map[string]string, functionReturns map[string]string) (string, error) {
	declaredType = strings.TrimSpace(declaredType)
	if declaredType != "" && !isSupportedType(declaredType) {
		return "", fmt.Errorf("unsupported declared type '%s'", declaredType)
	}

	if returnType, ok := peripheralCallReturnType(value, scopeStack); ok && returnType == "" {
		return "", fmt.Errorf("expression does not produce a value")
	}
	if builtinCallVoid(value) {
		return "", fmt.Errorf("expression does not produce a value")
	}
	if arrayCallVoid(value, scopeStack) {
		return "", fmt.Errorf("expression does not produce a value")
	}

	// A peripheral handle is an opaque runtime value, not a scalar. Letting it
	// fall through to the default int32 binding would silently copy the handle
	// into a plain integer and turn later method calls into GPIO calls on the
	// wrong object, so reject the assignment outright.
	//
	// Arrays and objects are aggregates, not scalars. Without this check the
	// type inference below would treat an array as its element type and emit
	// invalid C such as assigning a struct to an int32_t.
	if ident, ok := value.(*ast.Identifier); ok && scopeStack != nil {
		if binding, exists := lookup(scopeStack, ident.Name); exists {
			if family := peripheralKindOf(binding); family != "" {
				return "", fmt.Errorf("cannot assign %s peripheral '%s' to a scalar binding", family, ident.Name)
			}
			if isArrayBinding(binding) {
				return "", fmt.Errorf("cannot assign array '%s' to a scalar binding", ident.Name)
			}
			if isObjectBinding(binding) {
				return "", fmt.Errorf("cannot assign object '%s' to a scalar binding", ident.Name)
			}
		}
	}

	if declaredCapacity > 0 {
		elemType := declaredType
		if elemType == "" {
			return "", fmt.Errorf("array declarations with explicit capacity require an element type annotation")
		}
		lit, ok := value.(*ast.ArrayLiteralExpr)
		if !ok {
			return "", fmt.Errorf("array declarations currently require an array literal initializer")
		}
		if len(lit.Elements) > declaredCapacity {
			return "", fmt.Errorf("array initializer length %d exceeds declared capacity %d", len(lit.Elements), declaredCapacity)
		}
		if len(lit.Elements) == 0 {
			return encodeArrayBinding(baseKind, elemType, declaredCapacity), nil
		}
		for _, elem := range lit.Elements {
			et, ok := inferLiteralType(elem, scopeStack)
			if !ok || (!typeCompatible(elemType, et) && !literalFitsType(elem, elemType)) {
				return "", fmt.Errorf("array element type mismatch for declared type '%s'", elemType)
			}
		}
		return encodeArrayBinding(baseKind, elemType, declaredCapacity), nil
	}

	if lit, ok := value.(*ast.ArrayLiteralExpr); ok {
		if len(lit.Elements) == 0 {
			return "", fmt.Errorf("empty array literal requires explicit type and capacity, e.g. let a: int32[8] = []")
		}
		elemType, ok := inferLiteralType(lit.Elements[0], scopeStack)
		if !ok {
			return "", fmt.Errorf("unsupported array element type")
		}
		for _, elem := range lit.Elements[1:] {
			et, ok := inferLiteralType(elem, scopeStack)
			if !ok || !typeCompatible(elemType, et) {
				return "", fmt.Errorf("array literal elements must be homogeneous")
			}
		}
		return encodeArrayBinding(baseKind, elemType, len(lit.Elements)), nil
	}

	if lit, ok := value.(*ast.ObjectLiteralExpr); ok {
		if declaredType != "" {
			return "", fmt.Errorf("object declarations use inferred structural types and do not support type annotations")
		}
		return encodeObjectBinding(baseKind, objectTypeFromLiteral(lit, scopeStack)), nil
	}

	if call, ok := value.(*ast.CallExpr); ok {
		if fn, ok := call.Function.(*ast.Identifier); ok {
			if shape, ok := functionReturns[fn.Name]; ok {
				if shape == "void" {
					return "", fmt.Errorf("function '%s' does not return a value", fn.Name)
				}
				if strings.Contains(shape, ":") {
					return encodeObjectBinding(baseKind, shape), nil
				}
				return encodeScalarBinding(baseKind, shape), nil
			}
		}
		if fn, ok := call.Function.(*ast.Identifier); ok && fn.Name == "pin" {
			if len(call.Args) != 1 {
				return "", fmt.Errorf("pin() expects exactly one argument")
			}
			pinName, ok := call.Args[0].(*ast.StringLiteral)
			if !ok {
				return "", fmt.Errorf("pin() argument must be a string literal")
			}
			if !ch32fun.IsValidPin(pinName.Value) {
				return "", fmt.Errorf("unknown hardware pin %q", pinName.Value)
			}
			pinName.CanonicalValue = ch32fun.NormalizePin(pinName.Value)
			return "pin-" + baseKind, nil
		}
		if fn, ok := call.Function.(*ast.Identifier); ok && fn.Name == "uart" {
			if len(call.Args) != 2 && len(call.Args) != 3 {
				return "", fmt.Errorf("uart() expects two or three arguments (tx, rx[, baud])")
			}
			txName, ok := call.Args[0].(*ast.StringLiteral)
			if !ok {
				return "", fmt.Errorf("uart() tx argument must be a string literal")
			}
			rxName, ok := call.Args[1].(*ast.StringLiteral)
			if !ok {
				return "", fmt.Errorf("uart() rx argument must be a string literal")
			}
			if !ch32fun.IsValidUARTTuple(txName.Value, rxName.Value) {
				return "", fmt.Errorf("unsupported uart pin pair %q, %q", txName.Value, rxName.Value)
			}
			if len(call.Args) == 3 {
				baud, ok := intLiteralValue(call.Args[2])
				if !ok || baud <= 0 || baud > math.MaxUint32 {
					return "", fmt.Errorf("uart() baud argument must be a positive integer literal")
				}
			}
			txName.CanonicalValue = ch32fun.NormalizePin(txName.Value)
			rxName.CanonicalValue = ch32fun.NormalizePin(rxName.Value)
			return "uart-" + baseKind, nil
		}
		if fn, ok := call.Function.(*ast.Identifier); ok && fn.Name == "pwm" {
			if len(call.Args) != 1 {
				return "", fmt.Errorf("pwm() expects exactly one argument")
			}
			pinName, ok := call.Args[0].(*ast.StringLiteral)
			if !ok {
				return "", fmt.Errorf("pwm() argument must be a string literal")
			}
			if !ch32fun.IsValidPWMPin(pinName.Value) {
				return "", fmt.Errorf("unknown pwm pin %q", pinName.Value)
			}
			pinName.CanonicalValue = ch32fun.NormalizePin(pinName.Value)
			return "pwm-" + baseKind, nil
		}
		if fn, ok := call.Function.(*ast.Identifier); ok && fn.Name == "adc" {
			if len(call.Args) != 1 {
				return "", fmt.Errorf("adc() expects exactly one argument")
			}
			pinName, ok := call.Args[0].(*ast.StringLiteral)
			if !ok {
				return "", fmt.Errorf("adc() argument must be a string literal")
			}
			if !ch32fun.IsValidADCPin(pinName.Value) {
				return "", fmt.Errorf("unknown adc pin %q", pinName.Value)
			}
			pinName.CanonicalValue = ch32fun.NormalizePin(pinName.Value)
			return "adc-" + baseKind, nil
		}
		if fn, ok := call.Function.(*ast.Identifier); ok && fn.Name == "spi" {
			if len(call.Args) != 3 {
				return "", fmt.Errorf("spi() expects exactly three arguments (sck, miso, mosi)")
			}
			sck, ok := call.Args[0].(*ast.StringLiteral)
			if !ok {
				return "", fmt.Errorf("spi() sck argument must be a string literal")
			}
			miso, ok := call.Args[1].(*ast.StringLiteral)
			if !ok {
				return "", fmt.Errorf("spi() miso argument must be a string literal")
			}
			mosi, ok := call.Args[2].(*ast.StringLiteral)
			if !ok {
				return "", fmt.Errorf("spi() mosi argument must be a string literal")
			}
			if !ch32fun.IsValidSPITuple(sck.Value, miso.Value, mosi.Value) {
				return "", fmt.Errorf("unsupported spi pin mapping %q, %q, %q", sck.Value, miso.Value, mosi.Value)
			}
			sck.CanonicalValue = ch32fun.NormalizePin(sck.Value)
			miso.CanonicalValue = ch32fun.NormalizePin(miso.Value)
			mosi.CanonicalValue = ch32fun.NormalizePin(mosi.Value)
			return "spi-" + baseKind, nil
		}
		if fn, ok := call.Function.(*ast.Identifier); ok && fn.Name == "i2c" {
			if len(call.Args) != 2 {
				return "", fmt.Errorf("i2c() expects exactly two arguments (scl, sda)")
			}
			scl, ok := call.Args[0].(*ast.StringLiteral)
			if !ok {
				return "", fmt.Errorf("i2c() scl argument must be a string literal")
			}
			sda, ok := call.Args[1].(*ast.StringLiteral)
			if !ok {
				return "", fmt.Errorf("i2c() sda argument must be a string literal")
			}
			if !ch32fun.IsValidI2CTuple(scl.Value, sda.Value) {
				return "", fmt.Errorf("unsupported i2c pin mapping %q, %q", scl.Value, sda.Value)
			}
			scl.CanonicalValue = ch32fun.NormalizePin(scl.Value)
			sda.CanonicalValue = ch32fun.NormalizePin(sda.Value)
			return "i2c-" + baseKind, nil
		}
	}
	resolvedType := declaredType
	if resolvedType == "" {
		if inferred, ok := inferLiteralType(value, scopeStack); ok {
			resolvedType = inferred
		}
	}
	if resolvedType == "" {
		resolvedType = "int32"
	}
	if strings.Contains(resolvedType, ":") {
		return encodeObjectBinding(baseKind, resolvedType), nil
	}
	if inferred, ok := inferLiteralType(value, scopeStack); ok {
		if strings.Contains(inferred, ":") {
			return "", fmt.Errorf("type mismatch for declaration: expected %s, got object", resolvedType)
		}
		compatible := typeCompatible(resolvedType, inferred)
		if !compatible && !literalFitsType(value, resolvedType) {
			return "", fmt.Errorf("type mismatch for declaration: expected %s, got %s", resolvedType, inferred)
		}
		// A literal may be compatible with the declared type while still being
		// out of range (for example 2147483648 inferred as int32). Reject it
		// instead of emitting an overflowing C initializer.
		if compatible {
			if _, isInt := intLiteralValue(value); isInt && !literalFitsType(value, resolvedType) {
				return "", fmt.Errorf("integer literal out of range for %s", resolvedType)
			}
		}
	}
	return encodeScalarBinding(baseKind, resolvedType), nil
}

func inferFunctionObjectReturns(program *ast.Program) map[string]string {
	returns := map[string]string{}
	for _, stmt := range program.Statements {
		fn, ok := stmt.(*ast.FunctionDecl)
		if !ok {
			continue
		}
		for _, bodyStmt := range fn.Body {
			if ret, ok := bodyStmt.(*ast.ReturnStmt); ok {
				if literal, ok := ret.Value.(*ast.ObjectLiteralExpr); ok {
					returns[fn.Name] = objectTypeFromLiteral(literal, nil)
				}
			}
		}
	}
	return returns
}

// inferFunctionArity maps each top-level function name to its parameter count.
func inferFunctionArity(program *ast.Program) map[string]int {
	arity := map[string]int{}
	for _, stmt := range program.Statements {
		if fn, ok := functionLikeFromStmt(stmt); ok {
			arity[fn.Name] = len(fn.Params)
		}
	}
	return arity
}

func isPinBinding(kind string) bool {
	return strings.HasPrefix(kind, "pin-")
}

// peripheralKindOf extracts the peripheral family from a binding kind, so
// "pin-const" -> "pin" and "uart-var" -> "uart". It returns "" for bindings
// that are not peripheral objects (scalars, arrays, and records).
func peripheralKindOf(kind string) string {
	for _, family := range []string{"pin", "uart", "pwm", "adc", "spi", "i2c"} {
		if strings.HasPrefix(kind, family+"-") {
			return family
		}
	}
	return ""
}

// peripheralTempFamily reports the peripheral family of a constructor call used
// directly as a method receiver, e.g. pwm("PC1").set(50). It returns false for
// any other expression.
func peripheralTempFamily(expr ast.Expr) (string, bool) {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return "", false
	}
	ident, ok := call.Function.(*ast.Identifier)
	if !ok {
		return "", false
	}
	switch ident.Name {
	case "pin", "uart", "pwm", "adc", "spi", "i2c":
		return ident.Name, true
	}
	return "", false
}

// peripheralMethodReturnType reports the JikaScript type produced by a
// peripheral method. The second result is false when the method is not part of
// the family's API. A void method returns ("", true).
func peripheralMethodReturnType(family, method string) (string, bool) {
	switch family {
	case "pin":
		switch method {
		case "read":
			return "int32", true
		case "output", "input", "pullUp", "pullDown", "toggle", "write":
			return "", true
		}
	case "uart":
		switch method {
		case "read":
			return "int32", true
		case "available":
			return "boolean", true
		case "readLine":
			return "string", true
		case "write", "println", "writeByte", "setBaud":
			return "", true
		}
	case "pwm":
		switch method {
		case "set", "setFrequency":
			return "", true
		}
	case "adc":
		if method == "read" {
			return "int32", true
		}
	case "spi":
		switch method {
		case "transfer":
			return "int32", true
		case "configure":
			return "", true
		}
	case "i2c":
		switch method {
		case "read":
			return "int32", true
		case "ping":
			return "boolean", true
		case "configure", "write", "writeByte", "writeBytes":
			return "", true
		}
	}
	return "", false
}

// peripheralCallReturnType reports the return type of a peripheral method call
// expression. The second result is false when expr is not a peripheral method
// call. A void method returns ("", true).
func peripheralCallReturnType(expr ast.Expr, scopeStack []map[string]string) (string, bool) {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return "", false
	}
	selector, ok := call.Function.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	family := ""
	if ident, ok := selector.Object.(*ast.Identifier); ok && scopeStack != nil {
		if binding, exists := lookup(scopeStack, ident.Name); exists {
			family = peripheralKindOf(binding)
		}
	}
	if family == "" {
		if temp, ok := peripheralTempFamily(selector.Object); ok {
			family = temp
		}
	}
	if family == "" {
		return "", false
	}
	return peripheralMethodReturnType(family, selector.Field)
}

// checkValueExpression rejects an expression that produces no scalar value,
// such as a void peripheral method call or a bare array/object identifier used
// where a value is required.
func checkValueExpression(expr ast.Expr, scopeStack []map[string]string, pos ast.Position) error {
	if err := rejectNonScalarValue(expr, scopeStack); err != nil {
		return err
	}
	if cond, ok := expr.(*ast.ConditionalExpr); ok {
		if err := checkValueExpression(cond.Then, scopeStack, pos); err != nil {
			return err
		}
		if err := checkValueExpression(cond.Else, scopeStack, pos); err != nil {
			return err
		}
	}
	if builtinCallVoid(expr) {
		return fmt.Errorf("%d:%d: error: expression does not produce a value", pos.Line, pos.Column)
	}
	if arrayCallVoid(expr, scopeStack) {
		return fmt.Errorf("%d:%d: error: expression does not produce a value", pos.Line, pos.Column)
	}
	if returnType, ok := peripheralCallReturnType(expr, scopeStack); ok && returnType == "" {
		return fmt.Errorf("%d:%d: error: expression does not produce a value", pos.Line, pos.Column)
	}
	return nil
}

// rejectNonScalarValue rejects a bare identifier that refers to an array or
// object binding. Arrays and objects have no scalar value: they must be used
// through indexing, properties, or methods. Without this check the type
// inference would treat an array as its element type and emit invalid C such
// as assigning a struct to an int32_t.
func rejectNonScalarValue(expr ast.Expr, scopeStack []map[string]string) error {
	ident, ok := expr.(*ast.Identifier)
	if !ok || scopeStack == nil {
		return nil
	}
	binding, exists := lookup(scopeStack, ident.Name)
	if !exists {
		return nil
	}
	switch {
	case isArrayBinding(binding):
		return fmt.Errorf("%d:%d: error: array '%s' cannot be used as a value; index it or use a property or method", ident.Pos.Line, ident.Pos.Column, ident.Name)
	case isObjectBinding(binding):
		return fmt.Errorf("%d:%d: error: object '%s' cannot be used as a value; access a property instead", ident.Pos.Line, ident.Pos.Column, ident.Name)
	}
	return nil
}

// isValidPeripheralMethod reports whether method belongs to the family's API.
func isValidPeripheralMethod(family, method string) bool {
	switch family {
	case "pin":
		return ch32fun.IsValidPinMethod(method)
	case "uart":
		return ch32fun.IsValidUARTMethod(method)
	case "pwm":
		return ch32fun.IsValidPWMMethod(method)
	case "adc":
		return ch32fun.IsValidADCMethod(method)
	case "spi":
		return ch32fun.IsValidSPIMethod(method)
	case "i2c":
		return ch32fun.IsValidI2CMethod(method)
	}
	return false
}

// peripheralArrayArgIndex reports which argument of a peripheral method is a
// byte array rather than a scalar. It returns -1 when no argument is an array.
func peripheralArrayArgIndex(family, method string) int {
	if family == "i2c" && method == "writeBytes" {
		return 1
	}
	return -1
}

// checkPeripheralMethodArity validates the argument count for a peripheral
// method call. The code generator emits a fixed C call per method, so an
// unexpected number of arguments would either be silently dropped or produce
// invalid C.
func checkPeripheralMethodArity(family, method string, argc int, pos ast.Position) error {
	switch family {
	case "pin":
		switch method {
		case "output", "input", "pullUp", "pullDown", "toggle", "read":
			if argc != 0 {
				return fmt.Errorf("%d:%d: error: %s() expects no arguments, got %d", pos.Line, pos.Column, method, argc)
			}
		case "write":
			if argc > 1 {
				return fmt.Errorf("%d:%d: error: write() expects at most one argument, got %d", pos.Line, pos.Column, argc)
			}
		}
	case "uart":
		switch method {
		case "write", "println", "writeByte", "setBaud":
			if argc != 1 {
				return fmt.Errorf("%d:%d: error: %s() expects exactly one argument, got %d", pos.Line, pos.Column, method, argc)
			}
		case "read", "available", "readLine":
			if argc != 0 {
				return fmt.Errorf("%d:%d: error: %s() expects no arguments, got %d", pos.Line, pos.Column, method, argc)
			}
		}
	case "pwm":
		switch method {
		case "set", "setFrequency":
			if argc != 1 {
				return fmt.Errorf("%d:%d: error: %s() expects exactly one argument, got %d", pos.Line, pos.Column, method, argc)
			}
		}
	case "adc":
		if method == "read" && argc != 0 {
			return fmt.Errorf("%d:%d: error: read() expects no arguments, got %d", pos.Line, pos.Column, argc)
		}
	case "spi":
		switch method {
		case "configure":
			if argc != 2 && argc != 3 {
				return fmt.Errorf("%d:%d: error: configure() expects two or three arguments, got %d", pos.Line, pos.Column, argc)
			}
		case "transfer":
			if argc != 1 {
				return fmt.Errorf("%d:%d: error: transfer() expects exactly one argument, got %d", pos.Line, pos.Column, argc)
			}
		}
	case "i2c":
		switch method {
		case "configure":
			if argc != 1 {
				return fmt.Errorf("%d:%d: error: configure() expects exactly one argument, got %d", pos.Line, pos.Column, argc)
			}
		case "write":
			if argc != 3 {
				return fmt.Errorf("%d:%d: error: write() expects exactly three arguments, got %d", pos.Line, pos.Column, argc)
			}
		case "writeByte":
			if argc != 2 {
				return fmt.Errorf("%d:%d: error: writeByte() expects exactly two arguments, got %d", pos.Line, pos.Column, argc)
			}
		case "writeBytes":
			if argc != 2 {
				return fmt.Errorf("%d:%d: error: writeBytes() expects exactly two arguments, got %d", pos.Line, pos.Column, argc)
			}
		case "read":
			if argc != 2 {
				return fmt.Errorf("%d:%d: error: read() expects exactly two arguments, got %d", pos.Line, pos.Column, argc)
			}
		case "ping":
			if argc != 1 {
				return fmt.Errorf("%d:%d: error: ping() expects exactly one argument, got %d", pos.Line, pos.Column, argc)
			}
		}
	}
	return nil
}

// checkPeripheralMethodType validates the argument types for a peripheral
// method call. The backends take fixed C types (const char* for uart text,
// int for pin and pwm values), so a mismatched argument would otherwise reach
// the C compiler and fail the firmware build instead of failing the transpile.
// Peripheral handles are rejected explicitly: inferLiteralType does not
// describe them, but no backend method accepts one as a value argument.
func checkPeripheralMethodType(family, method string, args []ast.Expr, scopeStack []map[string]string, pos ast.Position) error {
	if family == "i2c" && method == "writeBytes" {
		if len(args) != 2 {
			return nil
		}
		if err := checkScalarArgumentType("writeBytes", args[0], "number", scopeStack, pos, 1); err != nil {
			return err
		}
		return checkByteArrayArgument("writeBytes", args[1], scopeStack, pos)
	}

	var expected string
	switch family {
	case "pin":
		if method == "write" {
			expected = "number"
		}
	case "uart":
		switch method {
		case "write", "println":
			expected = "string"
		case "writeByte", "setBaud":
			expected = "number"
		}
	case "pwm":
		if method == "set" || method == "setFrequency" {
			expected = "number"
		}
	case "spi":
		if method == "configure" || method == "transfer" {
			expected = "number"
		}
	case "i2c":
		if method == "configure" || method == "write" || method == "writeByte" || method == "read" || method == "ping" {
			expected = "number"
		}
	}
	if expected == "" {
		return nil
	}
	for i, arg := range args {
		if err := checkScalarArgumentType(method, arg, expected, scopeStack, pos, i+1); err != nil {
			return err
		}
	}
	return nil
}

func checkScalarArgumentType(method string, arg ast.Expr, expected string, scopeStack []map[string]string, pos ast.Position, index int) error {
	if returnType, ok := peripheralCallReturnType(arg, scopeStack); ok && returnType == "" {
		return fmt.Errorf("%d:%d: error: %s() argument %d expects %s, got void expression", pos.Line, pos.Column, method, index, expected)
	}
	if ident, ok := arg.(*ast.Identifier); ok && scopeStack != nil {
		if binding, exists := lookup(scopeStack, ident.Name); exists {
			if handle := peripheralKindOf(binding); handle != "" {
				return fmt.Errorf("%d:%d: error: %s() argument %d expects %s, got %s handle", pos.Line, pos.Column, method, index, expected, handle)
			}
		}
	}
	actual, known := inferLiteralType(arg, scopeStack)
	if !known {
		return nil
	}
	if !typeCompatible(expected, actual) {
		return fmt.Errorf("%d:%d: error: %s() argument %d expects %s, got %s", pos.Line, pos.Column, method, index, expected, actual)
	}
	return nil
}

func checkByteArrayArgument(method string, arg ast.Expr, scopeStack []map[string]string, pos ast.Position) error {
	ident, ok := arg.(*ast.Identifier)
	if !ok || scopeStack == nil {
		return fmt.Errorf("%d:%d: error: %s() expects a uint8 array as its second argument", pos.Line, pos.Column, method)
	}
	binding, exists := lookup(scopeStack, ident.Name)
	if !exists || !isArrayBinding(binding) {
		return fmt.Errorf("%d:%d: error: %s() expects a uint8 array as its second argument", pos.Line, pos.Column, method)
	}
	if arrayElemType(binding) != "uint8" {
		return fmt.Errorf("%d:%d: error: %s() expects a uint8 array, got %s", pos.Line, pos.Column, method, arrayElemType(binding))
	}
	return nil
}

// checkTaskInterval rejects a literal interval of zero or less. The runtime's
// periodic_task_add() refuses a zero interval, and the generated main() treats
// that refusal as fatal, so a zero interval would hang the device at startup
// instead of failing visibly.
func checkTaskInterval(interval ast.Expr, pos ast.Position) error {
	value, ok := literalNumber(interval)
	if !ok {
		return nil
	}
	if value <= 0 {
		return fmt.Errorf("%d:%d: error: task interval must be greater than zero", pos.Line, pos.Column)
	}
	if value != math.Trunc(value) {
		return fmt.Errorf("%d:%d: error: task interval must be a whole number of milliseconds", pos.Line, pos.Column)
	}
	if value > math.MaxUint32 {
		return fmt.Errorf("%d:%d: error: task interval exceeds the uint32 range", pos.Line, pos.Column)
	}
	return nil
}

// literalNumber resolves a numeric literal, including a negated one, to its
// value. It reports false for anything that is not a plain literal.
func literalNumber(expr ast.Expr) (float64, bool) {
	negate := false
	if unary, ok := expr.(*ast.UnaryExpr); ok {
		if unary.Op != "-" {
			return 0, false
		}
		negate = true
		expr = unary.Expr
	}
	lit, ok := expr.(*ast.NumberLiteral)
	if !ok {
		return 0, false
	}
	value, err := strconv.ParseFloat(lit.Value, 64)
	if err != nil {
		// ParseFloat does not accept hexadecimal integers, so fall back to the
		// integer parser for literals such as 0x10.
		intValue, ok := intLiteralValue(lit)
		if !ok {
			return 0, false
		}
		value = float64(intValue)
	}
	if negate {
		value = -value
	}
	return value, true
}

func encodeArrayBinding(baseKind, elemType string, capacity int) string {
	return fmt.Sprintf("array-%s-%s-%d", baseKind, elemType, capacity)
}

func isArrayBinding(kind string) bool {
	return strings.HasPrefix(kind, "array-")
}

func encodeObjectBinding(baseKind, shape string) string {
	return "object-" + baseKind + "-" + shape
}

func isObjectBinding(kind string) bool { return strings.HasPrefix(kind, "object-") }

func objectShape(kind string) string {
	parts := strings.SplitN(kind, "-", 3)
	if len(parts) != 3 {
		return ""
	}
	return parts[2]
}

func objectPropertyType(kind, name string) (string, bool) {
	for _, property := range strings.Split(objectShape(kind), ",") {
		parts := strings.SplitN(property, ":", 2)
		if len(parts) == 2 && parts[0] == name {
			return parts[1], true
		}
	}
	return "", false
}

func objectTypeFromLiteral(lit *ast.ObjectLiteralExpr, scopeStack []map[string]string) string {
	properties := make([]string, 0, len(lit.Properties))
	for i := range lit.Properties {
		property := &lit.Properties[i]
		t, ok := inferLiteralType(property.Value, scopeStack)
		if !ok {
			t = "invalid"
		} else {
			// Record the inferred type so code generation can emit a matching
			// C field type. A failed inference (for example with a nil scope)
			// must not overwrite a type resolved by an earlier pass.
			property.ResolvedType = t
		}
		properties = append(properties, property.Name+":"+t)
	}
	return strings.Join(properties, ",")
}

func arrayElemType(kind string) string {
	parts := strings.Split(kind, "-")
	if len(parts) < 4 {
		return "number"
	}
	return parts[2]
}

func arrayCapacity(kind string) int {
	parts := strings.Split(kind, "-")
	if len(parts) < 4 {
		return 0
	}
	n, err := strconv.Atoi(parts[3])
	if err != nil {
		return 0
	}
	return n
}

func indexLiteral(expr ast.Expr) (int, bool) {
	n, ok := expr.(*ast.NumberLiteral)
	if !ok {
		return 0, false
	}
	if strings.Contains(n.Value, ".") {
		return 0, false
	}
	v, err := strconv.ParseInt(n.Value, 0, 64)
	if err != nil {
		return 0, false
	}
	return int(v), true
}

func inferLiteralType(expr ast.Expr, scopeStack []map[string]string) (string, bool) {
	switch node := expr.(type) {
	case *ast.NumberLiteral:
		if strings.Contains(node.Value, ".") {
			return "float32", true
		}
		return "int32", true
	case *ast.StringLiteral:
		return "string", true
	case *ast.BoolLiteral:
		return "boolean", true
	case *ast.Identifier:
		switch node.Name {
		case "HIGH", "LOW":
			return "int32", true
		}
		if scopeStack == nil {
			return "", false
		}
		binding, ok := lookup(scopeStack, node.Name)
		if !ok {
			return "", false
		}
		if isArrayBinding(binding) {
			return arrayElemType(binding), true
		}
		if isObjectBinding(binding) {
			return objectShape(binding), true
		}
		if t, ok := scalarBindingType(binding); ok {
			return t, true
		}
		return "", false
	case *ast.CallExpr:
		if returnType, ok := peripheralCallReturnType(node, scopeStack); ok {
			if returnType == "" {
				return "", false
			}
			return returnType, true
		}
		if ident, ok := node.Function.(*ast.Identifier); ok && ident.Name == "debugRead" {
			return "int32", true
		}
		if ident, ok := node.Function.(*ast.Identifier); ok && (ident.Name == "millis" || ident.Name == "random") {
			return "uint32", true
		}
		if ident, ok := node.Function.(*ast.Identifier); ok {
			switch ident.Name {
			case "abs":
				if len(node.Args) == 1 {
					if t, ok := inferLiteralType(node.Args[0], scopeStack); ok && isNumericType(t) {
						return t, true
					}
				}
				return "int32", true
			case "min", "max":
				if len(node.Args) == 2 {
					left, lok := inferLiteralType(node.Args[0], scopeStack)
					right, rok := inferLiteralType(node.Args[1], scopeStack)
					if lok && rok && isNumericType(left) && isNumericType(right) {
						return mergeNumericType(left, right), true
					}
				}
				return "int32", true
			case "clamp":
				if len(node.Args) == 3 {
					if t, ok := inferLiteralType(node.Args[0], scopeStack); ok && isNumericType(t) {
						return t, true
					}
				}
				return "int32", true
			case "map":
				return "int32", true
			}
		}
		if ident, ok := node.Function.(*ast.Identifier); ok && ident.Name == "pin" {
			return "int32", true
		}
		if sel, ok := node.Function.(*ast.SelectorExpr); ok {
			if isStringReceiver(sel.Object, scopeStack) && sel.Field == "charAt" {
				return "int32", true
			}
			if ident, ok := sel.Object.(*ast.Identifier); ok && scopeStack != nil {
				if binding, exists := lookup(scopeStack, ident.Name); exists && isArrayBinding(binding) {
					switch sel.Field {
					case "pop", "peek", "popFront":
						return arrayElemType(binding), true
					case "indexOf":
						return "int32", true
					}
				}
			}
		}
		if ident, ok := node.Function.(*ast.Identifier); ok && scopeStack != nil {
			if binding, exists := lookup(scopeStack, ident.Name); exists {
				if returnType, ok := functionReturnType(binding); ok && returnType != "void" {
					return returnType, true
				}
			}
		}
		return "", false
	case *ast.IndexExpr:
		if ident, ok := node.Object.(*ast.Identifier); ok && scopeStack != nil {
			if binding, exists := lookup(scopeStack, ident.Name); exists && isArrayBinding(binding) {
				return arrayElemType(binding), true
			}
		}
		return "", false
	case *ast.SelectorExpr:
		if _, ok := node.Object.(*ast.StringLiteral); ok && node.Field == "length" {
			return "int32", true
		}
		if ident, ok := node.Object.(*ast.Identifier); ok && scopeStack != nil {
			if binding, exists := lookup(scopeStack, ident.Name); exists {
				if isObjectBinding(binding) {
					return objectPropertyType(binding, node.Field)
				}
				if isArrayBinding(binding) {
					switch node.Field {
					case "length", "capacity":
						return "int32", true
					}
				}
				if t, ok := scalarBindingType(binding); ok && t == "string" && node.Field == "length" {
					return "int32", true
				}
			}
		}
		return "", false
	case *ast.ObjectLiteralExpr:
		return objectTypeFromLiteral(node, scopeStack), true
	case *ast.BinaryExpr:
		if node.Op == "&&" || node.Op == "||" || isEqualityOp(node.Op) || node.Op == "<" || node.Op == ">" || node.Op == "<=" || node.Op == ">=" {
			return "boolean", true
		}
		left, leftOK := inferLiteralType(node.Left, scopeStack)
		right, rightOK := inferLiteralType(node.Right, scopeStack)
		if leftOK && rightOK && isNumericType(left) && isNumericType(right) {
			return mergeNumericType(left, right), true
		}
		if node.Op == "=" || isAssignmentOp(node.Op) {
			return left, leftOK
		}
		return "", false
	case *ast.ConditionalExpr:
		thenType, thenOK := inferLiteralType(node.Then, scopeStack)
		elseType, elseOK := inferLiteralType(node.Else, scopeStack)
		if thenOK && elseOK {
			if isNumericType(thenType) && isNumericType(elseType) {
				return mergeNumericType(thenType, elseType), true
			}
			if thenType == elseType {
				return thenType, true
			}
		}
		return "", false
	case *ast.UnaryExpr:
		if node.Op == "!" {
			return "boolean", true
		}
		return inferLiteralType(node.Expr, scopeStack)
	default:
		return "", false
	}
}

func typeCompatible(expected string, actual string) bool {
	if expected == actual {
		return true
	}
	if isNumericType(expected) && isNumericType(actual) {
		return numericAssignable(expected, actual)
	}
	if strings.Contains(expected, ":") && strings.Contains(actual, ":") {
		return expected == actual
	}
	return false
}

// intLiteralValue returns the value of an integer (non-float) number literal,
// optionally negated by a unary minus (e.g. -128 parses as UnaryExpr).
func intLiteralValue(expr ast.Expr) (int64, bool) {
	negate := false
	if unary, ok := expr.(*ast.UnaryExpr); ok && unary.Op == "-" {
		negate = true
		expr = unary.Expr
	}
	lit, ok := expr.(*ast.NumberLiteral)
	if !ok || strings.Contains(lit.Value, ".") {
		return 0, false
	}
	v, err := strconv.ParseInt(lit.Value, 0, 64)
	if err != nil {
		return 0, false
	}
	if negate {
		v = -v
	}
	return v, true
}

// literalFitsType reports whether a literal expression is acceptable for a
// declared scalar type. Integer literals are typed int32 by default, so a
// literal is also accepted for other integer types when its value fits the
// target range (e.g. let count: uint32 = 100).
func literalFitsType(expr ast.Expr, declaredType string) bool {
	if v, ok := intLiteralValue(expr); ok {
		switch declaredType {
		case "int8":
			return v >= math.MinInt8 && v <= math.MaxInt8
		case "int16":
			return v >= math.MinInt16 && v <= math.MaxInt16
		case "int32":
			return v >= math.MinInt32 && v <= math.MaxInt32
		case "uint8":
			return v >= 0 && v <= math.MaxUint8
		case "uint16":
			return v >= 0 && v <= math.MaxUint16
		case "uint32":
			return v >= 0 && v <= math.MaxUint32
		case "float32", "number":
			return true
		default:
			return false
		}
	}
	if lit, ok := expr.(*ast.NumberLiteral); ok && strings.Contains(lit.Value, ".") {
		return declaredType == "float32" || declaredType == "number"
	}
	return false
}

func isNumericType(t string) bool {
	switch t {
	case "int8", "uint8", "int16", "uint16", "int32", "uint32", "float32", "number":
		return true
	default:
		return false
	}
}

func builtin(name string) bool {
	switch name {
	case "pin", "uart", "pwm", "adc", "spi", "i2c", "scheduler", "HIGH", "LOW", "printf", "debugRead", "delay", "delay_us", "millis", "random", "randomSeed", "abs", "min", "max", "clamp", "map":
		return true
	default:
		return false
	}
}

// isValueBuiltin reports whether a builtin name denotes a value rather than a
// callable or receiver. Only HIGH and LOW are values.
func isValueBuiltin(name string) bool {
	return name == "HIGH" || name == "LOW"
}

// isCallableBuiltin reports whether a builtin name can be used as a function.
// scheduler is a receiver, and HIGH/LOW are values.
func isCallableBuiltin(name string) bool {
	if !builtin(name) || isValueBuiltin(name) {
		return false
	}
	return name != "scheduler"
}

// checkBuiltinCall validates the argument shape of the debug builtins. printf is
// variadic: the format string must be a literal so the C compiler can check it,
// but the remaining arguments are passed through unchanged. delay and delay_us
// take exactly one numeric argument.
func checkBuiltinCall(call *ast.CallExpr, scopeStack []map[string]string) error {
	ident, ok := call.Function.(*ast.Identifier)
	if !ok {
		return nil
	}
	switch ident.Name {
	case "printf":
		if len(call.Args) == 0 {
			return fmt.Errorf("%d:%d: error: printf() expects a format string", call.Pos.Line, call.Pos.Column)
		}
		if _, ok := call.Args[0].(*ast.StringLiteral); !ok {
			return fmt.Errorf("%d:%d: error: printf() format argument must be a string literal", call.Pos.Line, call.Pos.Column)
		}
	case "millis", "random", "debugRead":
		if len(call.Args) != 0 {
			return fmt.Errorf("%d:%d: error: %s() expects no arguments, got %d", call.Pos.Line, call.Pos.Column, ident.Name, len(call.Args))
		}
	case "randomSeed":
		if len(call.Args) != 1 {
			return fmt.Errorf("%d:%d: error: randomSeed() expects exactly one argument, got %d", call.Pos.Line, call.Pos.Column, len(call.Args))
		}
		if t, known := inferLiteralType(call.Args[0], scopeStack); known && (t == "string" || t == "boolean" || strings.Contains(t, ":")) {
			return fmt.Errorf("%d:%d: error: randomSeed() expects a numeric argument, got %s", call.Pos.Line, call.Pos.Column, t)
		}
	case "abs":
		if len(call.Args) != 1 {
			return fmt.Errorf("%d:%d: error: abs() expects exactly one argument, got %d", call.Pos.Line, call.Pos.Column, len(call.Args))
		}
		return checkNumericBuiltinArgs("abs", call.Args, scopeStack, call.Pos)
	case "min", "max":
		if len(call.Args) != 2 {
			return fmt.Errorf("%d:%d: error: %s() expects exactly two arguments, got %d", call.Pos.Line, call.Pos.Column, ident.Name, len(call.Args))
		}
		return checkNumericBuiltinArgs(ident.Name, call.Args, scopeStack, call.Pos)
	case "clamp":
		if len(call.Args) != 3 {
			return fmt.Errorf("%d:%d: error: clamp() expects exactly three arguments, got %d", call.Pos.Line, call.Pos.Column, len(call.Args))
		}
		return checkNumericBuiltinArgs("clamp", call.Args, scopeStack, call.Pos)
	case "map":
		if len(call.Args) != 5 {
			return fmt.Errorf("%d:%d: error: map() expects exactly five arguments, got %d", call.Pos.Line, call.Pos.Column, len(call.Args))
		}
		return checkNumericBuiltinArgs("map", call.Args, scopeStack, call.Pos)
	case "delay", "delay_us":
		if len(call.Args) != 1 {
			return fmt.Errorf("%d:%d: error: %s() expects exactly one argument, got %d", call.Pos.Line, call.Pos.Column, ident.Name, len(call.Args))
		}
		if arg, ok := call.Args[0].(*ast.Identifier); ok && scopeStack != nil {
			if binding, exists := lookup(scopeStack, arg.Name); exists && peripheralKindOf(binding) != "" {
				return fmt.Errorf("%d:%d: error: %s() expects a numeric argument, got %s peripheral '%s'", call.Pos.Line, call.Pos.Column, ident.Name, peripheralKindOf(binding), arg.Name)
			}
		}
		if t, known := inferLiteralType(call.Args[0], scopeStack); known && (t == "string" || t == "boolean" || strings.Contains(t, ":")) {
			return fmt.Errorf("%d:%d: error: %s() expects a numeric argument, got %s", call.Pos.Line, call.Pos.Column, ident.Name, t)
		}
	}
	return nil
}

// isStringReceiver reports whether expr is a string literal or a binding whose
// scalar type is string.
func isStringReceiver(expr ast.Expr, scopeStack []map[string]string) bool {
	if _, ok := expr.(*ast.StringLiteral); ok {
		return true
	}
	if ident, ok := expr.(*ast.Identifier); ok && scopeStack != nil {
		if binding, exists := lookup(scopeStack, ident.Name); exists {
			if t, ok := scalarBindingType(binding); ok && t == "string" {
				return true
			}
		}
	}
	return false
}

// checkNumericBuiltinArgs validates that every argument to a math builtin is
// numeric. Unknown types are allowed so calls to user functions can be checked
// by their own return type.
func checkNumericBuiltinArgs(name string, args []ast.Expr, scopeStack []map[string]string, pos ast.Position) error {
	for i, arg := range args {
		if ident, ok := arg.(*ast.Identifier); ok && scopeStack != nil {
			if binding, exists := lookup(scopeStack, ident.Name); exists && peripheralKindOf(binding) != "" {
				return fmt.Errorf("%d:%d: error: %s() argument %d expects a number, got %s peripheral '%s'", pos.Line, pos.Column, name, i+1, peripheralKindOf(binding), ident.Name)
			}
		}
		if t, known := inferLiteralType(arg, scopeStack); known && !isNumericType(t) {
			return fmt.Errorf("%d:%d: error: %s() argument %d expects a number, got %s", pos.Line, pos.Column, name, i+1, t)
		}
	}
	return nil
}

// arrayCallVoid reports whether expr is a call to an array method that produces
// no value. These lower to void helper functions, so using one as a value would
// generate invalid C.
func arrayCallVoid(expr ast.Expr, scopeStack []map[string]string) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Function.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	ident, ok := sel.Object.(*ast.Identifier)
	if !ok || scopeStack == nil {
		return false
	}
	binding, exists := lookup(scopeStack, ident.Name)
	if !exists || !isArrayBinding(binding) {
		return false
	}
	switch sel.Field {
	case "clear", "fill", "reverse":
		return true
	default:
		return false
	}
}

// builtinCallVoid reports whether expr is a call to a builtin that produces no
// value. These lower to C functions or macros with void results, so using one
// as a value would generate invalid C.
func builtinCallVoid(expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	ident, ok := call.Function.(*ast.Identifier)
	if !ok {
		return false
	}
	switch ident.Name {
	case "printf", "delay", "delay_us", "randomSeed":
		return true
	default:
		return false
	}
}

func encodeScalarBinding(baseKind, t string) string {
	return fmt.Sprintf("scalar-%s-%s", baseKind, t)
}

func scalarBindingType(binding string) (string, bool) {
	parts := strings.SplitN(binding, "-", 3)
	if len(parts) != 3 || parts[0] != "scalar" {
		return "", false
	}
	return parts[2], true
}

func isSupportedType(t string) bool {
	if isNumericType(t) {
		return true
	}
	return t == "boolean" || t == "string"
}

func numericAssignable(expected, actual string) bool {
	switch expected {
	case "int8":
		return actual == "int8"
	case "uint8":
		return actual == "uint8"
	case "int16":
		return actual == "int8" || actual == "uint8" || actual == "int16"
	case "uint16":
		return actual == "uint8" || actual == "uint16"
	case "int32":
		return actual == "int8" || actual == "uint8" || actual == "int16" || actual == "uint16" || actual == "int32"
	case "uint32":
		return actual == "uint8" || actual == "uint16" || actual == "uint32"
	case "float32":
		return actual == "int8" || actual == "uint8" || actual == "int16" || actual == "uint16" || actual == "int32" || actual == "uint32" || actual == "float32"
	case "number":
		return isNumericType(actual)
	default:
		return false
	}
}

func isEqualityOp(op string) bool {
	switch op {
	case "==", "===", "!=", "!==":
		return true
	default:
		return false
	}
}

func isNumericOperator(op string) bool {
	switch op {
	case "+", "-", "*", "/", "%", "&", "|", "^", "<<", ">>":
		return true
	default:
		return false
	}
}

func isRelationalOperator(op string) bool {
	switch op {
	case "<", ">", "<=", ">=":
		return true
	default:
		return false
	}
}

func equalityComparable(left, right string) bool {
	if left == right {
		return true
	}
	if isNumericType(left) && isNumericType(right) {
		return true
	}
	return false
}

func returnTypeCompatible(expected, actual string) bool {
	if typeCompatible(expected, actual) || typeCompatible(actual, expected) {
		return true
	}
	return isNumericType(expected) && isNumericType(actual)
}

func mergeNumericType(a, b string) string {
	if a == "float32" || b == "float32" {
		return "float32"
	}
	// Match C's usual arithmetic conversions for 32-bit integers: an unsigned
	// 32-bit operand makes the result unsigned. This keeps millis() arithmetic
	// wrap-safe and lets elapsed-time bindings infer uint32.
	if a == "uint32" || b == "uint32" {
		return "uint32"
	}
	return "int32"
}
