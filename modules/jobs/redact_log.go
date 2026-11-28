package jobs

import (
	"bytes"
	"context"
	"encoding"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"

	"gorbital.dev/mail"
)

// redactingHandler removes email addresses from River's log records: River
// logs the error text of failed attempts itself, and providers' replies can
// quote recipients. Logs carry IDs, not addresses (threat 19). The message,
// attribute keys, group names and attribute values are covered, at any
// depth: attributes bound with With, attributes in groups, and values such
// as slices, maps and structs that the inner handler would print with an
// address in them.
//
// Residual risk: a value of kind Any is rendered here to check it, and the
// original is then passed to the inner handler, which renders it again. A
// value whose rendering changes between the two (a String or MarshalJSON
// method that returns something different each time, or a value another
// goroutine mutates while it is logged) could show an address the check
// didn't see. River logs no such values.
type redactingHandler struct {
	inner slog.Handler
}

// maxGroupDepth bounds how deep redactAttr follows nested groups. A group
// below it is logged as tooDeep, never passed through unredacted, so a
// value that nests without end (a group that contains itself) can't
// exhaust the stack.
const maxGroupDepth = 16

const (
	// tooDeep replaces a group nested deeper than maxGroupDepth.
	tooDeep = "!REDACTED: group nested too deep"
	// unrenderable replaces a value that could not be checked: one whose
	// Error, String, MarshalText or MarshalJSON method panicked (the inner
	// handler would print the panic, which can quote an address), or one
	// neither %+v nor encoding/json can render within the walk's bounds.
	unrenderable = "!REDACTED: value could not be rendered"
)

func (h redactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h redactingHandler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, mail.RedactAddresses(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(redactAttr(a))
		return true
	})
	return h.inner.Handle(ctx, out)
}

func (h redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	redacted := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		redacted[i] = redactAttr(a)
	}
	return redactingHandler{inner: h.inner.WithAttrs(redacted)}
}

func (h redactingHandler) WithGroup(name string) slog.Handler {
	return redactingHandler{inner: h.inner.WithGroup(mail.RedactAddresses(name))}
}

// redactAttr redacts an attribute's key and value. Strings are redacted;
// groups are followed, with the LogValuers in them resolved, up to
// maxGroupDepth; values of kind Any are handled by redactAny, which may
// replace them with a string. Other kinds (numbers, times, durations) are
// returned unchanged.
func redactAttr(a slog.Attr) slog.Attr {
	return redactAttrAt(a, 0)
}

func redactAttrAt(a slog.Attr, depth int) slog.Attr {
	key := mail.RedactAddresses(a.Key)
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(key, mail.RedactAddresses(v.String()))
	case slog.KindGroup:
		if depth >= maxGroupDepth {
			return slog.String(key, tooDeep)
		}
		group := v.Group()
		redacted := make([]any, len(group))
		for i, g := range group {
			redacted[i] = redactAttrAt(g, depth+1)
		}
		return slog.Group(key, redacted...)
	case slog.KindAny:
		if s, ok := redactAny(v.Any()); ok {
			return slog.String(key, s)
		}
	}
	return slog.Attr{Key: key, Value: v}
}

// redactAny reports whether a value of kind Any must be replaced, and with
// what string.
//
// Errors and Stringers are always replaced with their redacted text. Any
// other value is rendered the ways slog's handlers render it: TextHandler
// with MarshalText, as a string for a byte slice, or with %+v; JSONHandler
// with encoding/json. A failed MarshalText or Marshal counts as the error
// text a handler would print instead.
//
// %+v and encoding/json are only used if a bounded walk of the value (see
// checkable) says they finish: %+v follows a map or slice that contains
// itself until the stack overflows, which no recover catches, and both
// render a value that shares a map, slice or pointer many times over in
// time exponential in its depth. A rendering left out can't be checked,
// and the inner handler may make it, so the value is then always replaced:
// with the first rendering that could be made, redacted, or with
// unrenderable if none could.
//
// Otherwise, if any rendering contains an address the value is replaced
// with the first such rendering, redacted, and if none does it is left as
// it is. A panic in the value's methods replaces it with unrenderable.
func redactAny(x any) (s string, replace bool) {
	defer func() {
		if recover() != nil {
			s, replace = unrenderable, true
		}
	}()
	switch x := x.(type) {
	case error:
		return mail.RedactAddresses(x.Error()), true
	case fmt.Stringer:
		return mail.RedactAddresses(x.String()), true
	}

	var renderings []string
	complete := true
	if tm, ok := x.(encoding.TextMarshaler); ok {
		b, err := tm.MarshalText()
		if err != nil {
			// TextHandler prints the error instead.
			renderings = append(renderings, "!ERROR:"+err.Error())
		} else {
			renderings = append(renderings, string(b))
		}
	}
	if b, ok := byteSlice(x); ok {
		renderings = append(renderings, string(b))
	}
	if checkable(x, walkFmt) {
		renderings = append(renderings, fmt.Sprintf("%+v", x))
	} else {
		complete = false
	}
	if checkable(x, walkJSON) {
		if b, err := marshalJSON(x); err != nil {
			// JSONHandler prints the error instead.
			renderings = append(renderings, err.Error())
		} else {
			renderings = append(renderings, string(b))
		}
	} else {
		complete = false
	}

	for _, r := range renderings {
		if redacted := mail.RedactAddresses(r); redacted != r {
			return redacted, true
		}
	}
	if !complete {
		if len(renderings) == 0 {
			return unrenderable, true
		}
		return mail.RedactAddresses(renderings[0]), true
	}
	return "", false
}

// marshalJSON encodes x as slog's JSONHandler does: without escaping <, >
// and &, so an address in angle brackets is matched and redacted whole.
func marshalJSON(x any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(x); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// Bounds on checkable's walk of a value. A value past them is not rendered
// the way the walk was checking.
const (
	maxWalkDepth = 64
	maxWalkNodes = 1 << 16
)

// walkMode is the renderer a walk follows.
type walkMode int

const (
	// walkFmt follows fmt's %+v: the top-level pointer only (fmt prints a
	// nested pointer as an address), and every struct field.
	walkFmt walkMode = iota
	// walkJSON follows encoding/json: every pointer, exported and embedded
	// struct fields, and not into values with a MarshalJSON or MarshalText
	// method.
	walkJSON
)

// checkable reports whether the renderer mode names can render x in
// bounded time and stack: it walks x as that renderer does, and fails on a
// map, slice array or pointer met again inside itself, past maxWalkDepth
// levels or past maxWalkNodes values, counting a value each time it is
// reached, as the renderer does.
func checkable(x any, mode walkMode) bool {
	w := walker{mode: mode, budget: maxWalkNodes, onPath: map[uintptr]bool{}}
	return w.walk(reflect.ValueOf(x), 0)
}

var (
	jsonMarshalerType = reflect.TypeFor[json.Marshaler]()
	textMarshalerType = reflect.TypeFor[encoding.TextMarshaler]()
)

type walker struct {
	mode   walkMode
	budget int
	// onPath holds the maps, slice arrays and pointers between the root
	// and the value being walked.
	onPath map[uintptr]bool
}

func (w *walker) walk(v reflect.Value, depth int) bool {
	if !v.IsValid() {
		return true
	}
	w.budget--
	if w.budget < 0 || depth > maxWalkDepth {
		return false
	}
	if w.mode == walkJSON && (v.Type().Implements(jsonMarshalerType) || v.Type().Implements(textMarshalerType)) {
		// encoding/json calls the method rather than walking the value.
		return true
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return true
		}
		if w.mode == walkFmt {
			if depth > 0 {
				return true
			}
			return w.walk(v.Elem(), depth+1)
		}
		return w.enter(v.Pointer(), func() bool { return w.walk(v.Elem(), depth+1) })
	case reflect.Interface:
		return w.walk(v.Elem(), depth+1)
	case reflect.Struct:
		t := v.Type()
		for i := range v.NumField() {
			if w.mode == walkJSON && !t.Field(i).IsExported() && !t.Field(i).Anonymous {
				continue
			}
			if !w.walk(v.Field(i), depth+1) {
				return false
			}
		}
		return true
	case reflect.Array:
		return w.walkElems(v, depth)
	case reflect.Slice:
		if v.Len() == 0 {
			return true
		}
		return w.enter(v.Pointer(), func() bool { return w.walkElems(v, depth) })
	case reflect.Map:
		if v.Len() == 0 {
			return true
		}
		return w.enter(v.Pointer(), func() bool {
			if scalar(v.Type().Key()) && scalar(v.Type().Elem()) {
				return true
			}
			it := v.MapRange()
			for it.Next() {
				if !w.walk(it.Key(), depth+1) || !w.walk(it.Value(), depth+1) {
					return false
				}
			}
			return true
		})
	}
	return true
}

// walkElems walks an array's or slice's elements, skipping elements that
// can't refer to anything.
func (w *walker) walkElems(v reflect.Value, depth int) bool {
	if scalar(v.Type().Elem()) {
		return true
	}
	for i := range v.Len() {
		if !w.walk(v.Index(i), depth+1) {
			return false
		}
	}
	return true
}

// enter walks the map, slice array or pointer at p with f, failing if p is
// already on the path.
func (w *walker) enter(p uintptr, f func() bool) bool {
	if w.onPath[p] {
		return false
	}
	w.onPath[p] = true
	defer delete(w.onPath, p)
	return f()
}

// scalar reports whether values of type t hold no references a renderer
// follows.
func scalar(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Interface, reflect.Pointer, reflect.Struct, reflect.Array, reflect.Slice, reflect.Map:
		return false
	}
	return true
}

// byteSlice returns x's bytes if its type is a slice of bytes, named or
// not, as slog's TextHandler prints those as a string.
func byteSlice(x any) ([]byte, bool) {
	if b, ok := x.([]byte); ok {
		return b, true
	}
	t := reflect.TypeOf(x)
	if t != nil && t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
		return reflect.ValueOf(x).Bytes(), true
	}
	return nil, false
}
