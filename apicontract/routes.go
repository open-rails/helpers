package apicontract

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

const ginPkg = "github.com/gin-gonic/gin"

// RouteGroup represents a gin router or route group with its accumulated path
// prefix and middleware stack during route interpretation.
type RouteGroup struct {
	prefix string
	mws    []Middleware
}

// Prefix returns the accumulated URL path prefix of the router group.
func (g *RouteGroup) Prefix() string {
	if g == nil {
		return ""
	}
	return g.prefix
}

// RouteContext provides AST/type helpers to Config.ClassifyMiddleware and
// Config.MatchMountCall callbacks.
type RouteContext struct {
	in  *routeInterp
	env *routeEnv
}

// Program returns the loaded host Program.
func (rc *RouteContext) Program() *Program { return rc.in.p }

// Package returns the package currently being interpreted.
func (rc *RouteContext) Package() *packages.Package { return rc.env.pkg }

// TypesInfo returns type information for the current package.
func (rc *RouteContext) TypesInfo() *types.Info { return rc.env.pkg.TypesInfo }

// Pos resolves a token position in the program's FileSet.
func (rc *RouteContext) Pos(pos token.Pos) token.Position { return rc.in.p.fset.Position(pos) }

// StringArg resolves a constant string, a string(...) conversion, a bound
// closure parameter, or a permission catalog variable.
func (rc *RouteContext) StringArg(e ast.Expr) (string, bool) { return rc.in.str(rc.env, e) }

// PermText resolves a permission expression (constant string, bound closure
// parameter, or AuthKit/ContentKit permission catalog variable).
func (rc *RouteContext) PermText(e ast.Expr) (string, bool) { return rc.in.str(rc.env, e) }

// Group evaluates e to the gin router group it denotes, or nil.
func (rc *RouteContext) Group(e ast.Expr) *RouteGroup { return rc.in.groupExpr(rc.env, e) }

// FollowReturnedMiddleware inspects fn's body for return statements returning
// middleware calls and classifies each via Config.ClassifyMiddleware.
func (rc *RouteContext) FollowReturnedMiddleware(fn *types.Func) []Middleware {
	if fn == nil {
		return nil
	}
	decl := rc.in.p.decls[fn]
	if decl == nil || rc.in.mwVisiting[decl] {
		return nil
	}
	rc.in.mwVisiting[decl] = true
	defer delete(rc.in.mwVisiting, decl)
	childEnv := newRouteEnv(rc.in.p.PackageOf(decl), nil, rc.env.origin)
	var out []Middleware
	ast.Inspect(decl.Body, func(n ast.Node) bool {
		if ret, ok := n.(*ast.ReturnStmt); ok {
			for _, r := range ret.Results {
				if c, ok := ast.Unparen(r).(*ast.CallExpr); ok {
					out = append(out, rc.in.classifyMiddleware(childEnv, c)...)
				}
			}
		}
		return true
	})
	return out
}

type handlerRef struct {
	name   string   // stable display name
	node   ast.Node // *ast.FuncDecl or *ast.FuncLit; nil when opaque
	opaque string   // non-empty for wrapped http.Handlers (upstream mounts)
}

type registration struct {
	method  string
	path    string // gin syntax
	mws     []Middleware
	handler handlerRef
	origin  string
}

type routeInterp struct {
	p          *Program
	cfg        Config
	followPkgs map[string]bool
	engine     *RouteGroup
	routes     []registration
	visiting   map[*ast.FuncDecl]bool
	mwVisiting map[*ast.FuncDecl]bool
}

type routeEnv struct {
	pkg      *packages.Package
	groups   map[types.Object]*RouteGroup
	closures map[types.Object]*ast.FuncLit // local helpers returning groups
	strs     map[types.Object]string       // closure parameters bound to constants
	origin   string
}

func newRouteEnv(pkg *packages.Package, groups map[types.Object]*RouteGroup, origin string) *routeEnv {
	if groups == nil {
		groups = map[types.Object]*RouteGroup{}
	}
	return &routeEnv{
		pkg:      pkg,
		groups:   groups,
		closures: map[types.Object]*ast.FuncLit{},
		strs:     map[types.Object]string{},
		origin:   origin,
	}
}

var ginRouteMethods = map[string]string{
	"GET": "GET", "POST": "POST", "PUT": "PUT", "PATCH": "PATCH",
	"DELETE": "DELETE", "HEAD": "HEAD", "OPTIONS": "OPTIONS", "Any": "ANY",
}

// registeredRoutes interprets cfg.Entrypoint and everything it calls inside
// cfg.RoutePackages, recording each gin registration with its accumulated
// middleware.
func registeredRoutes(p *Program, cfg Config) ([]registration, error) {
	fn, decl := p.Method(cfg.Entrypoint.Package, cfg.Entrypoint.Type, cfg.Entrypoint.Method)
	if decl == nil {
		if cfg.Entrypoint.Type == "" {
			return nil, fmt.Errorf("%s.%s not found", cfg.Entrypoint.Package, cfg.Entrypoint.Method)
		}
		return nil, fmt.Errorf("(*%s.%s).%s not found", cfg.Entrypoint.Package, cfg.Entrypoint.Type, cfg.Entrypoint.Method)
	}
	follow := map[string]bool{}
	for _, pkg := range cfg.RoutePackages {
		follow[pkg] = true
	}
	in := &routeInterp{
		p:          p,
		cfg:        cfg,
		followPkgs: follow,
		engine:     &RouteGroup{},
		visiting:   map[*ast.FuncDecl]bool{},
		mwVisiting: map[*ast.FuncDecl]bool{},
	}
	in.run(decl, fn, map[types.Object]*RouteGroup{})
	sort.SliceStable(in.routes, func(i, j int) bool {
		if in.routes[i].path != in.routes[j].path {
			return in.routes[i].path < in.routes[j].path
		}
		return in.routes[i].method < in.routes[j].method
	})
	seen := map[string]bool{}
	for _, r := range in.routes {
		key := r.method + " " + r.path
		if seen[key] {
			return nil, fmt.Errorf("route %s registered twice", key)
		}
		seen[key] = true
	}
	return in.routes, nil
}

func (in *routeInterp) run(decl *ast.FuncDecl, fn *types.Func, groups map[types.Object]*RouteGroup) {
	if in.visiting[decl] {
		return
	}
	in.visiting[decl] = true
	defer delete(in.visiting, decl)
	in.stmts(newRouteEnv(in.p.PackageOf(decl), groups, FuncName(fn)), decl.Body.List)
}

func (in *routeInterp) stmts(env *routeEnv, list []ast.Stmt) {
	for _, s := range list {
		in.stmt(env, s)
	}
}

func (in *routeInterp) stmt(env *routeEnv, s ast.Stmt) {
	switch s := s.(type) {
	case *ast.AssignStmt:
		if len(s.Lhs) == len(s.Rhs) {
			for i, rhs := range s.Rhs {
				if lit, ok := ast.Unparen(rhs).(*ast.FuncLit); ok {
					if id, ok := s.Lhs[i].(*ast.Ident); ok && isGroupType(env.pkg.TypesInfo.TypeOf(lit)) {
						env.closures[env.pkg.TypesInfo.ObjectOf(id)] = lit
						continue
					}
				}
				if g := in.groupExpr(env, rhs); g != nil {
					if id, ok := s.Lhs[i].(*ast.Ident); ok {
						if obj := env.pkg.TypesInfo.ObjectOf(id); obj != nil {
							env.groups[obj] = g
						}
					}
					continue
				}
				in.expr(env, rhs)
			}
			return
		}
		for _, rhs := range s.Rhs {
			in.expr(env, rhs)
		}
	case *ast.ExprStmt:
		in.expr(env, s.X)
	case *ast.BlockStmt:
		in.stmts(env, s.List)
	case *ast.IfStmt:
		if s.Init != nil {
			in.stmt(env, s.Init)
		}
		in.expr(env, s.Cond)
		in.stmts(env, s.Body.List)
		if s.Else != nil {
			in.stmt(env, s.Else)
		}
	case *ast.ReturnStmt:
		for _, r := range s.Results {
			in.expr(env, r)
		}
	case *ast.ForStmt:
		in.stmts(env, s.Body.List)
	case *ast.RangeStmt:
		in.stmts(env, s.Body.List)
	}
}

func (in *routeInterp) expr(env *routeEnv, e ast.Expr) {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok {
		return
	}
	info := env.pkg.TypesInfo
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
		if recv := in.groupExpr(env, sel.X); recv != nil {
			switch name := sel.Sel.Name; {
			case ginRouteMethods[name] != "":
				in.register(env, recv, ginRouteMethods[name], call)
				return
			case name == "Match":
				if len(call.Args) < 3 {
					panic(fmt.Sprintf("%s: incomplete gin.Match registration", in.p.fset.Position(call.Pos())))
				}
				methods, ok := ast.Unparen(call.Args[0]).(*ast.CompositeLit)
				if !ok {
					panic(fmt.Sprintf("%s: non-literal gin.Match methods", in.p.fset.Position(call.Pos())))
				}
				methodCall := *call
				methodCall.Args = call.Args[1:]
				for _, expr := range methods.Elts {
					method, ok := ConstString(info, expr)
					if !ok || method == "" {
						panic(fmt.Sprintf("%s: non-constant gin.Match method", in.p.fset.Position(expr.Pos())))
					}
					in.register(env, recv, method, &methodCall)
				}
				return
			case name == "Use":
				recv.mws = append(recv.mws, in.middlewares(env, call.Args)...)
				return
			case name == "NoRoute":
				in.routes = append(in.routes, registration{method: "ANY", path: "*", origin: env.origin})
				return
			}
		}
	}
	for _, arg := range call.Args {
		in.expr(env, arg)
	}
	fn := CalleeFunc(info, call)
	if in.cfg.MatchMountCall != nil {
		rc := &RouteContext{in: in, env: env}
		if mounts, handled := in.cfg.MatchMountCall(rc, fn, call); handled {
			for _, mr := range mounts {
				var mws []Middleware
				if mr.Group != nil {
					mws = append(mws, mr.Group.mws...)
				}
				in.routes = append(in.routes, registration{
					method:  mr.Method,
					path:    mr.Path,
					mws:     mws,
					handler: handlerRef{name: mr.Name, opaque: mr.Opaque},
					origin:  env.origin,
				})
			}
			return
		}
	}
	decl := in.p.decls[fn]
	if decl == nil || fn == nil || fn.Pkg() == nil || !in.followPkgs[fn.Pkg().Path()] {
		return
	}
	params := map[types.Object]*RouteGroup{}
	sig := fn.Type().(*types.Signature)
	for i, arg := range call.Args {
		if i >= sig.Params().Len() {
			break
		}
		if g := in.groupExpr(env, arg); g != nil {
			params[sig.Params().At(i)] = g
		}
	}
	in.run(decl, fn, params)
}

// isGroupType reports a func type returning a gin router group.
func isGroupType(t types.Type) bool {
	sig, ok := t.(*types.Signature)
	if !ok || sig.Results().Len() != 1 {
		return false
	}
	r := sig.Results().At(0).Type()
	return isNamed(r, ginPkg, "RouterGroup") || isNamed(r, ginPkg, "IRoutes")
}

// groupExpr evaluates e to the router group it denotes, or nil.
func (in *routeInterp) groupExpr(env *routeEnv, e ast.Expr) *RouteGroup {
	e = ast.Unparen(e)
	info := env.pkg.TypesInfo
	if t := info.TypeOf(e); t != nil && isNamed(t, ginPkg, "Engine") {
		return in.engine
	}
	switch e := e.(type) {
	case *ast.Ident:
		return env.groups[info.ObjectOf(e)]
	case *ast.CallExpr:
		if id, ok := ast.Unparen(e.Fun).(*ast.Ident); ok {
			if lit := env.closures[info.ObjectOf(id)]; lit != nil {
				return in.closureGroup(env, lit, e.Args)
			}
		}
		sel, ok := ast.Unparen(e.Fun).(*ast.SelectorExpr)
		if !ok {
			return nil
		}
		parent := in.groupExpr(env, sel.X)
		if parent == nil {
			return nil
		}
		switch sel.Sel.Name {
		case "Group":
			prefix, ok := ConstString(info, e.Args[0])
			if !ok {
				return nil
			}
			return &RouteGroup{
				prefix: joinRoutePath(parent.prefix, prefix),
				mws:    append(append([]Middleware{}, parent.mws...), in.middlewares(env, e.Args[1:])...),
			}
		case "Use":
			parent.mws = append(parent.mws, in.middlewares(env, e.Args)...)
			return parent
		}
	}
	return nil
}

// closureGroup evaluates a local `func(perm) gin.IRoutes { return g.Group("").Use(...) }`.
func (in *routeInterp) closureGroup(env *routeEnv, lit *ast.FuncLit, args []ast.Expr) *RouteGroup {
	child := newRouteEnv(env.pkg, env.groups, env.origin)
	child.closures = env.closures
	for k, v := range env.strs {
		child.strs[k] = v
	}
	i := 0
	for _, field := range lit.Type.Params.List {
		for _, name := range field.Names {
			if i < len(args) {
				if v, ok := in.str(env, args[i]); ok {
					child.strs[env.pkg.TypesInfo.ObjectOf(name)] = v
				}
			}
			i++
		}
	}
	for _, st := range lit.Body.List {
		if ret, ok := st.(*ast.ReturnStmt); ok && len(ret.Results) == 1 {
			return in.groupExpr(child, ret.Results[0])
		}
	}
	return nil
}

// str resolves a constant string, a bound closure parameter, string(param), or
// a permission catalog variable.
func (in *routeInterp) str(env *routeEnv, e ast.Expr) (string, bool) {
	e = ast.Unparen(e)
	if v, ok := ConstString(env.pkg.TypesInfo, e); ok {
		return v, true
	}
	if call, ok := e.(*ast.CallExpr); ok && len(call.Args) == 1 {
		if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok && id.Name == "string" {
			return in.str(env, call.Args[0])
		}
	}
	if id, ok := e.(*ast.Ident); ok {
		if v, ok := env.strs[env.pkg.TypesInfo.ObjectOf(id)]; ok {
			return v, true
		}
	}
	return in.p.PermText(env.pkg.TypesInfo, e)
}

func (in *routeInterp) register(env *routeEnv, g *RouteGroup, method string, call *ast.CallExpr) {
	rel, ok := ConstString(env.pkg.TypesInfo, call.Args[0])
	if !ok {
		panic(fmt.Sprintf("%s: non-constant route path", in.p.fset.Position(call.Pos())))
	}
	n := len(call.Args)
	in.routes = append(in.routes, registration{
		method:  method,
		path:    joinRoutePath(g.prefix, rel),
		mws:     append(append([]Middleware{}, g.mws...), in.middlewares(env, call.Args[1:n-1])...),
		handler: in.handler(env, call.Args[n-1]),
		origin:  env.origin,
	})
}

// joinRoutePath mirrors gin's joinPaths.
func joinRoutePath(abs, rel string) string {
	if rel == "" {
		return abs
	}
	joined := path.Join("/"+strings.TrimPrefix(abs, "/"), rel)
	if strings.HasSuffix(rel, "/") && !strings.HasSuffix(joined, "/") {
		joined += "/"
	}
	return joined
}

func (in *routeInterp) middlewares(env *routeEnv, args []ast.Expr) []Middleware {
	var out []Middleware
	for _, arg := range args {
		call, ok := ast.Unparen(arg).(*ast.CallExpr)
		if !ok {
			continue
		}
		out = append(out, in.classifyMiddleware(env, call)...)
	}
	return out
}

func (in *routeInterp) classifyMiddleware(env *routeEnv, call *ast.CallExpr) []Middleware {
	if in.cfg.ClassifyMiddleware == nil {
		return nil
	}
	fn := CalleeFunc(env.pkg.TypesInfo, call)
	if fn == nil {
		return nil
	}
	return in.cfg.ClassifyMiddleware(&RouteContext{in: in, env: env}, fn, call)
}

func (in *routeInterp) handler(env *routeEnv, e ast.Expr) handlerRef {
	info := env.pkg.TypesInfo
	switch h := ast.Unparen(e).(type) {
	case *ast.FuncLit:
		pos := in.p.fset.Position(h.Pos())
		return handlerRef{name: fmt.Sprintf("%s.func@%d", in.p.shortPkg(env.pkg.PkgPath), pos.Line), node: h}
	case *ast.Ident:
		if fn, ok := info.Uses[h].(*types.Func); ok {
			if decl := in.p.decls[fn]; decl != nil {
				return handlerRef{name: in.handlerName(fn), node: decl}
			}
		}
	case *ast.SelectorExpr:
		if sel, ok := info.Selections[h]; ok {
			fn, ok := sel.Obj().(*types.Func)
			if !ok {
				break
			}
			if types.IsInterface(sel.Recv()) {
				var resolved *types.Func
				if in.cfg.ResolveInterfaceMethod != nil {
					resolved = in.cfg.ResolveInterfaceMethod(in.p, fn)
				}
				if resolved == nil {
					resolved = in.p.ConcreteMethod(fn)
				}
				if resolved != nil {
					fn = resolved
				}
			}
			if decl := in.p.decls[fn]; decl != nil {
				return handlerRef{name: in.handlerName(fn), node: decl}
			}
		} else if fn, ok := info.Uses[h.Sel].(*types.Func); ok {
			if decl := in.p.decls[fn]; decl != nil {
				return handlerRef{name: in.handlerName(fn), node: decl}
			}
		}
	case *ast.CallExpr:
		fn := CalleeFunc(info, h)
		if decl := in.p.decls[fn]; decl != nil {
			// Host factories such as staticRedirect(target) return the handler closure.
			for _, st := range decl.Body.List {
				if ret, ok := st.(*ast.ReturnStmt); ok && len(ret.Results) == 1 {
					if lit, ok := ast.Unparen(ret.Results[0]).(*ast.FuncLit); ok {
						return handlerRef{name: in.handlerName(fn), node: lit}
					}
				}
			}
		}
		return handlerRef{name: FuncName(fn), opaque: FuncName(fn)}
	}
	panic(fmt.Sprintf("%s: unsupported handler expression", in.p.fset.Position(e.Pos())))
}

func (in *routeInterp) handlerName(fn *types.Func) string {
	return strings.ReplaceAll(fn.FullName(), in.p.modulePath+"/", "")
}
