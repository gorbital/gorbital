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
// quote recipients. Logs carry IDs, not addresses (threat 19). The message
// and every attribute are covered, at any depth: attributes bound with
// With, attributes in groups, and values such as slices, maps and structs
// that the inner handler would print with an address in them.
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
	// unrenderable replaces a value whose Error, String, MarshalText or
	// MarshalJSON method panicked: the inner handler would print the
	// panic, which can quote an address.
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
	return redactingHandler{inner: h.inner.WithGroup(name)}
}

// redactAttr redacts an attribute's value: strings, groups (and the
// LogValuers in them) up to maxGroupDepth, and values of kind Any. An
// attribute with no address in it is returned with its value unchanged.
func redactAttr(a slog.Attr) slog.Attr {
	return redactAttrAt(a, 0)
}

func redactAttrAt(a slog.Attr, depth int) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, mail.RedactAddresses(v.String()))
	case slog.KindGroup:
		if depth >= maxGroupDepth {
			return slog.String(a.Key, tooDeep)
		}
		group := v.Group()
		redacted := make([]any, len(group))
		for i, g := range group {
			redacted[i] = redactAttrAt(g, depth+1)
		}
		return slog.Group(a.Key, redacted...)
	case slog.KindAny:
		if s, ok := redactAny(v.Any()); ok {
			return slog.String(a.Key, s)
		}
	}
	return slog.Attr{Key: a.Key, Value: v}
}

// redactAny reports whether a value of kind Any must be replaced, and with
// what string. Errors and Stringers are always replaced with their redacted
// text. Any other value is rendered the ways slog's handlers render it:
// TextHandler with MarshalText, as a string for a byte slice, or with %+v;
// JSONHandler with encoding/json. A failed MarshalText or Marshal counts
// as the error text a handler would print instead. If any rendering
// contains an address, the value is replaced with the first such
// rendering, redacted; otherwise it is left as it is. A value %+v can't
// print safely (see printSafe) is always replaced: with its redacted JSON,
// or unrenderable if that fails too. A panic in the value's methods
// replaces it with unrenderable.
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
	if !printSafe(x) {
		// %+v could follow a cycle until the stack overflows, which no
		// recover catches, and so could the inner handler: don't pass x
		// on. encoding/json detects cycles and fails instead.
		b, err := marshalJSON(x)
		if err != nil {
			return unrenderable, true
		}
		return mail.RedactAddresses(string(b)), true
	}
	renderings = append(renderings, fmt.Sprintf("%+v", x))
	if b, err := marshalJSON(x); err != nil {
		// JSONHandler prints the error instead.
		renderings = append(renderings, err.Error())
	} else {
		renderings = append(renderings, string(b))
	}

	for _, r := range renderings {
		if redacted := mail.RedactAddresses(r); redacted != r {
			return redacted, true
		}
	}
	return "", false
}

// Bounds on printSafe's walk of a value.
const (
	maxWalkDepth = 64
	maxWalkNodes = 1 << 16
)

// printSafe reports whether fmt's %+v can print x in bounded time and
// stack: it walks x as fmt does, following the top-level pointer only,
// and fails on a map or slice met again inside itself, or past
// maxWalkDepth levels or maxWalkNodes values.
func printSafe(x any) bool {
	w := walker{budget: maxWalkNodes, onPath: map[uintptr]bool{}}
	return w.walk(reflect.ValueOf(x), 0)
}

type walker struct {
	budget int
	// onPath holds the maps and slice arrays between the root and the
	// value being walked.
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
	switch v.Kind() {
	case reflect.Pointer:
		// fmt prints a nested pointer as an address, without following it.
		if depth > 0 || v.IsNil() {
			return true
		}
		return w.walk(v.Elem(), depth+1)
	case reflect.Interface:
		return w.walk(v.Elem(), depth+1)
	case reflect.Struct:
		for i := range v.NumField() {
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

// enter walks the map or slice array at p with f, failing if p is already
// on the path.
func (w *walker) enter(p uintptr, f func() bool) bool {
	if w.onPath[p] {
		return false
	}
	w.onPath[p] = true
	defer delete(w.onPath, p)
	return f()
}

// scalar reports whether values of type t hold no references fmt follows.
func scalar(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Interface, reflect.Pointer, reflect.Struct, reflect.Array, reflect.Slice, reflect.Map:
		return false
	}
	return true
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
