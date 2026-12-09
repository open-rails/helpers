package apicontract

import (
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strings"

	"golang.org/x/mod/modfile"
)

// Operation is a derived HTTP endpoint contract.
type Operation struct {
	Method      string
	GinPath     string
	Path        string
	ID          string
	Surface     string // api | ops | web
	Handler     string
	Access      string // public | optional | authenticated | permission
	Permissions []string
	StepUp      bool
	RateLimits  []string
	Stability   string
	Note        string
	PathParams  []Parameter
	Query       []Parameter
	Body        *Body
	Responses   []Response
}

// Parameter is a derived path or query parameter.
type Parameter struct {
	Name     string
	Schema   *Schema
	Required bool
}

// Body is a derived HTTP request body.
type Body struct {
	ContentType string
	Schema      *Schema
}

// Response is a derived HTTP response for one status code.
type Response struct {
	Status       int
	ContentTypes []string
	Schema       *Schema // JSON body schema; nil when none
	Empty        bool    // an empty HTTP body is also a declared response
}

// Upstream records an upstream library or fallback mount.
type Upstream struct {
	Method   string
	Path     string
	Owner    string
	Version  string
	Note     string
	Excluded []string // upstream routes the host excludes or shadows
}

// Contract is the complete HTTP contract derived from a host application.
type Contract struct {
	Operations []*Operation
	Upstreams  []Upstream
	cfg        Config
	schemas    *schemaBuilder
	names      map[string]string
}

// Generate derives the contract from the repository rooted at dir using cfg.
func Generate(dir string, cfg Config) (c *Contract, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v\n%s", r, debug.Stack())
		}
	}()
	modPath, versions, err := parseGoMod(filepath.Join(dir, "go.mod"))
	if err != nil {
		return nil, err
	}
	cfg, err = cfg.normalize(modPath)
	if err != nil {
		return nil, err
	}
	p, err := loadProgram(dir, cfg)
	if err != nil {
		return nil, err
	}
	routes, err := registeredRoutes(p, cfg)
	if err != nil {
		return nil, err
	}

	validateFuncs := map[string]bool{}
	for _, fn := range cfg.ValidateFuncs {
		validateFuncs[fn] = true
	}

	c = &Contract{cfg: cfg, schemas: newSchemaBuilder(cfg)}
	c.schemas.selfValidating = func(t *types.Named) bool {
		return p.selfValidating(t, validateFuncs)
	}
	an := newHandlerAnalyzer(p, cfg, validateFuncs, c.schemas.wellKnown)
	facts := map[int]*handlerFacts{}
	for i, r := range routes {
		if r.handler.node != nil && r.path != "*" {
			facts[i] = an.analyze(r.handler.node)
			for _, t := range facts[i].validated {
				c.schemas.validated[types.TypeString(t, nil)] = true
			}
		}
	}

	var problems []string
	untypedSeen := map[string]bool{}
	for i, r := range routes {
		key := r.method + " " + r.path
		// A listed route is an upstream mount even when the host composes it
		// (e.g. a dispatcher over library handlers).
		if m, ok := cfg.UpstreamMounts[key]; ok || r.handler.opaque != "" {
			if !ok {
				problems = append(problems, fmt.Sprintf("%s: wrapped handler %s has no upstreamMounts owner", key, r.handler.opaque))
				continue
			}
			upstream := Upstream{Method: r.method, Path: r.path, Owner: m.Owner, Version: versions[m.Owner], Note: m.Note}
			if cfg.EnrichUpstream != nil {
				cfg.EnrichUpstream(p, &upstream, r.handler.opaque)
			}
			c.Upstreams = append(c.Upstreams, upstream)
			continue
		}
		if r.path == "*" {
			if cfg.NoRouteUpstream != nil {
				u := *cfg.NoRouteUpstream
				if u.Owner == "" {
					u.Owner = cfg.ModulePath
				}
				c.Upstreams = append(c.Upstreams, u)
			}
			continue
		}

		op, untyped, errs := c.operation(p, r, facts[i])
		problems = append(problems, errs...)
		if untyped {
			untypedSeen[key] = true
			if _, ok := cfg.UntypedResponses[key]; !ok {
				problems = append(problems, fmt.Sprintf("%s: response is map/any JSON; return a named DTO", key))
			}
		}
		c.Operations = append(c.Operations, op)
	}
	for key := range cfg.UntypedResponses {
		if !untypedSeen[key] {
			problems = append(problems, fmt.Sprintf("%s: stale untypedResponses entry", key))
		}
	}
	for key := range cfg.UpstreamMounts {
		found := false
		for _, u := range c.Upstreams {
			if u.Method+" "+u.Path == key {
				found = true
				break
			}
		}
		if !found {
			problems = append(problems, fmt.Sprintf("%s: stale upstreamMounts entry", key))
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("API contract problems:\n  %s", strings.Join(problems, "\n  "))
	}
	c.names = c.schemas.assignNames()
	return c, nil
}

var ginParam = regexp.MustCompile(`[:*]([A-Za-z0-9_]+)`)

func (c *Contract) operation(p *Program, r registration, facts *handlerFacts) (*Operation, bool, []string) {
	key := r.method + " " + r.path
	op := &Operation{
		Method:  r.method,
		GinPath: r.path,
		Path:    ginParam.ReplaceAllString(r.path, "{$1}"),
		Handler: r.handler.name,
		Access:  "public",
	}
	var problems []string
	if c.cfg.ClassifyRoute != nil {
		op.Surface, op.Stability = c.cfg.ClassifyRoute(r.method, r.path)
	} else {
		op.Surface, op.Stability = defaultClassifyRoute(r.path)
	}
	if m, ok := c.cfg.RouteMeta[key]; ok {
		op.Stability, op.Note = m.Stability, m.Note
	}
	op.ID = c.operationID(r)

	for _, o := range facts.opaque {
		if !c.cfg.AllowOpaqueNonAPI || op.Surface == "api" {
			problems = append(problems, fmt.Sprintf("%s: cannot follow %s(c) — pass *gin.Context only to static host functions", key, o))
		}
	}

	rank := map[string]int{"public": 0, "optional": 1, "authenticated": 2, "permission": 3}
	seen := map[string]bool{}
	normalized := false
	for _, mw := range r.mws {
		switch mw.Kind {
		case MiddlewareErrorNormalizer:
			normalized = true
		case MiddlewareOptional, MiddlewareAuthenticated:
			if rank[mw.Kind] > rank[op.Access] {
				op.Access = mw.Kind
			}
		case MiddlewarePermission:
			op.Access = "permission"
			if !seen[mw.Value] {
				op.Permissions = append(op.Permissions, mw.Value)
			}
		case MiddlewareStepUp:
			op.StepUp = true
		case MiddlewareLanguage:
			if facts.query["lang"] == nil {
				facts.query["lang"] = &queryParam{typ: types.Typ[types.String]}
			}
		case MiddlewareRateLimit:
			if !seen[mw.Value] {
				op.RateLimits = append(op.RateLimits, mw.Value)
			}
		}
		seen[mw.Value] = true
		for _, e := range c.cfg.MiddlewareErrors[mw.Kind] {
			if e.Type == "" {
				facts.addContent([]int{e.Status}, "")
				continue
			}
			t, err := p.FindType(e.Type)
			if err != nil {
				problems = append(problems, err.Error())
				continue
			}
			facts.addJSON([]int{e.Status}, t)
		}
	}

	if normalized && c.cfg.ErrorEnvelopeType != "" {
		env, err := p.FindType(c.cfg.ErrorEnvelopeType)
		if err != nil {
			problems = append(problems, err.Error())
		} else {
			for status, rf := range facts.responses {
				if status >= 400 {
					rf.jsonTypes = nil
					rf.contentTypes = map[string]bool{}
					rf.empty = false
					facts.addJSON([]int{status}, env)
				}
			}
		}
	}

	// Path parameters come from the route; bound uri structs add constraints.
	constraints := map[string]*Schema{}
	for _, t := range facts.pathTypes {
		st, ok := deref(t).Underlying().(*types.Struct)
		if !ok {
			continue
		}
		for _, f := range wireFields(st, "uri", c.schemas.wellKnown, c.schemas.nullableLibrarySlicePrefixes) {
			s := c.schemas.schema(f.typ, requestMode)
			applyBinding(s, f.tag.Get("binding"))
			constraints[strings.Split(f.tag.Get("uri"), ",")[0]] = s
		}
	}
	pathNames := map[string]bool{}
	for _, m := range ginParam.FindAllStringSubmatch(r.path, -1) {
		pathNames[m[1]] = true
		s := constraints[m[1]]
		if s == nil {
			s = &Schema{Type: "string"}
		}
		op.PathParams = append(op.PathParams, Parameter{Name: m[1], Schema: s, Required: true})
	}
	for name := range facts.pathNames {
		if !pathNames[name] {
			problems = append(problems, fmt.Sprintf("%s: handler reads path param %q the route does not declare", key, name))
		}
	}

	var queryNames []string
	for name := range facts.query {
		queryNames = append(queryNames, name)
	}
	sort.Strings(queryNames)
	for _, name := range queryNames {
		q := facts.query[name]
		s := c.schemas.schema(q.typ, requestMode)
		if q.array && s.Type != "array" {
			s = &Schema{Type: "array", Items: s}
		}
		applyBinding(s, q.tag.Get("binding"))
		s.Default = q.def
		s.Text = q.raw
		op.Query = append(op.Query, Parameter{Name: name, Schema: s, Required: q.required})
	}

	switch {
	case facts.body != nil:
		op.Body = &Body{ContentType: contentJSON, Schema: c.schemas.schema(facts.body, requestMode)}
	case len(facts.form) > 0:
		s := &Schema{Type: "object"}
		var fields []string
		for f := range facts.form {
			fields = append(fields, f)
		}
		sort.Strings(fields)
		for _, f := range fields {
			switch facts.form[f] {
			case "file":
				s.Properties = append(s.Properties, Property{Name: f, Schema: &Schema{Type: "string", Format: "binary"}})
			case "string":
				s.Properties = append(s.Properties, Property{Name: f, Schema: &Schema{Type: "string"}})
			}
		}
		op.Body = &Body{ContentType: "multipart/form-data", Schema: s}
	case facts.rawBody:
		op.Body = &Body{ContentType: "application/octet-stream"}
	}

	untyped := false
	var statuses []int
	for s := range facts.responses {
		statuses = append(statuses, s)
	}
	sort.Ints(statuses)
	for _, status := range statuses {
		rf := facts.responses[status]
		resp := Response{Status: status, Empty: rf.empty}
		for ct := range rf.contentTypes {
			resp.ContentTypes = append(resp.ContentTypes, ct)
		}
		sort.Strings(resp.ContentTypes)
		var schemas []*Schema
		sort.SliceStable(rf.jsonTypes, func(i, j int) bool {
			return types.TypeString(rf.jsonTypes[i], nil) < types.TypeString(rf.jsonTypes[j], nil)
		})
		for _, t := range rf.jsonTypes {
			if untypedJSON(t) {
				untyped = true
			}
			schemas = append(schemas, c.schemas.schema(t, responseMode))
		}
		switch len(schemas) {
		case 0:
		case 1:
			resp.Schema = schemas[0]
		default:
			resp.Schema = &Schema{AnyOf: schemas}
		}
		op.Responses = append(op.Responses, resp)
	}
	if op.Surface == "api" && len(op.Responses) == 0 {
		problems = append(problems, fmt.Sprintf("%s: no observable responses", key))
	}
	return op, untyped, problems
}

func defaultClassifyRoute(ginPath string) (surface, stability string) {
	switch {
	case strings.HasPrefix(ginPath, "/api/"):
		if strings.HasPrefix(ginPath, "/api/v1/admin/") {
			return "api", StabilityInternal
		}
		return "api", StabilityStable
	case ginPath == "/healthz" || ginPath == "/readyz" || ginPath == "/health":
		return "ops", StabilityInternal
	default:
		return "web", StabilityStable
	}
}

func (c *Contract) operationID(r registration) string {
	name := r.handler.name
	if strings.Contains(name, ".func@") {
		return strings.ToLower(r.method) + ginParam.ReplaceAllString(strings.NewReplacer("/", "_", "-", "_", ".", "_").Replace(r.path), "by_$1")
	}
	if c.cfg.OperationID != nil {
		return c.cfg.OperationID(r.method, r.path, name)
	}
	name = strings.NewReplacer("(*", "", ")", "", "internal/api/", "", "internal/", "").Replace(name)
	return strings.ReplaceAll(name, "/", ".")
}

func parseGoMod(goMod string) (string, map[string]string, error) {
	data, err := os.ReadFile(goMod)
	if err != nil {
		return "", nil, err
	}
	f, err := modfile.Parse(goMod, data, nil)
	if err != nil {
		return "", nil, err
	}
	var modPath string
	if f.Module != nil {
		modPath = f.Module.Mod.Path
	}
	out := map[string]string{}
	for _, r := range f.Require {
		out[r.Mod.Path] = r.Mod.Version
	}
	return modPath, out, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
