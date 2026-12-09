package apicontract

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"reflect"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

const ginapiResponsePkg = "github.com/doujins-org/ginapi/response"

var defaultStatusFieldTypes = map[string][]int{
	"github.com/open-rails/authkit/auth.Refusal":           {401, 403, 503},
	"*github.com/open-rails/openrails/billing.StatusError": {400, 401, 402, 403, 404, 409, 410, 413, 415, 422, 429, 500, 502, 503, 504},
}

// HandlerContext exposes handler analysis state to Config.AnalyzeCall.
type HandlerContext struct {
	a     *handlerAnalyzer
	facts *handlerFacts
	sc    *scope
}

// Program returns the loaded host Program.
func (hc *HandlerContext) Program() *Program { return hc.a.p }

// Package returns the package of the currently analyzed function.
func (hc *HandlerContext) Package() *packages.Package { return hc.sc.pkg }

// TypesInfo returns type information for the current package.
func (hc *HandlerContext) TypesInfo() *types.Info { return hc.sc.pkg.TypesInfo }

// TypeOf resolves the concrete type of e within the current call scope
// (substituting interface parameters and generic type arguments).
func (hc *HandlerContext) TypeOf(e ast.Expr) types.Type { return hc.a.typeOf(hc.sc, e) }

// TypeArgs returns the generic type arguments of an instantiated call.
func (hc *HandlerContext) TypeArgs(call *ast.CallExpr) *types.TypeList {
	inst, ok := hc.sc.pkg.TypesInfo.Instances[CalleeIdent(call)]
	if !ok {
		return nil
	}
	return inst.TypeArgs
}

// AddPathType records a bound URI struct type for path parameter constraints.
func (hc *HandlerContext) AddPathType(t types.Type) {
	hc.facts.pathTypes = append(hc.facts.pathTypes, t)
}

// AddQueryStruct records query parameters derived from a form-tagged struct.
func (hc *HandlerContext) AddQueryStruct(t types.Type) { hc.a.addQueryStruct(hc.facts, t) }

// SetBody records the JSON request body Go type.
func (hc *HandlerContext) SetBody(t types.Type) { hc.facts.body = t }

// AddValidated marks a request type as validated via `validate:"..."` tags.
func (hc *HandlerContext) AddValidated(t types.Type) {
	hc.facts.validated = append(hc.facts.validated, deref(t))
}

// AddJSONResponse records a JSON response body type for the given HTTP statuses.
func (hc *HandlerContext) AddJSONResponse(statuses []int, t types.Type) {
	hc.facts.addJSON(statuses, t)
}

// AddContentResponse records a non-JSON (or empty, when contentType=="") response.
func (hc *HandlerContext) AddContentResponse(statuses []int, contentType string) {
	hc.facts.addContent(statuses, contentType)
}

// handlerFacts is everything a handler (and the helpers it passes its
// *gin.Context to) observably reads from the request and writes to the response.
type handlerFacts struct {
	query     map[string]*queryParam
	pathTypes []types.Type
	pathNames map[string]bool
	body      types.Type
	form      map[string]string // field -> "string" | "file" | "multipart"
	rawBody   bool
	validated []types.Type
	responses map[int]*responseFacts
	opaque    []string
}

type queryParam struct {
	typ      types.Type
	tag      reflect.StructTag
	def      string
	required bool
	array    bool
	raw      bool // read as text via c.Query; the handler parses it
}

type responseFacts struct {
	contentTypes map[string]bool
	jsonTypes    []types.Type
	empty        bool
}

func newFacts() *handlerFacts {
	return &handlerFacts{
		query:     map[string]*queryParam{},
		pathNames: map[string]bool{},
		form:      map[string]string{},
		responses: map[int]*responseFacts{},
	}
}

func (f *handlerFacts) response(status int) *responseFacts {
	r := f.responses[status]
	if r == nil {
		r = &responseFacts{contentTypes: map[string]bool{}}
		f.responses[status] = r
	}
	return r
}

func (f *handlerFacts) addJSON(statuses []int, t types.Type) {
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	for _, s := range statuses {
		r := f.response(s)
		r.contentTypes[contentJSON] = true
		dup := false
		for _, existing := range r.jsonTypes {
			if types.Identical(existing, t) {
				dup = true
			}
		}
		if !dup {
			r.jsonTypes = append(r.jsonTypes, t)
		}
	}
}

func (f *handlerFacts) addContent(statuses []int, contentType string) {
	for _, s := range statuses {
		if contentType == "" {
			f.response(s).empty = true
			continue
		}
		f.response(s).contentTypes[contentType] = true
	}
}

type scope struct {
	pkg     *packages.Package
	body    *ast.BlockStmt
	types   map[types.Object]types.Type
	ints    map[types.Object][]int
	strs    map[types.Object]string
	tparams map[*types.TypeParam]types.Type
}

func newScope(pkg *packages.Package) *scope {
	return &scope{
		pkg:     pkg,
		types:   map[types.Object]types.Type{},
		ints:    map[types.Object][]int{},
		strs:    map[types.Object]string{},
		tparams: map[*types.TypeParam]types.Type{},
	}
}

type handlerAnalyzer struct {
	p             *Program
	cfg           Config
	validateFuncs map[string]bool
	statusFields  map[string][]int
	wellKnown     map[string]Schema
	stack         []ast.Node
}

func newHandlerAnalyzer(p *Program, cfg Config, validateFuncs map[string]bool, wellKnown map[string]Schema) *handlerAnalyzer {
	sf := map[string][]int{}
	for k, v := range defaultStatusFieldTypes {
		sf[k] = v
	}
	for k, v := range cfg.StatusFieldTypes {
		sf[k] = v
	}
	return &handlerAnalyzer{
		p:             p,
		cfg:           cfg,
		validateFuncs: validateFuncs,
		statusFields:  sf,
		wellKnown:     wellKnown,
	}
}

func (a *handlerAnalyzer) analyze(node ast.Node) *handlerFacts {
	facts := newFacts()
	a.walk(facts, node, newScope(a.p.PackageOf(node)))
	return facts
}

func (a *handlerAnalyzer) walk(facts *handlerFacts, node ast.Node, sc *scope) {
	for _, s := range a.stack {
		if s == node {
			return
		}
	}
	a.stack = append(a.stack, node)
	defer func() { a.stack = a.stack[:len(a.stack)-1] }()
	switch n := node.(type) {
	case *ast.FuncDecl:
		sc.body = n.Body
	case *ast.FuncLit:
		sc.body = n.Body
	}
	ast.Inspect(sc.body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			a.call(facts, call, sc)
		}
		return true
	})
}

func (a *handlerAnalyzer) call(facts *handlerFacts, call *ast.CallExpr, sc *scope) {
	info := sc.pkg.TypesInfo
	fn := CalleeFunc(info, call)
	name := FuncName(fn)
	args := call.Args

	if a.cfg.AnalyzeCall != nil && a.cfg.AnalyzeCall(&HandlerContext{a: a, facts: facts, sc: sc}, fn, call) {
		return
	}

	switch {
	case strings.HasPrefix(name, "(*github.com/gin-gonic/gin.Context)."):
		a.ginCall(facts, strings.TrimPrefix(name, "(*github.com/gin-gonic/gin.Context)."), call, sc)
		return
	case strings.HasPrefix(name, ginapiResponsePkg+"."):
		a.ginapiCall(facts, fn, call, sc)
		return
	case a.validateFuncs[name] && len(args) > 0:
		facts.validated = append(facts.validated, deref(a.typeOf(sc, args[0])))
		return
	case name == "(*encoding/json.Decoder).Decode" && mentionsRequestBody(sc.body):
		t := a.typeOf(sc, args[0])
		if p, ok := t.(*types.Pointer); ok {
			if s, ok := p.Elem().Underlying().(*types.Struct); ok && s.NumFields() == 0 {
				return
			}
		}
		if !types.IsInterface(t) {
			facts.body = deref(t)
		}
		return
	}

	hasCtx := false
	for _, arg := range args {
		if t := info.TypeOf(arg); t != nil && isGinContext(t) {
			hasCtx = true
		}
	}
	if !hasCtx {
		return
	}
	var decl *ast.FuncDecl
	if fn != nil {
		decl = a.p.decls[fn.Origin()]
		if decl == nil {
			var impl *types.Func
			if a.cfg.ResolveInterfaceMethod != nil {
				impl = a.cfg.ResolveInterfaceMethod(a.p, fn)
			}
			if impl == nil {
				impl = a.p.ConcreteMethod(fn)
			}
			if impl != nil {
				fn, decl = impl, a.p.decls[impl]
			}
		}
	}
	if decl == nil {
		if fn == nil || fn.Pkg() == nil || strings.HasPrefix(fn.Pkg().Path(), a.p.modulePath) {
			facts.opaque = append(facts.opaque, a.exprString(call.Fun))
		}
		return
	}
	sig := fn.Origin().Type().(*types.Signature)
	next := newScope(a.p.PackageOf(decl))
	if inst, ok := info.Instances[CalleeIdent(call)]; ok && sig.TypeParams() != nil {
		for i := 0; i < sig.TypeParams().Len() && i < inst.TypeArgs.Len(); i++ {
			next.tparams[sig.TypeParams().At(i)] = substitute(inst.TypeArgs.At(i), sc.tparams)
		}
	}
	for i, arg := range args {
		if i >= sig.Params().Len() {
			break
		}
		param := sig.Params().At(i)
		pt := param.Type().Underlying()
		switch {
		case types.IsInterface(pt):
			if t := a.typeOf(sc, arg); t != nil && !types.IsInterface(t) {
				next.types[param] = t
			}
		case isBasicKind(pt, types.IsInteger):
			next.ints[param] = a.ints(sc, arg)
		case isBasicKind(pt, types.IsString):
			if s, ok := a.str(sc, arg); ok {
				next.strs[param] = s
			}
		}
	}
	a.walk(facts, decl, next)
}

func (a *handlerAnalyzer) ginCall(facts *handlerFacts, method string, call *ast.CallExpr, sc *scope) {
	args := call.Args
	switch method {
	case "JSON", "AbortWithStatusJSON", "IndentedJSON", "PureJSON", "SecureJSON", "AsciiJSON":
		facts.addJSON(a.statuses(sc, args[0]), a.typeOf(sc, args[1]))
	case "Status", "AbortWithStatus", "AbortWithError":
		facts.addContent(a.statuses(sc, args[0]), "")
	case "Data":
		ct, ok := a.str(sc, args[1])
		if !ok {
			return // replay of a cached entry written by the same handler
		}
		statuses := a.statuses(sc, args[0])
		if strings.HasPrefix(ct, contentJSON) {
			if t := a.marshalledType(sc, args[2]); t != nil {
				facts.addJSON(statuses, t)
				return
			}
		}
		facts.addContent(statuses, mediaType(ct))
	case "DataFromReader":
		ct, _ := a.str(sc, args[2])
		facts.addContent(a.statuses(sc, args[0]), mediaType(ct))
	case "Redirect":
		facts.addContent(a.statuses(sc, args[0]), "")
	case "File", "FileAttachment", "FileFromFS":
		facts.addContent([]int{200}, "application/octet-stream")
	case "String":
		facts.addContent(a.statuses(sc, args[0]), "text/plain")
	case "HTML":
		facts.addContent(a.statuses(sc, args[0]), "text/html")
	case "Stream", "SSEvent":
		facts.addContent([]int{200}, "text/event-stream")
	case "ShouldBindJSON", "BindJSON", "ShouldBind", "Bind":
		facts.body = deref(a.typeOf(sc, args[0]))
	case "ShouldBindQuery", "BindQuery":
		a.addQueryStruct(facts, deref(a.typeOf(sc, args[0])))
	case "ShouldBindUri", "BindUri":
		facts.pathTypes = append(facts.pathTypes, deref(a.typeOf(sc, args[0])))
	case "Query", "DefaultQuery", "GetQuery", "QueryArray", "GetQueryArray":
		key, ok := a.str(sc, args[0])
		if !ok {
			facts.opaque = append(facts.opaque, "dynamic query key")
			return
		}
		q := facts.query[key]
		if q == nil {
			q = &queryParam{typ: types.Typ[types.String], raw: true}
			facts.query[key] = q
		}
		if strings.Contains(method, "Array") {
			q.array = true
		}
		if method == "DefaultQuery" {
			q.def, _ = a.str(sc, args[1])
		}
	case "Param":
		if key, ok := a.str(sc, args[0]); ok {
			facts.pathNames[key] = true
		}
	case "PostForm", "DefaultPostForm", "GetPostForm":
		if key, ok := a.str(sc, args[0]); ok {
			facts.form[key] = "string"
		}
	case "FormFile":
		if key, ok := a.str(sc, args[0]); ok {
			facts.form[key] = "file"
		}
	case "MultipartForm":
		facts.form["*"] = "multipart"
	case "GetRawData":
		facts.rawBody = true
	}
}

var ginapiStatuses = map[string]int{
	"BadRequest": 400, "BadRequestWithCode": 400, "BadRequestParam": 400,
	"Unauthorized": 401, "UnauthorizedWithMessage": 401,
	"Forbidden": 403, "ForbiddenWithMessage": 403,
	"NotFound": 404, "NotFoundWithMessage": 404,
	"Conflict": 409, "UnsupportedMediaType": 415, "UnprocessableEntity": 422,
	"TooManyRequests": 429, "InternalError": 500, "NotImplemented": 501,
	"BadGateway": 502, "ServiceUnavailable": 503,
}

func (a *handlerAnalyzer) ginapiCall(facts *handlerFacts, fn *types.Func, call *ast.CallExpr, sc *scope) {
	scopeTypes := fn.Pkg().Scope()
	named := func(name string) types.Type { return scopeTypes.Lookup(name).Type() }
	switch fn.Name() {
	case "Object":
		facts.addJSON([]int{200}, a.typeOf(sc, call.Args[1]))
	case "Created":
		facts.addJSON([]int{201}, a.typeOf(sc, call.Args[1]))
	case "NoContent":
		facts.addContent([]int{204}, "")
	case "Deleted":
		facts.addJSON([]int{200}, named("DeletedObject"))
	case "Success":
		facts.addJSON([]int{200}, named("Message"))
	case "NewList":
		return // constructor; the value reaches c.JSON typed
	case "ListResponse":
		elem := a.typeOf(sc, call.Args[1]).(*types.Slice).Elem()
		list, err := types.Instantiate(nil, named("List"), []types.Type{elem}, true)
		if err != nil {
			panic(err)
		}
		facts.addJSON([]int{200}, list)
	default:
		status, ok := ginapiStatuses[fn.Name()]
		if !ok {
			panic(fmt.Sprintf("unmapped ginapi response helper %s", fn.Name()))
		}
		facts.addJSON([]int{status}, named("Error"))
	}
}

// addQueryStruct mirrors gin's form mapping, which descends into every
// struct-typed field whatever its tag.
func (a *handlerAnalyzer) addQueryStruct(facts *handlerFacts, t types.Type) {
	st, ok := deref(t).Underlying().(*types.Struct)
	if !ok {
		panic(fmt.Sprintf("query binding target %s is not a struct", t))
	}
	for i := 0; i < st.NumFields(); i++ {
		f := st.Field(i)
		tag := reflect.StructTag(st.Tag(i))
		name, opts, _ := strings.Cut(tag.Get("form"), ",")
		if name == "-" || !f.Exported() {
			continue
		}
		ft := deref(f.Type())
		if _, isStruct := ft.Underlying().(*types.Struct); isStruct && !wellKnownNamed(ft, a.wellKnown) {
			a.addQueryStruct(facts, ft)
			continue
		}
		if name == "" {
			name = f.Name()
		}
		q := &queryParam{typ: f.Type(), tag: tag, required: hasOpt(tag.Get("binding"), "required")}
		for _, o := range strings.Split(opts, ",") {
			if v, ok := strings.CutPrefix(o, "default="); ok {
				q.def = v
			}
		}
		facts.query[name] = q
	}
}

func (a *handlerAnalyzer) typeOf(sc *scope, e ast.Expr) types.Type {
	e = ast.Unparen(e)
	info := sc.pkg.TypesInfo
	if id, ok := e.(*ast.Ident); ok {
		if t, ok := sc.types[info.ObjectOf(id)]; ok {
			return t
		}
	}
	if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
		if id, ok := ast.Unparen(u.X).(*ast.Ident); ok {
			if t, ok := sc.types[info.ObjectOf(id)]; ok {
				return types.NewPointer(t)
			}
		}
	}
	return substitute(info.TypeOf(e), sc.tparams)
}

// substitute replaces a generic callee's type parameters with the caller's arguments.
func substitute(t types.Type, m map[*types.TypeParam]types.Type) types.Type {
	if len(m) == 0 || t == nil {
		return t
	}
	switch t := types.Unalias(t).(type) {
	case *types.TypeParam:
		if r, ok := m[t]; ok {
			return r
		}
	case *types.Pointer:
		return types.NewPointer(substitute(t.Elem(), m))
	case *types.Slice:
		return types.NewSlice(substitute(t.Elem(), m))
	case *types.Map:
		return types.NewMap(substitute(t.Key(), m), substitute(t.Elem(), m))
	case *types.Named:
		args := t.TypeArgs()
		if args == nil || args.Len() == 0 {
			return t
		}
		next := make([]types.Type, args.Len())
		for i := range next {
			next[i] = substitute(args.At(i), m)
		}
		inst, err := types.Instantiate(nil, t.Origin(), next, false)
		if err != nil {
			panic(err)
		}
		return inst
	}
	return t
}

// statuses resolves a status expression to its possible constant values.
func (a *handlerAnalyzer) statuses(sc *scope, e ast.Expr) []int {
	out := a.ints(sc, e)
	if len(out) == 0 {
		panic(fmt.Sprintf("%s: cannot resolve response status %s", a.p.fset.Position(e.Pos()), a.exprString(e)))
	}
	return out
}

func (a *handlerAnalyzer) ints(sc *scope, e ast.Expr) []int {
	info := sc.pkg.TypesInfo
	if v, ok := ConstInt(info, e); ok {
		return []int{v}
	}
	if field, ok := ast.Unparen(e).(*ast.SelectorExpr); ok && field.Sel.Name == "Status" {
		if vs, ok := a.statusFields[types.TypeString(info.TypeOf(field.X), nil)]; ok {
			return vs
		}
	}
	id, ok := ast.Unparen(e).(*ast.Ident)
	if !ok {
		return nil
	}
	obj := info.ObjectOf(id)
	if vs, ok := sc.ints[obj]; ok {
		return vs
	}
	var out []int
	ast.Inspect(sc.body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != len(as.Rhs) {
			return true
		}
		for i, lhs := range as.Lhs {
			if lid, ok := lhs.(*ast.Ident); ok && info.ObjectOf(lid) == obj {
				if v, ok := ConstInt(info, as.Rhs[i]); ok {
					out = append(out, v)
				}
			}
		}
		return true
	})
	sort.Ints(out)
	return out
}

func (a *handlerAnalyzer) str(sc *scope, e ast.Expr) (string, bool) {
	info := sc.pkg.TypesInfo
	if v, ok := ConstString(info, e); ok {
		return v, true
	}
	if id, ok := ast.Unparen(e).(*ast.Ident); ok {
		v, ok := sc.strs[info.ObjectOf(id)]
		return v, ok
	}
	return "", false
}

// marshalledType finds `x, err := json.Marshal(v)` for the bytes written.
func (a *handlerAnalyzer) marshalledType(sc *scope, e ast.Expr) types.Type {
	id, ok := ast.Unparen(e).(*ast.Ident)
	if !ok {
		return nil
	}
	info := sc.pkg.TypesInfo
	obj := info.ObjectOf(id)
	var found types.Type
	ast.Inspect(sc.body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Rhs) != 1 || len(as.Lhs) == 0 {
			return true
		}
		lid, ok := as.Lhs[0].(*ast.Ident)
		if !ok || info.ObjectOf(lid) != obj {
			return true
		}
		if call, ok := as.Rhs[0].(*ast.CallExpr); ok && FuncName(CalleeFunc(info, call)) == "encoding/json.Marshal" {
			found = a.typeOf(sc, call.Args[0])
		}
		return true
	})
	return found
}

func mentionsRequestBody(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "Body" {
			if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel.Name == "Request" {
				found = true
			}
		}
		return !found
	})
	return found
}

func isBasicKind(t types.Type, info types.BasicInfo) bool {
	b, ok := t.(*types.Basic)
	return ok && b.Info()&info != 0
}

func deref(t types.Type) types.Type {
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		return p.Elem()
	}
	return t
}

func mediaType(ct string) string {
	mt, _, _ := strings.Cut(ct, ";")
	return strings.TrimSpace(mt)
}

func (a *handlerAnalyzer) exprString(e ast.Expr) string {
	return types.ExprString(e)
}

// untypedJSON reports whether t carries no wire schema of its own.
func untypedJSON(t types.Type) bool {
	if n, ok := types.Unalias(t).(*types.Named); ok && qualifiedName(n) == "github.com/gin-gonic/gin.H" {
		return true
	}
	switch u := types.Unalias(t).Underlying().(type) {
	case *types.Interface:
		return true
	case *types.Map:
		_, iface := u.Elem().Underlying().(*types.Interface)
		return iface
	}
	return false
}
