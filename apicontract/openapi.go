package apicontract

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
)

func (c *Contract) name(key string) string { return c.names[key] }

// OpenAPI renders the contract as deterministic OpenAPI 3.1 JSON and returns
// its content-addressed version, which the generated clients embed.
func (c *Contract) OpenAPI() ([]byte, string) {
	sum := sha256.Sum256(marshal(c.openAPIDoc("")))
	version := "1.0.0+" + hex.EncodeToString(sum[:])[:16]
	return marshal(c.openAPIDoc(version)), version
}

func marshal(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func (c *Contract) openAPIDoc(version string) map[string]any {
	paths := map[string]any{}
	for _, op := range c.Operations {
		item, _ := paths[op.Path].(map[string]any)
		if item == nil {
			item = map[string]any{}
			paths[op.Path] = item
		}
		item[strings.ToLower(op.Method)] = c.openAPIOperation(op)
	}
	schemas := map[string]any{}
	for key, comp := range c.schemas.components {
		s := c.openAPISchema(comp.schema)
		if comp.mode == responseMode && comp.schema.Type == "object" {
			s["additionalProperties"] = false
		}
		schemas[c.name(key)] = s
	}
	var upstreams []any
	for _, u := range c.Upstreams {
		m := map[string]any{"method": u.Method, "path": u.Path, "owner": u.Owner, "version": u.Version}
		if u.Note != "" {
			m["note"] = u.Note
		}
		if len(u.Excluded) > 0 {
			m[c.cfg.UpstreamExcludedKey] = u.Excluded
		}
		upstreams = append(upstreams, m)
	}
	info := map[string]any{
		"title":       c.cfg.Title,
		"description": c.cfg.Description,
	}
	if version != "" {
		info["version"] = version
	}
	return map[string]any{
		"openapi": "3.1.0",
		"info":    info,
		"paths":   paths,
		"components": map[string]any{
			"schemas":         schemas,
			"securitySchemes": map[string]any{"bearer": map[string]any{"type": "http", "scheme": "bearer"}},
		},
		"x-upstream-mounts": upstreams,
	}
}

func (c *Contract) openAPIOperation(op *Operation) map[string]any {
	out := map[string]any{
		"operationId": op.ID,
		"x-handler":   op.Handler,
		"x-surface":   op.Surface,
		"x-access":    op.Access,
		"x-stability": op.Stability,
	}
	if len(op.Permissions) > 0 {
		out["x-permissions"] = op.Permissions
	}
	if op.StepUp {
		out["x-step-up"] = true
	}
	if len(op.RateLimits) > 0 {
		out["x-rate-limits"] = op.RateLimits
	}
	if op.Note != "" {
		out["description"] = op.Note
	}
	if op.Access == "authenticated" || op.Access == "permission" {
		out["security"] = []any{map[string]any{"bearer": []any{}}}
	}
	var params []any
	for _, p := range op.PathParams {
		params = append(params, map[string]any{"name": p.Name, "in": "path", "required": true, "schema": c.openAPISchema(p.Schema)})
	}
	for _, p := range op.Query {
		params = append(params, map[string]any{"name": p.Name, "in": "query", "required": p.Required, "schema": c.openAPISchema(p.Schema)})
	}
	if len(params) > 0 {
		out["parameters"] = params
	}
	if op.Body != nil {
		media := map[string]any{}
		if op.Body.Schema != nil {
			media["schema"] = c.openAPISchema(op.Body.Schema)
		}
		out["requestBody"] = map[string]any{"required": true, "content": map[string]any{op.Body.ContentType: media}}
	}
	responses := map[string]any{}
	for _, r := range op.Responses {
		resp := map[string]any{"description": httpStatusText(r.Status)}
		if c.cfg.EmitEmptyBodyExtension && r.Empty && len(r.ContentTypes) > 0 {
			resp["x-empty-body"] = true
		}
		if len(r.ContentTypes) > 0 {
			content := map[string]any{}
			for _, ct := range r.ContentTypes {
				media := map[string]any{}
				if ct == contentJSON && r.Schema != nil {
					media["schema"] = c.openAPISchema(r.Schema)
				}
				content[ct] = media
			}
			resp["content"] = content
		}
		responses[strconv.Itoa(r.Status)] = resp
	}
	out["responses"] = responses
	return out
}

func (c *Contract) openAPISchema(s *Schema) map[string]any {
	if s.Ref != "" {
		ref := map[string]any{"$ref": "#/components/schemas/" + c.name(s.Ref)}
		if s.Nullable {
			return map[string]any{c.cfg.NullableRefKeyword: []any{ref, map[string]any{"type": "null"}}}
		}
		return ref
	}
	out := map[string]any{}
	if len(s.AnyOf) > 0 {
		var alts []any
		for _, alt := range s.AnyOf {
			alts = append(alts, c.openAPISchema(alt))
		}
		out["anyOf"] = alts
		return out
	}
	if s.Type != "" {
		if s.Nullable {
			out["type"] = []string{s.Type, "null"}
		} else {
			out["type"] = s.Type
		}
	}
	if s.Format != "" {
		out["format"] = s.Format
	}
	if len(s.Enum) > 0 {
		out["enum"] = s.Enum
	}
	if s.Items != nil {
		out["items"] = c.openAPISchema(s.Items)
	}
	if s.Type == "object" && (len(s.Properties) > 0 || s.Additional == nil) {
		props := map[string]any{}
		var required []string
		for _, p := range s.Properties {
			props[p.Name] = c.openAPISchema(p.Schema)
			if p.Required {
				required = append(required, p.Name)
			}
		}
		out["properties"] = props
		if len(required) > 0 {
			out["required"] = required
		}
	}
	if s.Additional != nil {
		out["additionalProperties"] = c.openAPISchema(s.Additional)
	}
	for k, v := range map[string]*float64{"minimum": s.Minimum, "maximum": s.Maximum} {
		if v != nil {
			out[k] = *v
		}
	}
	for k, v := range map[string]*int{"minLength": s.MinLength, "maxLength": s.MaxLength, "minItems": s.MinItems, "maxItems": s.MaxItems} {
		if v != nil {
			out[k] = *v
		}
	}
	if s.Default != "" {
		out["default"] = s.Default
	}
	return out
}

func httpStatusText(status int) string {
	if t := statusText[status]; t != "" {
		return t
	}
	return "Status " + strconv.Itoa(status)
}

var statusText = map[int]string{
	200: "OK", 201: "Created", 202: "Accepted", 204: "No Content", 301: "Moved Permanently",
	302: "Found", 304: "Not Modified", 307: "Temporary Redirect", 308: "Permanent Redirect",
	400: "Bad Request", 401: "Unauthorized", 403: "Forbidden", 404: "Not Found",
	409: "Conflict", 410: "Gone", 413: "Payload Too Large", 415: "Unsupported Media Type",
	422: "Unprocessable Entity", 429: "Too Many Requests", 500: "Internal Server Error",
	501: "Not Implemented", 502: "Bad Gateway", 503: "Service Unavailable",
}
