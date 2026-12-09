// Package apicontract derives a host Gin HTTP contract from route
// registration and handler source, emits it as OpenAPI 3.1 and TypeScript,
// checks checked-in artifacts for drift, and validates HTTP responses at
// runtime against the emitted OpenAPI document.
package apicontract

import (
	"fmt"
	"go/ast"
	"go/types"
	"strings"
)

// Default output paths and CLI command relative to a host repository root.
const (
	DefaultOpenAPIPath     = "api/openapi.json"
	DefaultTypeScriptPath  = "frontend/src/types/api/contract.gen.ts"
	DefaultGenerateCommand = "go run ./internal/apicontract/cmd/apicontract"
)

// Stability values for HTTP operations.
const (
	StabilityStable              = "stable"
	StabilityInternal            = "internal"
	StabilityScheduledForRemoval = "scheduled_for_removal"
)

// Middleware kinds that affect the wire contract of a route.
const (
	MiddlewareOptional        = "optional"
	MiddlewareAuthenticated   = "authenticated"
	MiddlewarePermission      = "permission"
	MiddlewareStepUp          = "step_up"
	MiddlewareRateLimit       = "rate_limit"
	MiddlewareLanguage        = "language"
	MiddlewareErrorNormalizer = "error_normalizer"
)

const contentJSON = "application/json"

// MethodRef names a declared method (or package function when Type is empty).
// Package may be a full import path or relative to Config.ModulePath.
type MethodRef struct {
	Package string
	Type    string
	Method  string
}

// Mount describes an upstream-owned wrapped http.Handler mounted by the host.
type Mount struct {
	Owner string
	Note  string
}

// RouteMeta overrides an operation's default stability and description.
type RouteMeta struct {
	Stability string
	Note      string
}

// MiddlewareError declares a response written by route middleware before
// handlers run. Type is a qualified Go type ("import/path.TypeName"), or ""
// for an empty body.
type MiddlewareError struct {
	Status int
	Type   string
}

// Middleware is a classified route-level middleware effect.
type Middleware struct {
	Kind  string // one of the Middleware* constants
	Value string // permission text or rate-limit bucket, if applicable
}

// MountRoute is a synthetic upstream route emitted by Config.MatchMountCall.
type MountRoute struct {
	Method string
	Path   string
	Name   string      // display handler name
	Opaque string      // non-empty opaque marker (e.g. "authkit.Routes")
	Group  *RouteGroup // optional group whose accumulated middleware to inherit
}

// Config parameterizes contract derivation and artifact emission for a host
// Gin application.
type Config struct {
	// ModulePath is the target repository's Go module path. When empty, it is
	// read from <dir>/go.mod.
	ModulePath string

	// Title is OpenAPI info.title. Defaults to "<ModulePath> API".
	Title string
	// Description overrides OpenAPI info.description.
	Description string
	// GenerateCommand is the command documented in generated headers and stale
	// artifact messages. Defaults to DefaultGenerateCommand.
	GenerateCommand string
	// OpenAPIPath is the repo-relative path for the generated OpenAPI JSON.
	// Defaults to DefaultOpenAPIPath.
	OpenAPIPath string
	// TypeScriptPath is the repo-relative path for the generated TypeScript
	// contract. Defaults to DefaultTypeScriptPath.
	TypeScriptPath string

	// Entrypoint is the route registration method (or package function when
	// Type is empty) to interpret.
	Entrypoint MethodRef
	// RoutePackages lists packages whose functions the route interpreter follows
	// when called from Entrypoint. Entries may be full import paths or relative
	// to ModulePath. Defaults to [Entrypoint.Package].
	RoutePackages []string

	// LoadPatterns overrides the go/packages patterns loaded from dir. When
	// empty, loads "./internal/..." (or each non-excluded immediate subdir of
	// internal/ when ExcludeInternalDirs is set).
	LoadPatterns []string
	// ExcludeInternalDirs skips immediate subdirectories of internal/ before
	// loading (e.g. "cmd", "command") so CLI commands with native/CGO deps are
	// never parsed or compiled.
	ExcludeInternalDirs []string
	// ExcludePackages skips exact package paths (full or relative to ModulePath)
	// when listing packages to load.
	ExcludePackages []string

	// UpstreamMounts maps "<METHOD> <gin-path>" to the library owning that
	// mounted handler. Every opaque handler must have an entry, and every
	// listed entry must match an observed route.
	UpstreamMounts map[string]Mount
	// NoRouteUpstream, if non-nil, is emitted in x-upstream-mounts when the
	// host registers gin's NoRoute fallback. When nil, NoRoute is ignored.
	NoRouteUpstream *Upstream
	// UpstreamExcludedKey names the JSON field emitted for Upstream.Excluded.
	// Defaults to "excluded".
	UpstreamExcludedKey string
	// EnrichUpstream optionally populates extra fields (such as Excluded) on an
	// observed upstream mount.
	EnrichUpstream func(p *Program, u *Upstream, opaque string)

	// RouteMeta overrides default stability/note keyed by "<METHOD> <gin-path>".
	RouteMeta map[string]RouteMeta
	// UntypedResponses allowlists routes ("<METHOD> <gin-path>") that still
	// emit map/any JSON. Missing or stale entries fail Generate.
	UntypedResponses map[string]string
	// MiddlewareErrors maps Middleware* kinds to responses written by middleware.
	MiddlewareErrors map[string][]MiddlewareError
	// ErrorEnvelopeType is the qualified Go type used to rewrite >=400 responses
	// on routes with MiddlewareErrorNormalizer.
	ErrorEnvelopeType string

	// ValidateFuncs lists fully-qualified Go functions/methods whose first
	// argument is validated with `validate:"..."` struct tags (and checked
	// inside Validate() methods for self-validating types).
	// Defaults to ["(*github.com/go-playground/validator/v10.Validate).Struct"].
	ValidateFuncs []string
	// WellKnownSchemas adds or overrides custom wire schemas keyed by qualified
	// Go type name (e.g. "time.Time").
	WellKnownSchemas map[string]Schema
	// StatusFieldTypes maps qualified Go type names (e.g. "pkg.Refusal" or
	// "*pkg.StatusError") whose `.Status` field resolves to a known set of HTTP
	// status codes. Merged on top of built-in defaults.
	StatusFieldTypes map[string][]int
	// NullableLibrarySlicePrefixes marks slice fields declared in packages with
	// any matching import-path prefix as nullable (unless omitempty/omitzero or
	// required on request).
	NullableLibrarySlicePrefixes []string
	// NonNullableRequiredRequestFields prevents request fields tagged with
	// `binding:"required"` from being marked nullable.
	NonNullableRequiredRequestFields bool

	// AllowOpaqueNonAPI suppresses opaque *gin.Context helper errors on non-api
	// surfaces (ops, web).
	AllowOpaqueNonAPI bool
	// EmitEmptyBodyExtension emits "x-empty-body": true on OpenAPI responses
	// that declare both JSON/media content and an empty body.
	EmitEmptyBodyExtension bool
	// NullableRefKeyword selects the OpenAPI 3.1 combinator for nullable $ref
	// schemas ("anyOf" or "oneOf"). Defaults to "anyOf".
	NullableRefKeyword string

	// ClassifyMiddleware classifies a middleware call passed to Use/Group/route
	// registration.
	ClassifyMiddleware func(ctx *RouteContext, fn *types.Func, call *ast.CallExpr) []Middleware
	// MatchMountCall intercepts custom library mount calls (such as AuthKit or
	// OpenRails adapters) during route interpretation. Return handled=true to
	// record the returned routes and skip further descent into the call.
	MatchMountCall func(ctx *RouteContext, fn *types.Func, call *ast.CallExpr) (routes []MountRoute, handled bool)
	// ResolveInterfaceMethod optionally resolves an interface handler method
	// when multiple concrete implementations exist. By default, a unique
	// implementing type in the loaded program is resolved automatically.
	ResolveInterfaceMethod func(p *Program, fn *types.Func) *types.Func
	// AnalyzeCall optionally handles custom request/response helpers before
	// standard gin/helper descent. Return true if handled.
	AnalyzeCall func(ctx *HandlerContext, fn *types.Func, call *ast.CallExpr) bool
	// ClassifyRoute optionally assigns (surface, stability) for a route.
	// Defaults to: /api/v1/admin/ -> ("api", "internal"), /api/ -> ("api", "stable"),
	// /healthz|/readyz|/health -> ("ops", "internal"), else ("web", "stable").
	ClassifyRoute func(method, ginPath string) (surface, stability string)
	// OperationID optionally computes the OpenAPI operationId for named
	// handlers. Anonymous closures always derive from method and path.
	OperationID func(method, ginPath, handlerName string) string
}

func (c Config) normalize(detectedModule string) (Config, error) {
	if c.ModulePath == "" {
		c.ModulePath = detectedModule
	}
	if c.ModulePath == "" {
		return c, fmt.Errorf("apicontract: ModulePath is required (or must be present in go.mod)")
	}
	if c.Entrypoint.Package == "" || c.Entrypoint.Method == "" {
		return c, fmt.Errorf("apicontract: Entrypoint.Package and Entrypoint.Method are required")
	}
	c.Entrypoint.Package = resolvePkgPath(c.ModulePath, c.Entrypoint.Package)
	if len(c.RoutePackages) == 0 {
		c.RoutePackages = []string{c.Entrypoint.Package}
	} else {
		resolved := make([]string, len(c.RoutePackages))
		for i, pkg := range c.RoutePackages {
			resolved[i] = resolvePkgPath(c.ModulePath, pkg)
		}
		c.RoutePackages = resolved
	}
	if c.OpenAPIPath == "" {
		c.OpenAPIPath = DefaultOpenAPIPath
	}
	if c.TypeScriptPath == "" {
		c.TypeScriptPath = DefaultTypeScriptPath
	}
	if c.GenerateCommand == "" {
		c.GenerateCommand = DefaultGenerateCommand
	}
	if c.Title == "" {
		c.Title = c.ModulePath + " API"
	}
	if c.Description == "" {
		c.Description = fmt.Sprintf("Generated by `%s`. Upstream-owned routes are listed in x-upstream-mounts with their pinned module versions.", c.GenerateCommand)
	}
	if c.UpstreamExcludedKey == "" {
		c.UpstreamExcludedKey = "excluded"
	}
	if c.NullableRefKeyword == "" {
		c.NullableRefKeyword = "anyOf"
	}
	if c.NullableRefKeyword != "anyOf" && c.NullableRefKeyword != "oneOf" {
		return c, fmt.Errorf("apicontract: NullableRefKeyword must be \"anyOf\" or \"oneOf\", got %q", c.NullableRefKeyword)
	}
	if len(c.ValidateFuncs) == 0 {
		c.ValidateFuncs = []string{"(*github.com/go-playground/validator/v10.Validate).Struct"}
	}
	return c, nil
}

func resolvePkgPath(modulePath, pkg string) string {
	if pkg == "" || modulePath == "" {
		return pkg
	}
	if pkg == modulePath || strings.HasPrefix(pkg, modulePath+"/") {
		return pkg
	}
	first, _, _ := strings.Cut(pkg, "/")
	if strings.Contains(first, ".") {
		return pkg
	}
	return modulePath + "/" + strings.TrimPrefix(pkg, "/")
}
