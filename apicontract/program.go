package apicontract

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

// Program is the type-checked host source the contract is derived from.
type Program struct {
	modulePath string
	fset       *token.FileSet
	pkgs       map[string]*packages.Package
	decls      map[*types.Func]*ast.FuncDecl
	owners     map[ast.Node]*packages.Package
}

func loadProgram(dir string, cfg Config) (*Program, error) {
	patterns, err := packagePatterns(dir, cfg)
	if err != nil {
		return nil, err
	}
	if len(cfg.ExcludePackages) > 0 {
		excluded := map[string]bool{}
		for _, ep := range cfg.ExcludePackages {
			excluded[resolvePkgPath(cfg.ModulePath, ep)] = true
		}
		listed, err := packages.Load(&packages.Config{Mode: packages.NeedName, Dir: dir}, patterns...)
		if err != nil {
			return nil, err
		}
		var filtered []string
		for _, pkg := range listed {
			if !excluded[pkg.PkgPath] {
				filtered = append(filtered, pkg.PkgPath)
			}
		}
		patterns = filtered
	}

	loadCfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
			packages.NeedTypes | packages.NeedTypesInfo | packages.NeedModule,
		Dir: dir,
	}
	pkgs, err := packages.Load(loadCfg, patterns...)
	if err != nil {
		return nil, err
	}
	p := &Program{
		modulePath: cfg.ModulePath,
		pkgs:       map[string]*packages.Package{},
		decls:      map[*types.Func]*ast.FuncDecl{},
		owners:     map[ast.Node]*packages.Package{},
	}
	var errs []string
	for _, pkg := range pkgs {
		for _, e := range pkg.Errors {
			errs = append(errs, e.Error())
		}
		p.fset = pkg.Fset
		p.pkgs[pkg.PkgPath] = pkg
		for _, file := range pkg.Syntax {
			for _, decl := range file.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				if fn, ok := pkg.TypesInfo.Defs[fd.Name].(*types.Func); ok {
					p.decls[fn] = fd
					p.owners[fd] = pkg
				}
			}
			ast.Inspect(file, func(n ast.Node) bool {
				if lit, ok := n.(*ast.FuncLit); ok {
					p.owners[lit] = pkg
				}
				return true
			})
		}
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("load host packages:\n%s", strings.Join(errs, "\n"))
	}
	return p, nil
}

func packagePatterns(dir string, cfg Config) ([]string, error) {
	if len(cfg.LoadPatterns) > 0 {
		return append([]string{}, cfg.LoadPatterns...), nil
	}
	if len(cfg.ExcludeInternalDirs) == 0 {
		return []string{"./internal/..."}, nil
	}
	skip := map[string]bool{}
	for _, d := range cfg.ExcludeInternalDirs {
		skip[d] = true
	}
	dirs, err := os.ReadDir(filepath.Join(dir, "internal"))
	if err != nil {
		return nil, err
	}
	var patterns []string
	for _, d := range dirs {
		if d.IsDir() && !skip[d.Name()] {
			patterns = append(patterns, "./internal/"+d.Name()+"/...")
		}
	}
	return patterns, nil
}

// ModulePath returns the target host module path.
func (p *Program) ModulePath() string { return p.modulePath }

// Fset returns the shared token.FileSet for loaded packages.
func (p *Program) Fset() *token.FileSet { return p.fset }

// Package returns the loaded package for importPath (full or relative to ModulePath).
func (p *Program) Package(importPath string) *packages.Package {
	return p.pkgs[resolvePkgPath(p.modulePath, importPath)]
}

// PackageOf returns the loaded package owning AST node n.
func (p *Program) PackageOf(n ast.Node) *packages.Package { return p.owners[n] }

// FuncDecl returns the parsed declaration of fn if it belongs to a loaded package.
func (p *Program) FuncDecl(fn *types.Func) *ast.FuncDecl { return p.decls[fn] }

// Method finds a declared method by package path (full or relative), receiver
// type name, and method name. When typeName is empty, looks up a package-level
// function instead.
func (p *Program) Method(pkgPath, typeName, name string) (*types.Func, *ast.FuncDecl) {
	pkg := p.Package(pkgPath)
	if pkg == nil {
		return nil, nil
	}
	if typeName == "" {
		fn, ok := pkg.Types.Scope().Lookup(name).(*types.Func)
		if !ok {
			return nil, nil
		}
		return fn, p.decls[fn]
	}
	obj := pkg.Types.Scope().Lookup(typeName)
	if obj == nil {
		return nil, nil
	}
	named, ok := obj.Type().(*types.Named)
	if !ok {
		return nil, nil
	}
	for i := 0; i < named.NumMethods(); i++ {
		if m := named.Method(i); m.Name() == name {
			return m, p.decls[m]
		}
	}
	return nil, nil
}

// ConcreteMethod resolves an interface method to the unique concrete host type
// implementing it across loaded packages, or nil if none or ambiguous.
func (p *Program) ConcreteMethod(fn *types.Func) *types.Func {
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return nil
	}
	iface, ok := sig.Recv().Type().Underlying().(*types.Interface)
	if !ok {
		return nil
	}
	var found []*types.Func
	for _, path := range sortedKeys(p.pkgs) {
		scope := p.pkgs[path].Types.Scope()
		for _, name := range scope.Names() {
			tn, ok := scope.Lookup(name).(*types.TypeName)
			if !ok {
				continue
			}
			named, ok := tn.Type().(*types.Named)
			if !ok || types.IsInterface(named) || !types.Implements(types.NewPointer(named), iface) {
				continue
			}
			for i := 0; i < named.NumMethods(); i++ {
				if m := named.Method(i); m.Name() == fn.Name() && p.decls[m] != nil {
					found = append(found, m)
				}
			}
		}
	}
	if len(found) == 1 {
		return found[0]
	}
	return nil
}

// FindType resolves a qualified type ("import/path.Name") in any loaded
// package or transitive import.
func (p *Program) FindType(qualified string) (types.Type, error) {
	i := strings.LastIndex(qualified, ".")
	if i <= 0 || i == len(qualified)-1 {
		return nil, fmt.Errorf("invalid qualified type %q", qualified)
	}
	pkgPath, name := qualified[:i], qualified[i+1:]
	seen := map[*types.Package]bool{}
	var search func(pkg *types.Package) types.Type
	search = func(pkg *types.Package) types.Type {
		if seen[pkg] {
			return nil
		}
		seen[pkg] = true
		if pkg.Path() == pkgPath {
			if obj := pkg.Scope().Lookup(name); obj != nil {
				return obj.Type()
			}
		}
		for _, imp := range pkg.Imports() {
			if t := search(imp); t != nil {
				return t
			}
		}
		return nil
	}
	for _, path := range sortedKeys(p.pkgs) {
		if t := search(p.pkgs[path].Types); t != nil {
			return t, nil
		}
	}
	return nil, fmt.Errorf("type %s not found", qualified)
}

// StringSliceField extracts sorted string-constant elements from a composite
// literal assigned to fieldName inside the named package function.
func (p *Program) StringSliceField(pkgPath, funcName, fieldName string) ([]string, error) {
	_, decl := p.Method(pkgPath, "", funcName)
	if decl == nil {
		return nil, fmt.Errorf("function %s.%s not found", resolvePkgPath(p.modulePath, pkgPath), funcName)
	}
	info := p.PackageOf(decl).TypesInfo
	var out []string
	var fieldErr error
	ast.Inspect(decl.Body, func(n ast.Node) bool {
		if fieldErr != nil {
			return false
		}
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}
		if id, ok := kv.Key.(*ast.Ident); !ok || id.Name != fieldName {
			return true
		}
		lit, ok := ast.Unparen(kv.Value).(*ast.CompositeLit)
		if !ok {
			fieldErr = fmt.Errorf("%s.%s: %s must be a slice composite literal", pkgPath, funcName, fieldName)
			return false
		}
		for _, elt := range lit.Elts {
			pattern, ok := ConstString(info, elt)
			if !ok {
				fieldErr = fmt.Errorf("%s.%s: %s elements must be string constants", pkgPath, funcName, fieldName)
				return false
			}
			out = append(out, pattern)
		}
		return false
	})
	if fieldErr != nil {
		return nil, fieldErr
	}
	sort.Strings(out)
	return out, nil
}

// selfValidating reports whether t declares Validate() delegating to one of
// validateFuncs.
func (p *Program) selfValidating(t *types.Named, validateFuncs map[string]bool) bool {
	for _, typ := range []types.Type{t, types.NewPointer(t)} {
		ms := types.NewMethodSet(typ)
		for i := 0; i < ms.Len(); i++ {
			fn, ok := ms.At(i).Obj().(*types.Func)
			if !ok || fn.Name() != "Validate" {
				continue
			}
			decl := p.decls[fn]
			if decl == nil {
				continue
			}
			found := false
			ast.Inspect(decl.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok && validateFuncs[FuncName(CalleeFunc(p.PackageOf(decl).TypesInfo, call))] {
					found = true
				}
				return !found
			})
			return found
		}
	}
	return false
}

// PackageConstString looks up an exported or package-scoped string constant.
func PackageConstString(pkg *types.Package, name string) (string, bool) {
	if pkg == nil {
		return "", false
	}
	c, ok := pkg.Scope().Lookup(name).(*types.Const)
	if !ok || c.Val() == nil || c.Val().Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(c.Val()), true
}

// CalleeFunc resolves the statically known function or concrete method a call invokes.
func CalleeFunc(info *types.Info, call *ast.CallExpr) *types.Func {
	fun := ast.Unparen(call.Fun)
	if ix, ok := fun.(*ast.IndexExpr); ok {
		fun = ix.X
	}
	if ix, ok := fun.(*ast.IndexListExpr); ok {
		fun = ix.X
	}
	switch f := fun.(type) {
	case *ast.Ident:
		fn, _ := info.Uses[f].(*types.Func)
		return fn
	case *ast.SelectorExpr:
		if sel, ok := info.Selections[f]; ok {
			fn, _ := sel.Obj().(*types.Func)
			return fn
		}
		fn, _ := info.Uses[f.Sel].(*types.Func)
		return fn
	}
	return nil
}

// CalleeIdent returns the identifier naming a (possibly generic-instantiated) callee.
func CalleeIdent(call *ast.CallExpr) *ast.Ident {
	fun := ast.Unparen(call.Fun)
	if ix, ok := fun.(*ast.IndexListExpr); ok {
		fun = ix.X
	}
	if ix, ok := fun.(*ast.IndexExpr); ok {
		fun = ix.X
	}
	if sel, ok := fun.(*ast.SelectorExpr); ok {
		return sel.Sel
	}
	id, _ := fun.(*ast.Ident)
	return id
}

// FuncName returns the fully-qualified Go name of fn, or "".
func FuncName(fn *types.Func) string {
	if fn == nil {
		return ""
	}
	return fn.FullName()
}

// ConstString evaluates e to a compile-time string constant.
func ConstString(info *types.Info, e ast.Expr) (string, bool) {
	tv, ok := info.Types[e]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(tv.Value), true
}

// ConstInt evaluates e to a compile-time integer constant.
func ConstInt(info *types.Info, e ast.Expr) (int, bool) {
	tv, ok := info.Types[e]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.Int {
		return 0, false
	}
	v, ok := constant.Int64Val(tv.Value)
	return int(v), ok
}

// Known permission-builder type paths inspected purely by string name (no imports).
const (
	authkitConfigPkg         = "github.com/open-rails/authkit/config"
	authkitInternalConfigPkg = "github.com/open-rails/authkit/internal/config"
	contentKitAccessPkg      = "github.com/open-rails/contentkit/access"
)

func isAuthKitRootDef(t types.Type) bool {
	return isNamed(t, authkitConfigPkg, "RootDef") || isNamed(t, authkitInternalConfigPkg, "RootDef")
}

// PermText resolves the permission string of e: a string constant, a
// string(...) conversion, a catalog variable declared as
// root.Permission("resource", "action"), a ContentKit access.Permission
// conversion, or an AuthKit built-in selector (root.Users.Read).
func (p *Program) PermText(info *types.Info, e ast.Expr) (string, bool) {
	return p.permTextSeen(info, e, map[*types.Var]bool{})
}

func (p *Program) permTextSeen(info *types.Info, e ast.Expr, seen map[*types.Var]bool) (string, bool) {
	if s, ok := ConstString(info, e); ok {
		return s, true
	}
	if call, ok := ast.Unparen(e).(*ast.CallExpr); ok && len(call.Args) == 1 {
		if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok && id.Name == "string" {
			return p.permTextSeen(info, call.Args[0], seen)
		}
	}
	var id *ast.Ident
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		id = x
	case *ast.SelectorExpr:
		id = x.Sel
	default:
		return "", false
	}
	v, ok := info.Uses[id].(*types.Var)
	if !ok || v.Pkg() == nil || seen[v] {
		return "", false
	}
	seen[v] = true
	pkg := p.pkgs[v.Pkg().Path()]
	if pkg == nil {
		return "", false
	}
	for _, file := range pkg.Syntax {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if pkg.TypesInfo.Defs[name] == v && i < len(vs.Values) {
						return p.permExprSeen(pkg.TypesInfo, vs.Values[i], seen)
					}
				}
			}
		}
	}
	return "", false
}

func (p *Program) permExprSeen(info *types.Info, e ast.Expr, seen map[*types.Var]bool) (string, bool) {
	switch x := ast.Unparen(e).(type) {
	case *ast.CallExpr:
		if len(x.Args) == 1 && isNamed(info.TypeOf(x.Args[0]), contentKitAccessPkg, "Permission") {
			return ConstString(info, x.Args[0])
		}
		sel, ok := x.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Permission" || len(x.Args) != 2 || !isAuthKitRootDef(info.TypeOf(sel.X)) {
			return "", false
		}
		resource, ok1 := ConstString(info, x.Args[0])
		action, ok2 := ConstString(info, x.Args[1])
		return "root:" + resource + ":" + action, ok1 && ok2
	case *ast.SelectorExpr:
		if inner, ok := x.X.(*ast.SelectorExpr); ok && isAuthKitRootDef(info.TypeOf(inner.X)) {
			return "root:" + strings.ToLower(inner.Sel.Name) + ":" + strings.ToLower(x.Sel.Name), true
		}
		return p.permTextSeen(info, x, seen)
	case *ast.Ident:
		return p.permTextSeen(info, x, seen)
	}
	return "", false
}

func isNamed(t types.Type, pkgPath, name string) bool {
	if t == nil {
		return false
	}
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := types.Unalias(t).(*types.Named)
	if !ok || n.Obj().Pkg() == nil {
		return false
	}
	return n.Obj().Pkg().Path() == pkgPath && n.Obj().Name() == name
}

func isGinContext(t types.Type) bool { return isNamed(t, "github.com/gin-gonic/gin", "Context") }

func (p *Program) shortPkg(path string) string {
	return strings.TrimPrefix(strings.TrimPrefix(path, p.modulePath+"/"), "github.com/")
}
