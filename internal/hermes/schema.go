package garminmessenger

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
)

// UnknownFields lists the JSON object keys in raw that the Go type of v does
// not declare, as dotted paths ("messages[].sentVia"). It is used by the live
// tests to notice when Garmin adds fields the models do not decode yet.
// Maps and interface values accept any key.
func UnknownFields(raw []byte, v any) []string {
	var data any
	if err := json.Unmarshal(raw, &data); err != nil {
		return []string{"<invalid JSON: " + err.Error() + ">"}
	}
	seen := map[string]bool{}
	walkUnknown(data, reflect.TypeOf(v), "", seen)
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func walkUnknown(data any, t reflect.Type, path string, out map[string]bool) {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil {
		return
	}
	switch d := data.(type) {
	case []any:
		if t.Kind() != reflect.Slice && t.Kind() != reflect.Array {
			return
		}
		for _, item := range d {
			walkUnknown(item, t.Elem(), path+"[]", out)
		}
	case map[string]any:
		if t.Kind() != reflect.Struct {
			return // maps and interfaces take any key
		}
		fields := jsonFields(t)
		for k, val := range d {
			ft, ok := fields[k]
			if !ok {
				ft, ok = fields[strings.ToLower(k)]
			}
			p := k
			if path != "" {
				p = path + "." + k
			}
			if !ok {
				out[p] = true
				continue
			}
			walkUnknown(val, ft, p, out)
		}
	}
}

// jsonFields maps a struct's JSON names (and their lower-case forms, since
// encoding/json matches case-insensitively) to field types, including
// embedded structs.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	m := map[string]reflect.Type{}
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			et := f.Type
			if et.Kind() == reflect.Pointer {
				et = et.Elem()
			}
			if et.Kind() == reflect.Struct {
				for k, v := range jsonFields(et) {
					m[k] = v
				}
			}
			continue
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		m[name] = f.Type
		m[strings.ToLower(name)] = f.Type
	}
	return m
}
