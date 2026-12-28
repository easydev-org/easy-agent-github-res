// Package gqlschema compiles the bundled subset of GitHub's GraphQL schema
// (schema.graphql) into a graphql-go executable schema. Every field is routed
// through a FieldResolver so the proxy can implement exactly the parts it
// supports while GraphQL itself handles parsing, validation, introspection,
// variables, fragments and aliases.
package gqlschema

import (
	_ "embed"
	"fmt"
	"strings"

	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/language/ast"
	"github.com/graphql-go/graphql/language/parser"
	"github.com/graphql-go/graphql/language/source"
)

//go:embed schema.graphql
var SDL string

// wrappedScalars maps GitHub custom scalars that are semantically JSON numbers
// to GraphQL built-in numeric types so Int literals/variables validate.
var wrappedScalars = map[string]string{"BigInt": "int", "GitTimestamp": "string"}

// FieldResolver resolves a single field; parentType is the GraphQL type name
// (e.g. "Repository"), field is the field name, src is the parent value.
type FieldResolver func(parentType string, p graphql.ResolveParams) (interface{}, error)

// Build compiles the embedded schema and wires every field to resolve.
func Build(resolve FieldResolver) (graphql.Schema, error) {
	doc, err := parser.Parse(parser.ParseParams{Source: source.NewSource(&source.Source{Body: []byte(SDL)})})
	if err != nil {
		return graphql.Schema{}, fmt.Errorf("parse schema: %w", err)
	}
	c := &compiler{types: map[string]graphql.Type{}, resolve: resolve}
	// Pass 1: scalars, enums, input objects (no forward refs other than input objects/scalars/enums).
	for _, n := range doc.Definitions {
		switch x := n.(type) {
		case *ast.ScalarDefinition:
			name := x.Name.Value
			c.types[name] = graphql.NewScalar(graphql.ScalarConfig{
				Name:         name,
				Serialize:    func(v interface{}) interface{} { return v },
				ParseValue:   func(v interface{}) interface{} { return v },
				ParseLiteral: func(v ast.Value) interface{} { return literalValue(v) },
			})
		case *ast.EnumDefinition:
			vals := graphql.EnumValueConfigMap{}
			for _, v := range x.Values {
				vals[v.Name.Value] = &graphql.EnumValueConfig{Value: v.Name.Value}
			}
			c.types[x.Name.Value] = graphql.NewEnum(graphql.EnumConfig{Name: x.Name.Value, Values: vals})
		case *ast.InputObjectDefinition:
			def := x
			c.types[x.Name.Value] = graphql.NewInputObject(graphql.InputObjectConfig{
				Name: def.Name.Value,
				Fields: graphql.InputObjectConfigFieldMapThunk(func() graphql.InputObjectConfigFieldMap {
					fm := graphql.InputObjectConfigFieldMap{}
					for _, f := range def.Fields {
						fm[f.Name.Value] = &graphql.InputObjectFieldConfig{Type: c.ref(f.Type, true).(graphql.Input)}
					}
					return fm
				}),
			})
		}
	}
	// Pass 2: objects, interfaces, unions (fields are thunks).
	for _, n := range doc.Definitions {
		switch x := n.(type) {
		case *ast.InterfaceDefinition:
			def := x
			c.types[def.Name.Value] = graphql.NewInterface(graphql.InterfaceConfig{
				Name:        def.Name.Value,
				Fields:      graphql.FieldsThunk(func() graphql.Fields { return c.fieldMap(def.Name.Value, def.Fields) }),
				ResolveType: c.resolveType,
			})
		case *ast.ObjectDefinition:
			def := x
			c.types[def.Name.Value] = graphql.NewObject(graphql.ObjectConfig{
				Name:   def.Name.Value,
				Fields: graphql.FieldsThunk(func() graphql.Fields { return c.fieldMap(def.Name.Value, def.Fields) }),
				Interfaces: graphql.InterfacesThunk(func() []*graphql.Interface {
					var out []*graphql.Interface
					for _, i := range def.Interfaces {
						if iface, ok := c.types[i.Name.Value].(*graphql.Interface); ok {
							out = append(out, iface)
						}
					}
					return out
				}),
				IsTypeOf: func(p graphql.IsTypeOfParams) bool { return true },
			})
		case *ast.UnionDefinition:
			def := x
			c.types[def.Name.Value] = graphql.NewUnion(graphql.UnionConfig{
				Name: def.Name.Value,
				Types: graphql.UnionTypesThunk(func() []*graphql.Object {
					var out []*graphql.Object
					for _, t := range def.Types {
						if obj, ok := c.types[t.Name.Value].(*graphql.Object); ok {
							out = append(out, obj)
						}
					}
					return out
				}),
				ResolveType: c.resolveType,
			})
		}
	}
	q, _ := c.types["Query"].(*graphql.Object)
	m, _ := c.types["Mutation"].(*graphql.Object)
	if q == nil {
		return graphql.Schema{}, fmt.Errorf("schema has no Query type")
	}
	return graphql.NewSchema(graphql.SchemaConfig{Query: q, Mutation: m})
}

type compiler struct {
	types   map[string]graphql.Type
	resolve FieldResolver
}

func (c *compiler) resolveType(p graphql.ResolveTypeParams) *graphql.Object {
	if m, ok := p.Value.(map[string]any); ok {
		if tn, ok := m["__typename"].(string); ok {
			if obj, ok := c.types[tn].(*graphql.Object); ok {
				return obj
			}
		}
	}
	if tn, ok := p.Value.(typeName); ok {
		if obj, ok := c.types[string(tn)].(*graphql.Object); ok {
			return obj
		}
	}
	return nil
}

// typeName can be embedded in structs/maps via the "__typename" key helper.
type typeName string

func (c *compiler) ref(t ast.Type, input bool) graphql.Type {
	switch x := t.(type) {
	case *ast.NonNull:
		inner := c.ref(x.Type, input)
		return graphql.NewNonNull(inner)
	case *ast.List:
		return graphql.NewList(c.ref(x.Type, input))
	case *ast.Named:
		if v, ok := c.types[x.Name.Value]; ok {
			return v
		}
		switch x.Name.Value {
		case "Int":
			return graphql.Int
		case "Float":
			return graphql.Float
		case "Boolean":
			return graphql.Boolean
		case "ID":
			return graphql.ID
		case "String":
			return graphql.String
		}
		if wt, ok := wrappedScalars[x.Name.Value]; ok {
			switch wt {
			case "int":
				return graphql.Int
			case "float":
				return graphql.Float
			}
		}
		if input {
			return graphql.String
		}
		return graphql.String
	}
	return graphql.String
}

func (c *compiler) fieldMap(parent string, fields []*ast.FieldDefinition) graphql.Fields {
	fm := graphql.Fields{}
	for _, f := range fields {
		args := graphql.FieldConfigArgument{}
		for _, a := range f.Arguments {
			args[a.Name.Value] = &graphql.ArgumentConfig{Type: c.ref(a.Type, true).(graphql.Input)}
		}
		fieldName := f.Name.Value
		outType := c.ref(f.Type, false).(graphql.Output)
		fm[fieldName] = &graphql.Field{
			Type: outType,
			Args: args,
			Resolve: func(p graphql.ResolveParams) (interface{}, error) {
				if c.resolve != nil {
					return c.resolve(parent, p)
				}
				return defaultResolve(p), nil
			},
		}
	}
	return fm
}

func defaultResolve(p graphql.ResolveParams) interface{} {
	if m, ok := p.Source.(map[string]any); ok {
		return m[p.Info.FieldName]
	}
	return nil
}

func literalValue(v ast.Value) interface{} {
	switch x := v.(type) {
	case *ast.StringValue:
		return x.Value
	case *ast.IntValue:
		return x.Value
	case *ast.BooleanValue:
		return x.Value
	case *ast.EnumValue:
		return x.Value
	case *ast.ListValue:
		var out []interface{}
		for _, e := range x.Values {
			out = append(out, literalValue(e))
		}
		return out
	case *ast.ObjectValue:
		m := map[string]interface{}{}
		for _, f := range x.Fields {
			m[f.Name.Value] = literalValue(f.Value)
		}
		return m
	}
	return nil
}

// TypeNameOf extracts the GraphQL type name for a value (for union/interface
// resolution). Values may carry "__typename" or be typeName.
func TypeNameOf(v interface{}) string {
	switch x := v.(type) {
	case map[string]any:
		if tn, ok := x["__typename"].(string); ok {
			return tn
		}
	case typeName:
		return string(x)
	}
	return ""
}

var _ = strings.TrimSpace
