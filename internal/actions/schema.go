package actions

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"
)

// FlagSpec describes a CLI flag derived from an action parameter struct field.
type FlagSpec struct {
	FieldIndex  int
	JSONName    string
	FlagName    string
	Kind        reflect.Kind
	Description string
	Required    bool
	Default     string
}

// BuildInputSchema generates a JSON Schema object from an action input struct type.
func BuildInputSchema(t reflect.Type) map[string]any {
	if t == nil {
		return map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		}
	}
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}

	props := make(map[string]any)
	var required []string

	for _, spec := range BuildFlagSpecs(t) {
		prop := map[string]any{
			"description": spec.Description,
		}
		switch spec.Kind {
		case reflect.String:
			prop["type"] = "string"
		case reflect.Int, reflect.Int64:
			prop["type"] = "integer"
		case reflect.Bool:
			prop["type"] = "boolean"
		}
		if spec.Default != "" {
			switch spec.Kind {
			case reflect.Int, reflect.Int64:
				if v, err := strconv.Atoi(spec.Default); err == nil {
					prop["default"] = v
				}
			case reflect.Bool:
				if v, err := strconv.ParseBool(spec.Default); err == nil {
					prop["default"] = v
				}
			default:
				prop["default"] = spec.Default
			}
		}
		props[spec.JSONName] = prop
		if spec.Required {
			required = append(required, spec.JSONName)
		}
	}

	schema := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

// BuildFlagSpecs extracts CLI flag specifications from struct tags.
func BuildFlagSpecs(t reflect.Type) []FlagSpec {
	if t == nil {
		return nil
	}
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	var specs []FlagSpec
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		jsonTag := strings.Split(f.Tag.Get("json"), ",")[0]
		if jsonTag == "" || jsonTag == "-" {
			continue
		}
		flagName := f.Tag.Get("flag")
		if flagName == "" {
			flagName = strings.ReplaceAll(jsonTag, "_", "-")
		}
		specs = append(specs, FlagSpec{
			FieldIndex:  i,
			JSONName:    jsonTag,
			FlagName:    flagName,
			Kind:        f.Type.Kind(),
			Description: f.Tag.Get("desc"),
			Required:    f.Tag.Get("required") == "true",
			Default:     f.Tag.Get("default"),
		})
	}
	return specs
}

// BindFlags parses CLI arguments into a new instance of struct type t.
func BindFlags(t reflect.Type, args []string) (any, error) {
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	valPtr := reflect.New(t)
	val := valPtr.Elem()
	specs := BuildFlagSpecs(t)

	fs := flag.NewFlagSet("action", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	for _, spec := range specs {
		fieldPtr := val.Field(spec.FieldIndex).Addr().Interface()
		switch spec.Kind {
		case reflect.String:
			fs.StringVar(fieldPtr.(*string), spec.FlagName, spec.Default, spec.Description)
		case reflect.Int:
			def, _ := strconv.Atoi(spec.Default)
			fs.IntVar(fieldPtr.(*int), spec.FlagName, def, spec.Description)
		case reflect.Int64:
			def, _ := strconv.ParseInt(spec.Default, 10, 64)
			fs.Int64Var(fieldPtr.(*int64), spec.FlagName, def, spec.Description)
		case reflect.Bool:
			def, _ := strconv.ParseBool(spec.Default)
			fs.BoolVar(fieldPtr.(*bool), spec.FlagName, def, spec.Description)
		default:
			return nil, fmt.Errorf("unsupported flag field kind %s", spec.Kind)
		}
	}

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	if err := validateRequired(val, specs); err != nil {
		return nil, err
	}
	return valPtr.Interface(), nil
}

// DecodeJSON decodes raw JSON arguments into a new instance of struct type t,
// applying field defaults and checking required tags.
func DecodeJSON(t reflect.Type, raw json.RawMessage) (any, error) {
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	valPtr := reflect.New(t)
	val := valPtr.Elem()
	specs := BuildFlagSpecs(t)

	// Apply defaults first.
	for _, spec := range specs {
		if spec.Default == "" {
			continue
		}
		fv := val.Field(spec.FieldIndex)
		switch spec.Kind {
		case reflect.String:
			fv.SetString(spec.Default)
		case reflect.Int, reflect.Int64:
			if v, err := strconv.ParseInt(spec.Default, 10, 64); err == nil {
				fv.SetInt(v)
			}
		case reflect.Bool:
			if v, err := strconv.ParseBool(spec.Default); err == nil {
				fv.SetBool(v)
			}
		}
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(valPtr.Interface()); err != nil {
			return nil, fmt.Errorf("invalid arguments: %w", err)
		}
	}

	if err := validateRequired(val, specs); err != nil {
		return nil, err
	}
	return valPtr.Interface(), nil
}

func validateRequired(val reflect.Value, specs []FlagSpec) error {
	for _, spec := range specs {
		if !spec.Required {
			continue
		}
		fv := val.Field(spec.FieldIndex)
		switch spec.Kind {
		case reflect.String:
			if strings.TrimSpace(fv.String()) == "" {
				return fmt.Errorf("missing required parameter %q (--%s)", spec.JSONName, spec.FlagName)
			}
		case reflect.Int, reflect.Int64:
			if fv.Int() == 0 {
				return fmt.Errorf("missing required parameter %q (--%s)", spec.JSONName, spec.FlagName)
			}
		case reflect.Bool:
			// Booleans are always defined; nothing extra needed.
		default:
			return errors.New("unsupported required field type")
		}
	}
	return nil
}
