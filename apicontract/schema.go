package apicontract

import (
	"fmt"
	"go/types"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Schema is the JSON Schema subset the contract uses. Ref names a component
// by its internal key until names are assigned at emission.
type Schema struct {
	Ref        string
	Type       string // object, array, string, integer, number, boolean; "" = any JSON
	Format     string
	Nullable   bool
	Enum       []string
	Items      *Schema
	Properties []Property
	Additional *Schema
	AnyOf      []*Schema
	Minimum    *float64
	Maximum    *float64
	MinLength  *int
	MaxLength  *int
	MinItems   *int
	MaxItems   *int
	Default    string
	Text       bool // raw query text; clients may serialize numbers into it
}

// Property is a single named property on an object Schema.
type Property struct {
	Name     string
	Schema   *Schema
	Required bool
}

type mode int

const (
	responseMode mode = iota
	requestMode
)

type component struct {
	key    string
	base   string // Go-derived name before collision handling
	pkg    string
	mode   mode
	schema *Schema
}

type schemaBuilder struct {
	components                       map[string]*component
	validated                        map[string]bool
	selfValidating                   func(*types.Named) bool
	wellKnown                        map[string]Schema
	nullableLibrarySlicePrefixes     []string
	nonNullableRequiredRequestFields bool
}

func newSchemaBuilder(cfg Config) *schemaBuilder {
	wk := map[string]Schema{}
	for k, v := range defaultWellKnown {
		wk[k] = v
	}
	for k, v := range cfg.WellKnownSchemas {
		wk[k] = v
	}
	return &schemaBuilder{
		components:                       map[string]*component{},
		validated:                        map[string]bool{},
		wellKnown:                        wk,
		nullableLibrarySlicePrefixes:     cfg.NullableLibrarySlicePrefixes,
		nonNullableRequiredRequestFields: cfg.NonNullableRequiredRequestFields,
	}
}

// Wire types whose JSON form is not their Go structure.
var defaultWellKnown = map[string]Schema{
	"time.Time":                       {Type: "string", Format: "date-time"},
	"github.com/google/uuid.UUID":     {Type: "string", Format: "uuid"},
	"encoding/json.RawMessage":        {},
	"github.com/gin-gonic/gin.H":      {Type: "object", Additional: &Schema{}},
	"database/sql.NullString":         {Type: "string", Nullable: true},
	"database/sql.NullInt64":          {Type: "integer", Format: "int64", Nullable: true},
	"database/sql.NullTime":           {Type: "string", Format: "date-time", Nullable: true},
	"database/sql.NullBool":           {Type: "boolean", Nullable: true},
	"net/netip.Addr":                  {Type: "string"},
	"github.com/uptrace/bun.NullTime": {Type: "string", Format: "date-time", Nullable: true},
}

func qualifiedName(n *types.Named) string {
	if n.Obj().Pkg() == nil {
		return n.Obj().Name()
	}
	return n.Obj().Pkg().Path() + "." + n.Obj().Name()
}

func (b *schemaBuilder) schema(t types.Type, m mode) *Schema {
	switch t := types.Unalias(t).(type) {
	case *types.Pointer:
		return b.schema(t.Elem(), m)
	case *types.Named:
		qn := qualifiedName(t)
		if wk, ok := b.wellKnown[qn]; ok {
			s := wk
			return &s
		}
		if hasMethod(t, "MarshalJSON") {
			panic(fmt.Sprintf("%s implements json.Marshaler; add it to Config.WellKnownSchemas", qn))
		}
		if hasMethod(t, "MarshalText") {
			return &Schema{Type: "string"}
		}
		if _, ok := t.Underlying().(*types.Struct); !ok {
			return b.schema(t.Underlying(), m)
		}
		key := componentKey(t, m)
		if _, ok := b.components[key]; !ok {
			c := &component{key: key, base: componentBase(t), pkg: pkgName(t), mode: m}
			b.components[key] = c
			validated := b.validated[types.TypeString(t, nil)] || (b.selfValidating != nil && b.selfValidating(t))
			c.schema = b.structSchema(t.Underlying().(*types.Struct), m, validated)
		}
		return &Schema{Ref: key}
	case *types.Basic:
		return basicSchema(t)
	case *types.Slice:
		if elem, ok := t.Elem().Underlying().(*types.Basic); ok && elem.Kind() == types.Byte {
			return &Schema{Type: "string", Format: "byte"}
		}
		return &Schema{Type: "array", Items: b.schema(t.Elem(), m)}
	case *types.Array:
		return &Schema{Type: "array", Items: b.schema(t.Elem(), m)}
	case *types.Map:
		return &Schema{Type: "object", Additional: b.schema(t.Elem(), m)}
	case *types.Interface:
		return &Schema{}
	case *types.Struct:
		return b.structSchema(t, m, false)
	case *types.TypeParam:
		panic(fmt.Sprintf("uninstantiated type parameter %s", t))
	}
	panic(fmt.Sprintf("unsupported wire type %s", t))
}

func basicSchema(t *types.Basic) *Schema {
	switch {
	case t.Info()&types.IsBoolean != 0:
		return &Schema{Type: "boolean"}
	case t.Info()&types.IsInteger != 0:
		s := &Schema{Type: "integer"}
		switch t.Kind() {
		case types.Int64, types.Uint64, types.Int, types.Uint:
			s.Format = "int64"
		case types.Int32, types.Uint32:
			s.Format = "int32"
		}
		return s
	case t.Info()&types.IsFloat != 0:
		return &Schema{Type: "number"}
	case t.Info()&types.IsString != 0:
		return &Schema{Type: "string"}
	}
	panic(fmt.Sprintf("unsupported basic type %s", t))
}

func hasMethod(t *types.Named, name string) bool {
	for _, typ := range []types.Type{t, types.NewPointer(t)} {
		ms := types.NewMethodSet(typ)
		for i := 0; i < ms.Len(); i++ {
			if ms.At(i).Obj().Name() == name {
				return true
			}
		}
	}
	return false
}

type field struct {
	name     string
	typ      types.Type
	tag      reflect.StructTag
	depth    int
	tagged   bool
	index    int
	optional bool
	asString bool
	library  bool
}

// wireFields applies encoding/json's field visibility and embedding rules.
func wireFields(st *types.Struct, tagKey string, wk map[string]Schema, libraryPrefixes []string) []field {
	var all []field
	var walk func(st *types.Struct, depth int, seen map[*types.Struct]bool)
	order := 0
	walk = func(st *types.Struct, depth int, seen map[*types.Struct]bool) {
		if seen[st] {
			return
		}
		seen[st] = true
		defer delete(seen, st)
		for i := 0; i < st.NumFields(); i++ {
			f := st.Field(i)
			tag := reflect.StructTag(st.Tag(i))
			name, opts, _ := strings.Cut(tag.Get(tagKey), ",")
			if name == "-" && opts == "" {
				continue
			}
			ft := types.Unalias(f.Type())
			if f.Embedded() && name == "" {
				et := ft
				if p, ok := et.(*types.Pointer); ok {
					et = types.Unalias(p.Elem())
				}
				if es, ok := et.Underlying().(*types.Struct); ok {
					if _, isNamed := et.(*types.Named); !isNamed || !wellKnownNamed(et, wk) {
						walk(es, depth+1, seen)
						continue
					}
				}
				if !f.Exported() {
					continue
				}
			} else if !f.Exported() {
				continue
			}
			order++
			wire := name
			if wire == "" {
				wire = f.Name()
			}
			isLibrary := false
			if f.Pkg() != nil {
				for _, pfx := range libraryPrefixes {
					if strings.HasPrefix(f.Pkg().Path(), pfx) {
						isLibrary = true
						break
					}
				}
			}
			all = append(all, field{
				name:     wire,
				typ:      f.Type(),
				tag:      tag,
				depth:    depth,
				tagged:   name != "",
				index:    order,
				optional: hasOpt(opts, "omitempty") || hasOpt(opts, "omitzero"),
				asString: hasOpt(opts, "string"),
				library:  isLibrary,
			})
		}
	}
	walk(st, 0, map[*types.Struct]bool{})

	byName := map[string][]field{}
	for _, f := range all {
		byName[f.name] = append(byName[f.name], f)
	}
	var out []field
	for _, fs := range byName {
		sort.SliceStable(fs, func(i, j int) bool {
			if fs[i].depth != fs[j].depth {
				return fs[i].depth < fs[j].depth
			}
			return fs[i].tagged && !fs[j].tagged
		})
		if len(fs) > 1 && fs[0].depth == fs[1].depth && fs[0].tagged == fs[1].tagged {
			continue
		}
		out = append(out, fs[0])
	}
	sort.Slice(out, func(i, j int) bool { return out[i].index < out[j].index })
	return out
}

func wellKnownNamed(t types.Type, wk map[string]Schema) bool {
	n, ok := t.(*types.Named)
	if !ok {
		return false
	}
	_, ok = wk[qualifiedName(n)]
	return ok || hasMethod(n, "MarshalJSON") || hasMethod(n, "MarshalText")
}

func hasOpt(opts, want string) bool {
	for _, o := range strings.Split(opts, ",") {
		if o == want {
			return true
		}
	}
	return false
}

// structSchema builds an object; for requests it records the validator rules
// gin enforces (binding) and, when the handler validates the struct, validate.
func (b *schemaBuilder) structSchema(st *types.Struct, m mode, validated bool) *Schema {
	s := &Schema{Type: "object"}
	for _, f := range wireFields(st, "json", b.wellKnown, b.nullableLibrarySlicePrefixes) {
		fs := b.fieldSchema(f, m)
		required := m == responseMode && !f.optional
		if m == requestMode {
			rules := f.tag.Get("binding")
			if validated && f.tag.Get("validate") != "" {
				rules = strings.Trim(rules+","+f.tag.Get("validate"), ",")
			}
			applyBinding(fs, rules)
			required = hasOpt(rules, "required")
		}
		s.Properties = append(s.Properties, Property{Name: f.name, Schema: fs, Required: required})
	}
	return s
}

func (b *schemaBuilder) fieldSchema(f field, m mode) *Schema {
	s := &Schema{Type: "string"}
	if !f.asString {
		s = b.schema(f.typ, m)
	}
	_, isPtr := types.Unalias(f.typ).(*types.Pointer)
	_, isIface := types.Unalias(f.typ).Underlying().(*types.Interface)
	// encoding/json writes a nil map as null, and a nil slice of a library type.
	_, isMap := types.Unalias(f.typ).Underlying().(*types.Map)
	_, isSlice := types.Unalias(f.typ).Underlying().(*types.Slice)
	requiredRequestField := b.nonNullableRequiredRequestFields && m == requestMode && hasOpt(f.tag.Get("binding"), "required")
	if (isPtr || isIface || isMap || (isSlice && f.library && !f.asString)) && (m == requestMode || !f.optional) && !requiredRequestField {
		s = nullable(s)
	}
	return s
}

func nullable(s *Schema) *Schema {
	if s.Type == "" && s.Ref == "" && len(s.AnyOf) == 0 {
		return s
	}
	c := *s
	c.Nullable = true
	return &c
}

// applyBinding records the go-playground validator rules gin enforces.
func applyBinding(s *Schema, rules string) {
	if rules == "" {
		return
	}
	for _, rule := range strings.Split(rules, ",") {
		name, arg, _ := strings.Cut(rule, "=")
		switch name {
		case "oneof":
			s.Enum = strings.Fields(arg)
		case "uuid", "uuid4":
			s.Format = "uuid"
		case "email":
			s.Format = "email"
		case "url", "http_url":
			s.Format = "uri"
		case "min", "gte", "max", "lte", "len":
			n, err := strconv.ParseFloat(arg, 64)
			if err != nil {
				continue
			}
			lower := name == "min" || name == "gte" || name == "len"
			upper := name == "max" || name == "lte" || name == "len"
			switch s.Type {
			case "integer", "number":
				if lower {
					s.Minimum = &n
				}
				if upper {
					s.Maximum = &n
				}
			case "string":
				if lower {
					s.MinLength = intPtr(int(n))
				}
				if upper {
					s.MaxLength = intPtr(int(n))
				}
			case "array":
				if lower {
					s.MinItems = intPtr(int(n))
				}
				if upper {
					s.MaxItems = intPtr(int(n))
				}
			}
		}
	}
}

func intPtr(v int) *int { return &v }

func componentKey(t *types.Named, m mode) string {
	prefix := "res:"
	if m == requestMode {
		prefix = "req:"
	}
	return prefix + types.TypeString(t, nil)
}

func pkgName(t *types.Named) string {
	if t.Obj().Pkg() == nil {
		return ""
	}
	return t.Obj().Pkg().Name()
}

// componentBase names generic instantiations after their arguments, e.g.
// response.List[*artist.ListItem] -> ListItemList.
func componentBase(t *types.Named) string {
	name := t.Obj().Name()
	args := t.TypeArgs()
	if args == nil {
		return name
	}
	var parts []string
	for i := 0; i < args.Len(); i++ {
		parts = append(parts, typeArgName(args.At(i)))
	}
	return strings.Join(parts, "") + name
}

func typeArgName(t types.Type) string {
	switch t := types.Unalias(t).(type) {
	case *types.Pointer:
		return typeArgName(t.Elem())
	case *types.Named:
		return componentBase(t)
	case *types.Slice:
		return typeArgName(t.Elem()) + "Array"
	case *types.Basic:
		return exportName(t.Name())
	}
	return "Value"
}

func exportName(s string) string {
	var b strings.Builder
	upper := true
	for _, r := range s {
		if r == '_' || r == '-' || r == ' ' {
			upper = true
			continue
		}
		if upper {
			r = unicode.ToUpper(r)
			upper = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// reservedNames are TypeScript/DOM globals and generated helpers a component must not shadow.
var reservedNames = map[string]bool{
	"Error": true, "Object": true, "Response": true, "Request": true, "Date": true,
	"Map": true, "Set": true, "Record": true, "Array": true, "Promise": true,
	"File": true, "Blob": true, "Event": true, "Comment": true, "Node": true,
	"Element": true, "Document": true, "Location": true, "Image": true, "Audio": true,
	"Text": true, "Range": true, "Selection": true, "Storage": true, "Notification": true,
	"Headers": true, "Symbol": true, "String": true, "Number": true, "Boolean": true,
	"FormData": true, "ApiRoutes": true, "ApiRoute": true, "RouteResponse": true,
	"RouteQuery": true, "RouteBody": true,
}

// assignNames resolves collisions deterministically: package prefix for
// distinct types sharing a name, then an Input suffix for request shapes.
func (b *schemaBuilder) assignNames() map[string]string {
	byBase := map[string][]*component{}
	for _, c := range b.components {
		base := exportName(c.base)
		if reservedNames[base] {
			base = "Api" + base
		}
		byBase[base] = append(byBase[base], c)
	}
	names := map[string]string{}
	for base, cs := range byBase {
		distinct := map[string]bool{}
		for _, c := range cs {
			distinct[strings.TrimPrefix(strings.TrimPrefix(c.key, "res:"), "req:")] = true
		}
		for _, c := range cs {
			name := base
			if len(distinct) > 1 {
				name = exportName(c.pkg) + base
			}
			if c.mode == requestMode {
				for _, other := range cs {
					if other.mode == responseMode {
						name += "Input"
						break
					}
				}
			}
			names[c.key] = name
		}
	}
	seen := map[string]string{}
	for _, key := range sortedKeys(names) {
		if prev, ok := seen[names[key]]; ok {
			panic(fmt.Sprintf("component name %s collides for %s and %s", names[key], prev, key))
		}
		seen[names[key]] = key
	}
	return names
}
