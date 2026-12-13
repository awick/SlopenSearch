package model

import "slices"

// MultiValues wraps a multi-valued field's slice inside DocFieldEntry.Value so
// that a single-value slice (for example a knn_vector []float32 or []any) is
// never confused with multiple field values.
type MultiValues []any

// EmptyValues represents a field present in DocValues with zero values (for
// example an empty array [] or disabled field).
type emptyValues struct{}

var emptyValuesSentinel = emptyValues{}

// DocFieldEntry stores one field's indexed values in a document.
type DocFieldEntry struct {
	Field string
	Value any // scalar / GeoPoint / []float32, MultiValues, or emptyValues
}

var emptyDocFieldEntries = make([]DocFieldEntry, 0)

// DocFieldValues is a compact per-document replacement for map[string][]any.
// For typical documents (<= 16 fields) it stores entries in a single flat
// slice (~32 B/field) with linear scan; wider documents are sorted by Field
// in Finalize for binary search.
type DocFieldValues struct {
	entries []DocFieldEntry
	sorted  bool
}

const docFieldBinaryThreshold = 16

// NewDocFieldValues allocates a DocFieldValues with capacity for n fields.
func NewDocFieldValues(n int) DocFieldValues {
	if n <= 0 {
		return DocFieldValues{entries: emptyDocFieldEntries}
	}
	return DocFieldValues{entries: make([]DocFieldEntry, 0, n)}
}

// DocFieldValuesFromMap builds a DocFieldValues from a legacy map[string][]any.
func DocFieldValuesFromMap(m map[string][]any) DocFieldValues {
	if m == nil {
		return DocFieldValues{}
	}
	if len(m) == 0 {
		return DocFieldValues{entries: emptyDocFieldEntries}
	}
	d := DocFieldValues{entries: make([]DocFieldEntry, 0, len(m))}
	for k, vals := range m {
		d.Set(k, vals)
	}
	d.Finalize()
	return d
}

// IsNil reports whether this DocFieldValues is unset (equivalent to a nil map).
func (d DocFieldValues) IsNil() bool {
	return d.entries == nil
}

// Len returns the number of fields stored.
func (d DocFieldValues) Len() int {
	return len(d.entries)
}

func (d DocFieldValues) find(field string) int {
	entries := d.entries
	if d.sorted {
		lo, hi := 0, len(entries)
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if entries[mid].Field < field {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo < len(entries) && entries[lo].Field == field {
			return lo
		}
		return -1
	}
	for i := range entries {
		if entries[i].Field == field {
			return i
		}
	}
	return -1
}

// Has reports whether field is present.
func (d DocFieldValues) Has(field string) bool {
	return d.find(field) >= 0
}

// GetInto returns the values for field without allocating in the single-value
// case by storing the single element in buf.
func (d DocFieldValues) GetInto(field string, buf *[1]any) ([]any, bool) {
	i := d.find(field)
	if i < 0 {
		return nil, false
	}
	v := d.entries[i].Value
	switch t := v.(type) {
	case MultiValues:
		return []any(t), true
	case emptyValues:
		return nil, true
	default:
		buf[0] = v
		return buf[:1], true
	}
}

// Get returns the values for field. Prefer GetInto, First, or Single on hot paths.
func (d DocFieldValues) Get(field string) ([]any, bool) {
	i := d.find(field)
	if i < 0 {
		return nil, false
	}
	v := d.entries[i].Value
	switch t := v.(type) {
	case MultiValues:
		return []any(t), true
	case emptyValues:
		return []any{}, true
	default:
		return []any{v}, true
	}
}

// First returns the first value for field without allocating.
func (d DocFieldValues) First(field string) (any, bool) {
	i := d.find(field)
	if i < 0 {
		return nil, false
	}
	v := d.entries[i].Value
	switch t := v.(type) {
	case MultiValues:
		if len(t) == 0 {
			return nil, false
		}
		return t[0], true
	case emptyValues:
		return nil, false
	default:
		return v, true
	}
}

// Single returns (val, present, isSingle). When a field is missing or has zero
// values, present is false and isSingle is true. When it has >1 values,
// present is true and isSingle is false.
func (d DocFieldValues) Single(field string) (any, bool, bool) {
	i := d.find(field)
	if i < 0 {
		return nil, false, true
	}
	v := d.entries[i].Value
	switch t := v.(type) {
	case MultiValues:
		if len(t) == 0 {
			return nil, false, true
		}
		if len(t) == 1 {
			return t[0], true, true
		}
		return nil, true, false
	case emptyValues:
		return nil, false, true
	default:
		return v, true, true
	}
}

// ForEach calls fn for every field in the document without allocating.
func (d DocFieldValues) ForEach(fn func(field string, vals []any)) {
	var buf [1]any
	for i := range d.entries {
		e := &d.entries[i]
		switch t := e.Value.(type) {
		case MultiValues:
			fn(e.Field, []any(t))
		case emptyValues:
			fn(e.Field, nil)
		default:
			buf[0] = e.Value
			fn(e.Field, buf[:1])
		}
	}
}

// ToMap materializes a map[string][]any copy (used only for rare wildcard paths).
func (d DocFieldValues) ToMap() map[string][]any {
	if d.entries == nil {
		return nil
	}
	out := make(map[string][]any, len(d.entries))
	for i := range d.entries {
		e := &d.entries[i]
		switch t := e.Value.(type) {
		case MultiValues:
			out[e.Field] = []any(t)
		case emptyValues:
			out[e.Field] = []any{}
		default:
			out[e.Field] = []any{e.Value}
		}
	}
	return out
}

// Set replaces or inserts field with vals.
func (d *DocFieldValues) Set(field string, vals []any) {
	var stored any
	switch len(vals) {
	case 0:
		stored = emptyValuesSentinel
	case 1:
		stored = vals[0]
	default:
		mv := make(MultiValues, len(vals))
		copy(mv, vals)
		stored = mv
	}
	if i := d.find(field); i >= 0 {
		d.entries[i].Value = stored
		return
	}
	d.entries = append(d.entries, DocFieldEntry{Field: field, Value: stored})
	d.sorted = false
}

// SetEmpty marks field as present with zero values if not already present.
func (d *DocFieldValues) SetEmpty(field string) {
	if d.find(field) >= 0 {
		return
	}
	d.entries = append(d.entries, DocFieldEntry{Field: field, Value: emptyValuesSentinel})
	d.sorted = false
}

// AppendOne appends a single value to field.
func (d *DocFieldValues) AppendOne(field string, val any) {
	if i := d.find(field); i >= 0 {
		cur := d.entries[i].Value
		switch t := cur.(type) {
		case MultiValues:
			d.entries[i].Value = append(t, val)
		case emptyValues:
			d.entries[i].Value = val
		default:
			d.entries[i].Value = MultiValues{cur, val}
		}
		return
	}
	d.entries = append(d.entries, DocFieldEntry{Field: field, Value: val})
	d.sorted = false
}

// Append appends zero or more values to field.
func (d *DocFieldValues) Append(field string, vals ...any) {
	if len(vals) == 0 {
		return
	}
	if len(vals) == 1 {
		d.AppendOne(field, vals[0])
		return
	}
	if i := d.find(field); i >= 0 {
		cur := d.entries[i].Value
		switch t := cur.(type) {
		case MultiValues:
			d.entries[i].Value = append(t, vals...)
		case emptyValues:
			mv := make(MultiValues, len(vals))
			copy(mv, vals)
			d.entries[i].Value = mv
		default:
			mv := make(MultiValues, 1+len(vals))
			mv[0] = cur
			copy(mv[1:], vals)
			d.entries[i].Value = mv
		}
		return
	}
	mv := make(MultiValues, len(vals))
	copy(mv, vals)
	d.entries = append(d.entries, DocFieldEntry{Field: field, Value: mv})
	d.sorted = false
}

// Finalize prepares the DocFieldValues for read-only search access.
func (d *DocFieldValues) Finalize() {
	if d.entries == nil {
		d.entries = emptyDocFieldEntries
		return
	}
	if len(d.entries) > docFieldBinaryThreshold && !d.sorted {
		slices.SortFunc(d.entries, func(a, b DocFieldEntry) int {
			if a.Field < b.Field {
				return -1
			}
			if a.Field > b.Field {
				return 1
			}
			return 0
		})
		d.sorted = true
	}
}
