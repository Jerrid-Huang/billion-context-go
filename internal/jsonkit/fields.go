package jsonkit

// Struct field discovery for the JSON codec: one pass per type, cached.
// The rules follow encoding/json so a migrated struct keeps the same wire
// shape: tags name fields, omitempty drops empty values, anonymous structs
// are inlined, and conflicting names resolve by depth and tagging.

import (
	"reflect"
	"sort"
	"strings"
	"sync"
)

type field struct {
	name      string
	index     []int
	typ       reflect.Type
	omitEmpty bool
	tagged    bool
}

type structFields struct {
	list   []field
	exact  map[string]*field
	folded map[string]*field
}

var fieldCache sync.Map // reflect.Type -> *structFields

func cachedFields(t reflect.Type) *structFields {
	if v, ok := fieldCache.Load(t); ok {
		return v.(*structFields)
	}
	f := buildFields(t)
	fieldCache.Store(t, f)
	return f
}

func buildFields(t reflect.Type) *structFields {
	var fields []field

	var walk func(t reflect.Type, index []int)
	walk = func(t reflect.Type, index []int) {
		for i := 0; i < t.NumField(); i++ {
			sf := t.Field(i)
			if sf.Anonymous {
				ft := sf.Type
				if ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if !sf.IsExported() && ft.Kind() != reflect.Struct {
					continue
				}
			} else if !sf.IsExported() {
				continue
			}
			tag := sf.Tag.Get("json")
			if tag == "-" {
				continue
			}
			name, opts := parseTag(tag)
			index := append(index[:len(index):len(index)], i)
			ft := sf.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if name == "" && sf.Anonymous && ft.Kind() == reflect.Struct {
				walk(ft, index)
				continue
			}
			if name == "" {
				name = sf.Name
			} else if !validTag(name) {
				name = sf.Name
			}
			fields = append(fields, field{
				name:      name,
				index:     append([]int(nil), index...),
				typ:       sf.Type,
				omitEmpty: opts["omitempty"],
				tagged:    tag != "",
			})
		}
	}
	walk(t, nil)

	sort.Slice(fields, func(i, j int) bool {
		x, y := fields[i], fields[j]
		if x.name != y.name {
			return x.name < y.name
		}
		if len(x.index) != len(y.index) {
			return len(x.index) < len(y.index)
		}
		if x.tagged != y.tagged {
			return x.tagged
		}
		return indexLess(x.index, y.index)
	})

	out := fields[:0]
	for i := 0; i < len(fields); {
		j := i + 1
		for j < len(fields) && fields[j].name == fields[i].name {
			j++
		}
		if j-i == 1 {
			out = append(out, fields[i])
		} else {
			// Same name: a shallower field wins. At equal depth a single
			// tagged field wins, otherwise the name is ambiguous and all
			// candidates are dropped (same rule as encoding/json).
			if len(fields[i].index) < len(fields[i+1].index) {
				out = append(out, fields[i])
			} else {
				tagged := -1
				for k := i; k < j; k++ {
					if fields[k].tagged {
						if tagged >= 0 {
							tagged = -2
							break
						}
						tagged = k
					}
				}
				if tagged >= 0 {
					out = append(out, fields[tagged])
				}
			}
		}
		i = j
	}

	// Conflict resolution sorts by name; emission follows field order.
	sort.Slice(out, func(i, j int) bool { return indexLess(out[i].index, out[j].index) })

	sf := &structFields{list: out, exact: make(map[string]*field, len(out)), folded: make(map[string]*field, len(out))}
	for i := range out {
		f := &out[i]
		if _, ok := sf.exact[f.name]; !ok {
			sf.exact[f.name] = f
		}
		key := strings.ToLower(f.name)
		if _, ok := sf.folded[key]; !ok {
			sf.folded[key] = f
		}
	}
	return sf
}

func indexLess(a, b []int) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

func parseTag(tag string) (string, map[string]bool) {
	opts := map[string]bool{}
	name, rest, _ := strings.Cut(tag, ",")
	for rest != "" {
		var opt string
		opt, rest, _ = strings.Cut(rest, ",")
		if opt != "" {
			opts[opt] = true
		}
	}
	return name, opts
}

func validTag(name string) bool {
	for _, c := range name {
		switch {
		case c == ' ' || c == '"' || c == '\\' || c == ',':
			return false
		case c < '!' || c > '~':
			return false
		}
	}
	return name != ""
}

// fieldByKey finds the struct field for an object key: exact match first,
// then a case-insensitive match, like encoding/json.
func (s *structFields) fieldByKey(key string) *field {
	if f, ok := s.exact[key]; ok {
		return f
	}
	lower := strings.ToLower(key)
	if f, ok := s.folded[lower]; ok {
		return f
	}
	return nil
}

// fieldByIndex walks a cached index path.
func fieldByIndex(v reflect.Value, index []int) (reflect.Value, bool) {
	for _, i := range index {
		for v.Kind() == reflect.Pointer {
			if v.IsNil() {
				if !v.CanSet() {
					return reflect.Value{}, false
				}
				v.Set(reflect.New(v.Type().Elem()))
			}
			v = v.Elem()
		}
		v = v.Field(i)
	}
	return v, true
}
