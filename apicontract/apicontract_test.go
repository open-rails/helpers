package apicontract_test

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-rails/helpers/apicontract"
)

const (
	helpersMod = "github.com/open-rails/helpers"
	samplePkg  = helpersMod + "/apicontract/testdata/sampleapp"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	return filepath.Dir(wd)
}

func sampleConfig(t *testing.T) apicontract.Config {
	t.Helper()
	const factory = "(*" + samplePkg + ".MiddlewareFactory)."
	return apicontract.Config{
		Title:                  "Sample host API",
		Entrypoint:             apicontract.MethodRef{Package: "apicontract/testdata/sampleapp", Type: "Server", Method: "SetupRoutes"},
		RoutePackages:          []string{"apicontract/testdata/sampleapp"},
		LoadPatterns:           []string{"./apicontract/testdata/sampleapp"},
		ValidateFuncs:          []string{samplePkg + ".ValidateStruct"},
		EmitEmptyBodyExtension: true,
		UpstreamMounts: map[string]apicontract.Mount{
			"ANY /api/v1/upstream/*path": {Owner: "github.com/gin-gonic/gin", Note: "wrapped upstream handler"},
			"ANY /billing/*any":          {Owner: "github.com/google/uuid", Note: "custom mount"},
		},
		UntypedResponses: map[string]string{
			"GET /api/v1/admin/stats": "legacy stats probe",
		},
		RouteMeta: map[string]apicontract.RouteMeta{
			"GET /api/v1/items": {Stability: apicontract.StabilityStable, Note: "List catalog items."},
		},
		MiddlewareErrors: map[string][]apicontract.MiddlewareError{
			apicontract.MiddlewareAuthenticated: {{Status: 401, Type: samplePkg + ".ErrorEnvelope"}},
			apicontract.MiddlewarePermission:    {{Status: 401, Type: ""}, {Status: 401, Type: samplePkg + ".ErrorEnvelope"}, {Status: 403, Type: ""}},
			apicontract.MiddlewareRateLimit:     {{Status: 429, Type: samplePkg + ".ErrorEnvelope"}},
		},
		EnrichUpstream: func(p *apicontract.Program, u *apicontract.Upstream, opaque string) {
			if opaque == "external.Mount" {
				excluded, err := p.StringSliceField("apicontract/testdata/sampleapp", "AuthHTTPConfig", "Exclude")
				if err != nil {
					t.Fatalf("StringSliceField: %v", err)
				}
				u.Excluded = excluded
			}
		},
		MatchMountCall: func(ctx *apicontract.RouteContext, fn *types.Func, call *ast.CallExpr) ([]apicontract.MountRoute, bool) {
			if fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == samplePkg && fn.Name() == "MountExternal" {
				mp, ok := apicontract.PackageConstString(fn.Pkg(), "MountPath")
				if !ok {
					t.Fatalf("expected MountPath constant")
				}
				return []apicontract.MountRoute{{
					Method: "ANY",
					Path:   ctx.Group(call.Args[0]).Prefix() + mp + "/*any",
					Name:   "External mount",
					Opaque: "external.Mount",
					Group:  ctx.Group(call.Args[0]),
				}}, true
			}
			return nil, false
		},
		ClassifyMiddleware: func(ctx *apicontract.RouteContext, fn *types.Func, call *ast.CallExpr) []apicontract.Middleware {
			switch name := apicontract.FuncName(fn); name {
			case factory + "Optional":
				return []apicontract.Middleware{{Kind: apicontract.MiddlewareOptional}}
			case factory + "Authenticated":
				return []apicontract.Middleware{{Kind: apicontract.MiddlewareAuthenticated}}
			case factory + "StepUp":
				return []apicontract.Middleware{{Kind: apicontract.MiddlewareStepUp}}
			case factory + "Language":
				return []apicontract.Middleware{{Kind: apicontract.MiddlewareLanguage}}
			case factory + "ErrorNormalizer":
				return []apicontract.Middleware{{Kind: apicontract.MiddlewareErrorNormalizer}}
			case factory + "RequirePermission":
				v, ok := ctx.PermText(call.Args[0])
				if !ok {
					t.Fatalf("non-constant permission at %s", ctx.Pos(call.Pos()))
				}
				return []apicontract.Middleware{{Kind: apicontract.MiddlewarePermission, Value: v}}
			case factory + "RateLimit":
				v, ok := ctx.StringArg(call.Args[0])
				if !ok {
					t.Fatalf("non-constant rate limit at %s", ctx.Pos(call.Pos()))
				}
				return []apicontract.Middleware{{Kind: apicontract.MiddlewareRateLimit, Value: v}}
			default:
				if strings.HasPrefix(name, factory) {
					return ctx.FollowReturnedMiddleware(fn)
				}
				return nil
			}
		},
		AnalyzeCall: func(ctx *apicontract.HandlerContext, fn *types.Func, call *ast.CallExpr) bool {
			if apicontract.FuncName(fn) != samplePkg+".Bind3" {
				return false
			}
			targs := ctx.TypeArgs(call)
			for i, arg := range call.Args[1:] {
				if id, ok := ast.Unparen(arg).(*ast.Ident); ok && id.Name == "nil" {
					continue
				}
				t := targs.At(i)
				switch i {
				case 0:
					ctx.AddPathType(t)
				case 1:
					ctx.AddQueryStruct(t)
				case 2:
					ctx.SetBody(t)
				}
			}
			return true
		},
	}
}

func TestGenerateOpenAPIAndTypeScript(t *testing.T) {
	cfg := sampleConfig(t)
	contract, err := apicontract.Generate(repoRoot(t), cfg)
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	raw, version := contract.OpenAPI()
	if !strings.HasPrefix(version, "1.0.0+") || len(version) != len("1.0.0+")+16 {
		t.Fatalf("unexpected contract version %q", version)
	}
	// Deterministic emission.
	raw2, version2 := contract.OpenAPI()
	if version != version2 || !bytes.Equal(raw, raw2) {
		t.Fatalf("OpenAPI output is not deterministic")
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal OpenAPI: %v", err)
	}
	if doc["openapi"] != "3.1.0" {
		t.Fatalf("openapi = %v, want 3.1.0", doc["openapi"])
	}
	info := doc["info"].(map[string]any)
	if info["title"] != "Sample host API" {
		t.Fatalf("title = %v, want Sample host API", info["title"])
	}

	paths := doc["paths"].(map[string]any)

	// Verify Match(["GET", "HEAD"]) produced both operations.
	wk := paths["/.well-known/status"].(map[string]any)
	if wk["get"] == nil || wk["head"] == nil {
		t.Fatalf("expected GET and HEAD on /.well-known/status, got %v", wk)
	}

	// Verify staticRedirect host factory unwrapped its FuncLit.
	old := paths["/old"].(map[string]any)["get"].(map[string]any)
	if _, ok := old["responses"].(map[string]any)["301"]; !ok {
		t.Fatalf("expected 301 response on GET /old, got %v", old["responses"])
	}

	// Verify interface handler (ServerInterface.ListItems) resolved via ConcreteMethod,
	// with rate limit, language query, optional access, and generic Page[Item] response.
	listOp := paths["/api/v1/items"].(map[string]any)["get"].(map[string]any)
	if listOp["x-access"] != "optional" {
		t.Fatalf("GET /api/v1/items x-access = %v, want optional", listOp["x-access"])
	}
	if listOp["description"] != "List catalog items." {
		t.Fatalf("GET /api/v1/items description = %v", listOp["description"])
	}
	listParams := listOp["parameters"].([]any)
	paramNames := map[string]bool{}
	for _, p := range listParams {
		paramNames[p.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{"cursor", "lang", "limit", "sort", "tag"} {
		if !paramNames[want] {
			t.Errorf("GET /api/v1/items missing query param %q (got %v)", want, paramNames)
		}
	}

	// Verify POST /api/v1/items has step-up, bearer security, self-validating min/maxLength,
	// and nullable $ref using anyOf.
	createOp := paths["/api/v1/items"].(map[string]any)["post"].(map[string]any)
	if createOp["x-step-up"] != true {
		t.Fatalf("POST /api/v1/items missing x-step-up")
	}
	if createOp["security"] == nil {
		t.Fatalf("POST /api/v1/items missing bearer security")
	}
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	createReq := schemas["CreateItemRequest"].(map[string]any)
	titleProp := createReq["properties"].(map[string]any)["title"].(map[string]any)
	if titleProp["minLength"] != float64(3) || titleProp["maxLength"] != float64(80) {
		t.Fatalf("expected validate min=3,max=80 from self-validating Validate(), got %v", titleProp)
	}
	itemSchema := schemas["Item"].(map[string]any)
	authorProp := itemSchema["properties"].(map[string]any)["author"].(map[string]any)
	if _, ok := authorProp["anyOf"]; !ok {
		t.Fatalf("expected nullable $ref with anyOf, got %v", authorProp)
	}

	// Verify closure group permission (DELETE /api/v1/admin/items/{id}) & x-empty-body on 401.
	delOp := paths["/api/v1/admin/items/{id}"].(map[string]any)["delete"].(map[string]any)
	if delOp["x-access"] != "permission" || delOp["x-stability"] != apicontract.StabilityInternal {
		t.Fatalf("DELETE /api/v1/admin/items/{id} metadata unexpected: %v", delOp)
	}
	delPerms := delOp["x-permissions"].([]any)
	if len(delPerms) != 1 || delPerms[0] != "root:items:delete" {
		t.Fatalf("DELETE permissions = %v, want [root:items:delete]", delPerms)
	}
	del401 := delOp["responses"].(map[string]any)["401"].(map[string]any)
	if del401["x-empty-body"] != true {
		t.Fatalf("expected x-empty-body on 401 response, got %v", del401)
	}

	// Verify factory wrapper delegation (AdminGate -> RequirePermission).
	statsOp := paths["/api/v1/admin/stats"].(map[string]any)["get"].(map[string]any)
	statsPerms := statsOp["x-permissions"].([]any)
	if len(statsPerms) != 1 || statsPerms[0] != "root:admin:manage" {
		t.Fatalf("GET /api/v1/admin/stats permissions = %v, want [root:admin:manage]", statsPerms)
	}

	// Verify Bind3 path URI constraint (uuid format on /api/v1/items/{id}).
	getOp := paths["/api/v1/items/{id}"].(map[string]any)["get"].(map[string]any)
	getParams := getOp["parameters"].([]any)
	foundUUID := false
	for _, p := range getParams {
		pm := p.(map[string]any)
		if pm["name"] == "id" && pm["in"] == "path" {
			if pm["schema"].(map[string]any)["format"] == "uuid" {
				foundUUID = true
			}
		}
	}
	if !foundUUID {
		t.Fatalf("expected uuid format on /api/v1/items/{id} path param from Bind3, got %v", getParams)
	}

	// Verify upstream mounts and EnrichUpstream excluded list (sorted).
	upstreams := doc["x-upstream-mounts"].([]any)
	if len(upstreams) != 2 {
		t.Fatalf("expected 2 upstreams, got %d: %v", len(upstreams), upstreams)
	}
	foundExcluded := false
	for _, u := range upstreams {
		um := u.(map[string]any)
		if um["path"] == "/billing/*any" {
			excl := um["excluded"].([]any)
			if len(excl) == 2 && excl[0] == "GET /v1/debug" && excl[1] == "POST /v1/legacy" {
				foundExcluded = true
			}
		}
	}
	if !foundExcluded {
		t.Fatalf("expected sorted excluded list on /billing/*any upstream, got %v", upstreams)
	}

	// Verify TypeScript output.
	ts := string(contract.TypeScript(version))
	for _, want := range []string{
		"export const API_CONTRACT_VERSION = '" + version + "'",
		"export interface ItemPage {",
		"export interface Item {",
		"author: Author | null",
		"export interface ApiRoutes {",
		"'GET /api/v1/items': {",
		"'POST /api/v1/items': {",
		"export type RouteResponse<R extends ApiRoute> = ApiRoutes[R]['response']",
	} {
		if !strings.Contains(ts, want) {
			t.Errorf("TypeScript output missing %q", want)
		}
	}
}

func TestAlternativeOptionsOneOfAndErrorNormalizer(t *testing.T) {
	cfg := sampleConfig(t)
	cfg.EmitEmptyBodyExtension = false
	cfg.NullableRefKeyword = "oneOf"
	cfg.UpstreamExcludedKey = "shadowed_by_host"
	cfg.ErrorEnvelopeType = samplePkg + ".ErrorEnvelope"
	cfg.NonNullableRequiredRequestFields = true
	cfg.NoRouteUpstream = &apicontract.Upstream{
		Method: "ANY",
		Path:   "/api/*",
		Note:   "Normalized 404 fallback",
	}

	contract, err := apicontract.Generate(repoRoot(t), cfg)
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	raw, _ := contract.OpenAPI()
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	authorProp := schemas["Item"].(map[string]any)["properties"].(map[string]any)["author"].(map[string]any)
	if _, ok := authorProp["oneOf"]; !ok {
		t.Fatalf("expected oneOf nullable ref, got %v", authorProp)
	}

	// NonNullableRequiredRequestFields makes *string with binding:"required" non-nullable.
	noteProp := schemas["CreateItemRequest"].(map[string]any)["properties"].(map[string]any)["note"].(map[string]any)
	if noteProp["type"] != "string" {
		t.Fatalf("expected required *string request field to be non-nullable string, got %v", noteProp["type"])
	}

	// ErrorNormalizer rewrote DELETE 403 empty response to ErrorEnvelope JSON and omitted x-empty-body.
	paths := doc["paths"].(map[string]any)
	delOp := paths["/api/v1/admin/items/{id}"].(map[string]any)["delete"].(map[string]any)
	del403 := delOp["responses"].(map[string]any)["403"].(map[string]any)
	if _, hasJSON := del403["content"].(map[string]any)["application/json"]; !hasJSON {
		t.Fatalf("expected ErrorNormalizer to rewrite 403 to JSON ErrorEnvelope, got %v", del403)
	}
	del401 := delOp["responses"].(map[string]any)["401"].(map[string]any)
	if _, hasEmpty := del401["x-empty-body"]; hasEmpty {
		t.Fatalf("did not expect x-empty-body when EmitEmptyBodyExtension is false")
	}

	// UpstreamExcludedKey and NoRouteUpstream.
	upstreams := doc["x-upstream-mounts"].([]any)
	if len(upstreams) != 3 {
		t.Fatalf("expected 3 upstreams (including NoRouteUpstream), got %d", len(upstreams))
	}
	foundShadowed, foundNoRoute := false, false
	for _, u := range upstreams {
		um := u.(map[string]any)
		if _, ok := um["shadowed_by_host"]; ok {
			foundShadowed = true
		}
		if um["path"] == "/api/*" && um["owner"] == helpersMod {
			foundNoRoute = true
		}
	}
	if !foundShadowed || !foundNoRoute {
		t.Fatalf("expected shadowed_by_host and NoRouteUpstream, got %v", upstreams)
	}

	// Validate oneOf response with Document.ValidateResponse.
	parsed, err := apicontract.ParseDocument(raw)
	if err != nil {
		t.Fatalf("ParseDocument: %v", err)
	}
	validNullAuthor := `{"id":"00000000-0000-0000-0000-000000000001","title":"A","created_at":"2026-01-01T00:00:00Z","author":null,"metadata":{}}`
	if err := parsed.ValidateResponse("GET", "/api/v1/items/:id", 200, "application/json", []byte(validNullAuthor)); err != nil {
		t.Fatalf("expected valid null author with oneOf, got %v", err)
	}
	validAuthor := `{"id":"00000000-0000-0000-0000-000000000001","title":"A","created_at":"2026-01-01T00:00:00Z","author":{"id":"00000000-0000-0000-0000-000000000002","name":"Alice"},"metadata":{}}`
	if err := parsed.ValidateResponse("GET", "/api/v1/items/:id", 200, "application/json; charset=utf-8", []byte(validAuthor)); err != nil {
		t.Fatalf("expected valid non-null author with oneOf, got %v", err)
	}
}

func TestDriftWriteStaleAndCLI(t *testing.T) {
	cfg := sampleConfig(t)
	contract, err := apicontract.Generate(repoRoot(t), cfg)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	outDir := t.TempDir()
	files := contract.Files()
	if len(files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(files))
	}

	// Before writing, both files are stale.
	stale := apicontract.Stale(outDir, files)
	if len(stale) != 2 {
		t.Fatalf("expected 2 stale files before write, got %v", stale)
	}

	// After writing, nothing is stale.
	if err := apicontract.Write(outDir, files); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if stale := apicontract.Stale(outDir, files); len(stale) != 0 {
		t.Fatalf("expected 0 stale files after write, got %v", stale)
	}

	// Mutating one file makes only that file stale.
	oaPath := filepath.Join(outDir, apicontract.DefaultOpenAPIPath)
	if err := os.WriteFile(oaPath, []byte(`{"stale":true}`), 0o644); err != nil {
		t.Fatalf("mutate openapi: %v", err)
	}
	stale = apicontract.Stale(outDir, files)
	if len(stale) != 1 || stale[0] != apicontract.DefaultOpenAPIPath {
		t.Fatalf("expected only %s stale, got %v", apicontract.DefaultOpenAPIPath, stale)
	}

	// RunCLI write + check against a temp directory using repoRoot-relative output paths.
	cliDir := t.TempDir()
	cfgCLI := sampleConfig(t)
	relOpenAPI, err := filepath.Rel(repoRoot(t), filepath.Join(cliDir, "openapi.json"))
	if err != nil {
		t.Fatalf("rel openapi: %v", err)
	}
	relTS, err := filepath.Rel(repoRoot(t), filepath.Join(cliDir, "contract.gen.ts"))
	if err != nil {
		t.Fatalf("rel ts: %v", err)
	}
	cfgCLI.OpenAPIPath = relOpenAPI
	cfgCLI.TypeScriptPath = relTS
	cfgCLI.GenerateCommand = "go run ./cmd/gen"

	var stderr bytes.Buffer
	if err := apicontract.RunCLI(cfgCLI, []string{"-dir", repoRoot(t), "-check"}, &stderr); err == nil {
		t.Fatalf("expected -check to fail before writing")
	} else if !strings.Contains(err.Error(), "go run ./cmd/gen") {
		t.Fatalf("expected GenerateCommand in stale error, got: %v", err)
	}
	if err := apicontract.RunCLI(cfgCLI, []string{"-dir", repoRoot(t)}, &stderr); err != nil {
		t.Fatalf("RunCLI write failed: %v", err)
	}
	if err := apicontract.RunCLI(cfgCLI, []string{"-dir", repoRoot(t), "-check"}, &stderr); err != nil {
		t.Fatalf("RunCLI -check failed after write: %v", err)
	}
}

func TestDocumentMatchAndValidateResponse(t *testing.T) {
	cfg := sampleConfig(t)
	contract, err := apicontract.Generate(repoRoot(t), cfg)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	raw, _ := contract.OpenAPI()
	tmp := filepath.Join(t.TempDir(), "openapi.json")
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		t.Fatalf("write temp openapi: %v", err)
	}
	doc, err := apicontract.Load(tmp)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if got := doc.Match("/api/v1/items/123"); got != "/api/v1/items/{id}" {
		t.Fatalf("Match(/api/v1/items/123) = %q, want /api/v1/items/{id}", got)
	}
	if got := doc.Match("/api/v1/items"); got != "/api/v1/items" {
		t.Fatalf("Match(/api/v1/items) = %q, want /api/v1/items", got)
	}
	if got := doc.Match("/api/v1/nonexistent/a/b/c"); got != "" {
		t.Fatalf("Match(nonexistent) = %q, want empty", got)
	}

	// Valid JSON response.
	okBody := `{"id":"00000000-0000-0000-0000-000000000001","title":"Book","created_at":"2026-01-01T00:00:00Z","author":null,"metadata":{"k":"v"}}`
	if err := doc.ValidateResponse("GET", "/api/v1/items/:id", 200, "application/json", []byte(okBody)); err != nil {
		t.Fatalf("expected valid response, got %v", err)
	}

	// Missing required field fails.
	missingReq := `{"id":"00000000-0000-0000-0000-000000000001"}`
	if err := doc.ValidateResponse("GET", "/api/v1/items/:id", 200, "application/json", []byte(missingReq)); err == nil {
		t.Fatalf("expected error for missing required fields")
	}

	// Undeclared extra property fails (additionalProperties: false on response schemas).
	extraProp := `{"id":"00000000-0000-0000-0000-000000000001","title":"Book","created_at":"2026-01-01T00:00:00Z","author":null,"metadata":{},"extra":1}`
	if err := doc.ValidateResponse("GET", "/api/v1/items/:id", 200, "application/json", []byte(extraProp)); err == nil {
		t.Fatalf("expected error for undeclared property")
	}

	// Non-JSON content type validation (text/csv declared on export, text/xml undeclared).
	if err := doc.ValidateResponse("GET", "/api/v1/items/:id/export", 200, "text/csv; charset=utf-8", []byte("a,b\n1,2\n")); err != nil {
		t.Fatalf("expected declared text/csv to pass, got %v", err)
	}
	if err := doc.ValidateResponse("GET", "/api/v1/items/:id/export", 200, "text/xml", []byte("<x/>")); err == nil {
		t.Fatalf("expected undeclared text/xml to fail")
	}

	// Empty body allowed when x-empty-body is true (DELETE 401), rejected when JSON required (GET 200).
	if err := doc.ValidateResponse("DELETE", "/api/v1/admin/items/:id", 401, "", nil); err != nil {
		t.Fatalf("expected empty body on x-empty-body 401 to pass, got %v", err)
	}
	if err := doc.ValidateResponse("GET", "/api/v1/items/:id", 200, "application/json", nil); err == nil {
		t.Fatalf("expected empty body on JSON 200 to fail")
	}

	// Undeclared status fails.
	if err := doc.ValidateResponse("GET", "/api/v1/items/:id", 418, "application/json", []byte(`{}`)); err == nil {
		t.Fatalf("expected undeclared status 418 to fail")
	}
}

func TestGenerateValidationErrors(t *testing.T) {
	t.Run("missing untypedResponses entry", func(t *testing.T) {
		cfg := sampleConfig(t)
		cfg.UntypedResponses = nil
		_, err := apicontract.Generate(repoRoot(t), cfg)
		if err == nil || !strings.Contains(err.Error(), "response is map/any JSON") {
			t.Fatalf("expected untyped JSON error, got %v", err)
		}
	})

	t.Run("stale untypedResponses entry", func(t *testing.T) {
		cfg := sampleConfig(t)
		cfg.UntypedResponses["GET /api/v1/ghost"] = "old"
		_, err := apicontract.Generate(repoRoot(t), cfg)
		if err == nil || !strings.Contains(err.Error(), "stale untypedResponses entry") {
			t.Fatalf("expected stale untypedResponses error, got %v", err)
		}
	})

	t.Run("stale upstreamMounts entry", func(t *testing.T) {
		cfg := sampleConfig(t)
		cfg.UpstreamMounts["GET /ghost/*any"] = apicontract.Mount{Owner: "example.com/ghost"}
		_, err := apicontract.Generate(repoRoot(t), cfg)
		if err == nil || !strings.Contains(err.Error(), "stale upstreamMounts entry") {
			t.Fatalf("expected stale upstreamMounts error, got %v", err)
		}
	})

	t.Run("invalid NullableRefKeyword", func(t *testing.T) {
		cfg := sampleConfig(t)
		cfg.NullableRefKeyword = "allOf"
		_, err := apicontract.Generate(repoRoot(t), cfg)
		if err == nil || !strings.Contains(err.Error(), "NullableRefKeyword") {
			t.Fatalf("expected NullableRefKeyword error, got %v", err)
		}
	})
}
