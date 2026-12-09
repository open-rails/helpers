package apicontract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

// Document is a parsed OpenAPI contract used by tests to validate live HTTP
// responses against the declared schemas.
type Document struct {
	doc map[string]any
}

// Load reads and parses an OpenAPI JSON contract from path.
func Load(path string) (*Document, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseDocument(data)
}

// ParseDocument parses an OpenAPI JSON contract from raw bytes.
func ParseDocument(data []byte) (*Document, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	return &Document{doc: doc}, nil
}

// Match resolves a concrete request path to its contract path template, or "".
func (d *Document) Match(requestPath string) string {
	paths, _ := d.doc["paths"].(map[string]any)
	segs := strings.Split(strings.TrimSuffix(requestPath, "/"), "/")
	best := ""
	for template := range paths {
		tsegs := strings.Split(template, "/")
		if len(tsegs) != len(segs) {
			continue
		}
		ok := true
		for i := range segs {
			if tsegs[i] != segs[i] && !(strings.HasPrefix(tsegs[i], "{") && segs[i] != "") {
				ok = false
				break
			}
		}
		// Literal segments beat parameters, matching gin's routing priority.
		if ok && (best == "" || strings.Count(template, "{") < strings.Count(best, "{")) {
			best = template
		}
	}
	return best
}

// ValidateResponse checks a response against the operation registered for
// method and gin path (e.g. "/api/v1/artists/:id") or contract path template.
// contentType is the response's Content-Type header: a JSON body (or empty
// contentType) is validated against the declared schema; any other media type
// must be declared on the response.
func (d *Document) ValidateResponse(method, ginPath string, status int, contentType string, body []byte) error {
	paths, _ := d.doc["paths"].(map[string]any)
	item, ok := paths[ginParam.ReplaceAllString(ginPath, "{$1}")].(map[string]any)
	if !ok {
		return fmt.Errorf("%s %s is not in the contract", method, ginPath)
	}
	op, ok := item[strings.ToLower(method)].(map[string]any)
	if !ok {
		return fmt.Errorf("%s %s is not in the contract", method, ginPath)
	}
	responses, _ := op["responses"].(map[string]any)
	resp, ok := responses[strconv.Itoa(status)].(map[string]any)
	if !ok {
		return fmt.Errorf("%s %s: status %d is not declared", method, ginPath, status)
	}
	content, _ := resp["content"].(map[string]any)
	media, hasJSON := content[contentJSON].(map[string]any)
	actual := mediaType(contentType)
	if actual != "" && actual != contentJSON {
		if _, declared := content[actual]; !declared {
			return fmt.Errorf("%s %s %d: undeclared content type %q", method, ginPath, status, actual)
		}
		return nil
	}
	if len(bytes.TrimSpace(body)) == 0 {
		if optional, _ := resp["x-empty-body"].(bool); hasJSON && !optional {
			return fmt.Errorf("%s %s %d: declared JSON body is empty", method, ginPath, status)
		}
		return nil
	}
	if !hasJSON {
		return fmt.Errorf("%s %s %d: undeclared JSON body", method, ginPath, status)
	}
	schema, ok := media["schema"].(map[string]any)
	if !ok {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return fmt.Errorf("%s %s %d: %w", method, ginPath, status, err)
	}
	if err := d.validate(schema, value, "$"); err != nil {
		return fmt.Errorf("%s %s %d: %w", method, ginPath, status, err)
	}
	return nil
}

func (d *Document) resolve(schema map[string]any) map[string]any {
	for {
		ref, ok := schema["$ref"].(string)
		if !ok {
			return schema
		}
		name := strings.TrimPrefix(ref, "#/components/schemas/")
		components, _ := d.doc["components"].(map[string]any)
		schemas, _ := components["schemas"].(map[string]any)
		schema, _ = schemas[name].(map[string]any)
	}
}

func (d *Document) validate(schema map[string]any, v any, at string) error {
	schema = d.resolve(schema)
	for _, keyword := range []string{"anyOf", "oneOf"} {
		if alts, ok := schema[keyword].([]any); ok {
			matches := 0
			var errs []string
			for _, alt := range alts {
				err := d.validate(alt.(map[string]any), v, at)
				if err == nil {
					matches++
				} else {
					errs = append(errs, err.Error())
				}
			}
			if matches == 0 {
				return fmt.Errorf("%s matches no alternative: %s", at, strings.Join(errs, "; "))
			}
			if keyword == "oneOf" && matches != 1 {
				return fmt.Errorf("%s matches %d oneOf alternatives", at, matches)
			}
			return nil
		}
	}
	if !typeMatches(schema["type"], v) {
		return fmt.Errorf("%s: %s does not match type %v", at, jsonKind(v), schema["type"])
	}
	if enum, ok := schema["enum"].([]any); ok {
		if s, isStr := v.(string); isStr {
			found := false
			for _, e := range enum {
				found = found || e == s
			}
			if !found {
				return fmt.Errorf("%s: %q not in enum", at, s)
			}
		}
	}
	switch v := v.(type) {
	case []any:
		items, _ := schema["items"].(map[string]any)
		for i, item := range v {
			if items != nil {
				if err := d.validate(items, item, fmt.Sprintf("%s[%d]", at, i)); err != nil {
					return err
				}
			}
		}
	case map[string]any:
		props, _ := schema["properties"].(map[string]any)
		if required, ok := schema["required"].([]any); ok {
			for _, r := range required {
				if _, present := v[r.(string)]; !present {
					return fmt.Errorf("%s: missing required %q", at, r)
				}
			}
		}
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if ps, ok := props[k].(map[string]any); ok {
				if err := d.validate(ps, v[k], at+"."+k); err != nil {
					return err
				}
				continue
			}
			switch extra := schema["additionalProperties"].(type) {
			case bool:
				if !extra {
					return fmt.Errorf("%s: undeclared property %q", at, k)
				}
			case map[string]any:
				if err := d.validate(extra, v[k], at+"."+k); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func typeMatches(want any, v any) bool {
	switch w := want.(type) {
	case nil:
		return true
	case string:
		return kindMatches(w, v)
	case []any:
		for _, t := range w {
			if kindMatches(t.(string), v) {
				return true
			}
		}
	}
	return false
}

func kindMatches(want string, v any) bool {
	switch want {
	case "null":
		return v == nil
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		_, err := n.Int64()
		return err == nil
	case "array":
		_, ok := v.([]any)
		return ok
	case "object":
		_, ok := v.(map[string]any)
		return ok
	}
	return false
}

func jsonKind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case json.Number:
		return "number"
	case []any:
		return "array"
	}
	return "object"
}
