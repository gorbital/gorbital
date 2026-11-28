package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorbital.dev/mail"
)

// addressValuer is a LogValuer resolving to an address, as a type that
// logs itself might.
type addressValuer struct{}

func (addressValuer) LogValue() slog.Value { return slog.StringValue("ada@example.com") }

// TestRedactingHandlerCoversDerivedLoggersAndGroups attacks the redacting
// handler on River's logger (ADR-0033, OPS-5; WithLogger: "Email addresses
// in their messages and attributes are redacted") with addresses that
// don't arrive as top-level attributes of the record: attributes bound with
// logger.With, attributes inside slog.Group (nested too), attributes after
// logger.WithGroup, and errors and LogValuers inside groups. Each must be
// written as [email], never as the address.
func TestRedactingHandlerCoversDerivedLoggersAndGroups(t *testing.T) {
	const address = "ada@example.com"
	rejected := errors.New("550 5.1.1 <" + address + ">: Recipient address rejected")
	tests := []struct {
		name string
		log  func(l *slog.Logger)
	}{
		{"top-level attribute", func(l *slog.Logger) { l.Info("send", "to", address) }},
		{"message", func(l *slog.Logger) { l.Info("send to " + address) }},
		{"logger.With", func(l *slog.Logger) { l.With("to", address).Info("send") }},
		{"logger.With error", func(l *slog.Logger) { l.With("err", rejected).Info("send") }},
		{"slog.Group", func(l *slog.Logger) { l.Info("send", slog.Group("job", "to", address)) }},
		{"nested slog.Group", func(l *slog.Logger) {
			l.Info("send", slog.Group("job", slog.Group("args", "to", address)))
		}},
		{"error in slog.Group", func(l *slog.Logger) { l.Info("send", slog.Group("attempt", "err", rejected)) }},
		{"LogValuer in slog.Group", func(l *slog.Logger) { l.Info("send", slog.Group("job", "to", addressValuer{})) }},
		{"logger.With slog.Group", func(l *slog.Logger) { l.With(slog.Group("job", "to", address)).Info("send") }},
		{"logger.WithGroup", func(l *slog.Logger) { l.WithGroup("river").Info("send", "to", address) }},
		{"logger.WithGroup then With", func(l *slog.Logger) { l.WithGroup("river").With("to", address).Info("send") }},
	}
	for _, tt := range tests {
		for _, inner := range innerHandlers {
			t.Run(tt.name+"/"+inner.name, func(t *testing.T) {
				var out bytes.Buffer
				tt.log(slog.New(redactingHandler{inner: inner.new(&out)}))
				if strings.Contains(out.String(), address) || !strings.Contains(out.String(), mail.RedactedAddress) {
					t.Errorf("logged %s, want the address replaced with %s", out.String(), mail.RedactedAddress)
				}
			})
		}
	}
}

// innerHandlers are the handlers an app is likely to give WithLogger; they
// render values of kind Any differently (%+v and MarshalText, encoding/json).
var innerHandlers = []struct {
	name string
	new  func(w io.Writer) slog.Handler
}{
	{"text", func(w io.Writer) slog.Handler { return slog.NewTextHandler(w, nil) }},
	{"json", func(w io.Writer) slog.Handler { return slog.NewJSONHandler(w, nil) }},
}

// The types below hide an address from one rendering of a value or
// another, so each of redactAny's renderings, and each error a handler
// prints in a rendering's place, has a case only it catches.

// idMarshaler is a json.Marshaler with no String method. json.RawMessage
// isn't used here: from Go 1.27 it is jsontext.Value, a Stringer, which the
// handler always logs as its redacted text.
type idMarshaler struct{}

func (idMarshaler) MarshalJSON() ([]byte, error) { return []byte(`{"id":42}`), nil }

// jsonError fails MarshalJSON with an address in the error, which
// JSONHandler prints in the value's place.
type jsonError struct{}

func (jsonError) MarshalJSON() ([]byte, error) {
	return nil, errors.New("no JSON for ada" + "@" + "example.com")
}

// textErrorJSONWorks fails MarshalText with an address in the error, which
// TextHandler prints; encoding/json uses MarshalJSON instead.
type textErrorJSONWorks struct{}

func (textErrorJSONWorks) MarshalText() ([]byte, error) {
	return nil, errors.New("no text for ada" + "@" + "example.com")
}
func (textErrorJSONWorks) MarshalJSON() ([]byte, error) { return []byte(`"user 42"`), nil }

// holder lets a map contain itself through a struct field.
type holder struct{ M map[string]any }

// loopMarshaler holds a map %+v can't print, and marshals to an address.
type loopMarshaler struct{ M map[string]any }

func (loopMarshaler) MarshalJSON() ([]byte, error) {
	return []byte(`{"to":"ada` + "@" + `example.com"}`), nil
}

// privateHolder lets a map contain itself through a field encoding/json
// skips.
type privateHolder struct{ m map[string]any }

// jsonOnly shows an address only to encoding/json: %+v prints {}.
type jsonOnly struct{}

func (jsonOnly) MarshalJSON() ([]byte, error) {
	return []byte(`{"to":"ada` + "@" + `example.com"}`), nil
}

// textOnly shows an address only through MarshalText, which both handlers
// use.
type textOnly struct{}

func (textOnly) MarshalText() ([]byte, error) { return []byte("ada" + "@" + "example.com"), nil }

// textError fails MarshalText with an address in the error, which
// TextHandler prints in the value's place.
type textError struct{}

func (textError) MarshalText() ([]byte, error) {
	return nil, errors.New("no text for ada" + "@" + "example.com")
}

// textNotJSON shows an address only to TextHandler, which prefers
// MarshalText; encoding/json prefers MarshalJSON.
type textNotJSON struct{}

func (textNotJSON) MarshalText() ([]byte, error) { return []byte("ada" + "@" + "example.com"), nil }
func (textNotJSON) MarshalJSON() ([]byte, error) { return []byte(`"user 42"`), nil }

// fmtOnly shows an address only to %+v: encoding/json skips both fields.
type fmtOnly struct {
	Visible string `json:"-"`
	hidden  string
}

// payload is a named byte slice: TextHandler prints it as a string, %+v as
// numbers and encoding/json as base64.
type payload []byte

// recipient is a struct field holding an address, as job arguments might.
type recipient struct {
	To string
}

// panicsWithAddress panics in MarshalJSON with an address in the panic,
// which the inner handler would print.
type panicsWithAddress struct{}

func (panicsWithAddress) MarshalJSON() ([]byte, error) {
	panic("can't marshal ada" + "@" + "example.com")
}

// nilStringer panics when String is called on a nil pointer.
type nilStringer struct{ s string }

func (n *nilStringer) String() string { return n.s }

// TestRedactingHandlerCoversNestedValues attacks the handler with addresses
// inside values of kind Any: slices, maps (as a value and as a key),
// structs, pointers, byte slices, json.Marshalers and TextMarshalers, at
// the top level, in groups, after logger.With and logger.WithGroup; with
// values that contain themselves or are too big to walk; and with
// addresses in attribute keys and group names. Each case is logged
// through TextHandler and JSONHandler, which render such values
// differently; neither may write the address, and each must write want.
func TestRedactingHandlerCoversNestedValues(t *testing.T) {
	const address = "ada@example.com"
	tests := []struct {
		name string
		log  func(l *slog.Logger)
		want string
	}{
		{"[]string", func(l *slog.Logger) { l.Info("send", "to", []string{"bob@example.org", address}) }, mail.RedactedAddress},
		{"map value", func(l *slog.Logger) { l.Info("send", "args", map[string]string{"to": address}) }, mail.RedactedAddress},
		{"map key", func(l *slog.Logger) { l.Info("send", "sent", map[string]int{address: 1}) }, mail.RedactedAddress},
		{"struct field", func(l *slog.Logger) { l.Info("send", "args", recipient{To: address}) }, mail.RedactedAddress},
		{"pointer to struct", func(l *slog.Logger) { l.Info("send", "args", &recipient{To: address}) }, mail.RedactedAddress},
		{"[]*struct", func(l *slog.Logger) { l.Info("send", "args", []*recipient{{To: address}}) }, mail.RedactedAddress},
		{"[]*struct, address in angle brackets", func(l *slog.Logger) {
			l.Info("send", "args", []*recipient{{To: "<" + address + ">"}})
		}, `<` + mail.RedactedAddress + `>`},
		{"map of any", func(l *slog.Logger) {
			l.Info("send", "args", map[string]any{"batch": []any{map[string]any{"to": address}}})
		}, mail.RedactedAddress},
		{"[]byte", func(l *slog.Logger) { l.Info("send", "body", []byte("to: "+address)) }, mail.RedactedAddress},
		{"named byte slice", func(l *slog.Logger) { l.Info("send", "body", payload("to: "+address)) }, mail.RedactedAddress},
		{"json.RawMessage", func(l *slog.Logger) {
			l.Info("send", "args", json.RawMessage(`{"to":"`+address+`"}`))
		}, mail.RedactedAddress},
		{"json.Marshaler", func(l *slog.Logger) { l.Info("send", "args", jsonOnly{}) }, mail.RedactedAddress},
		{"encoding.TextMarshaler", func(l *slog.Logger) { l.Info("send", "to", textOnly{}) }, mail.RedactedAddress},
		{"MarshalText but not MarshalJSON", func(l *slog.Logger) { l.Info("send", "to", textNotJSON{}) }, mail.RedactedAddress},
		{"MarshalText error", func(l *slog.Logger) { l.Info("send", "to", textError{}) }, mail.RedactedAddress},
		{"field only %+v shows", func(l *slog.Logger) {
			l.Info("send", "args", fmtOnly{Visible: address, hidden: address})
		}, mail.RedactedAddress},
		{"in slog.Group", func(l *slog.Logger) {
			l.Info("send", slog.Group("job", slog.Any("args", recipient{To: address})))
		}, mail.RedactedAddress},
		{"in nested slog.Group", func(l *slog.Logger) {
			l.Info("send", slog.Group("job", slog.Group("args", slog.Any("to", []string{address}))))
		}, mail.RedactedAddress},
		{"logger.With", func(l *slog.Logger) { l.With("args", map[string]string{"to": address}).Info("send") }, mail.RedactedAddress},
		{"logger.With slog.Group", func(l *slog.Logger) {
			l.With(slog.Group("job", slog.Any("args", &recipient{To: address}))).Info("send")
		}, mail.RedactedAddress},
		{"logger.WithGroup", func(l *slog.Logger) { l.WithGroup("river").Info("send", "to", []string{address}) }, mail.RedactedAddress},
		{"logger.WithGroup then With", func(l *slog.Logger) {
			l.WithGroup("river").With("args", jsonOnly{}).Info("send")
		}, mail.RedactedAddress},
		{"panicking MarshalJSON", func(l *slog.Logger) { l.Info("send", "args", panicsWithAddress{}) }, unrenderable},
		{"Stringer on a nil pointer", func(l *slog.Logger) { l.Info("send", "to", (*nilStringer)(nil)) }, unrenderable},
		{"map containing itself", func(l *slog.Logger) {
			m := map[string]any{"to": address}
			m["self"] = m
			l.Info("send", "args", m)
		}, unrenderable},
		{"slice containing itself", func(l *slog.Logger) {
			s := []any{address, nil}
			s[1] = s
			l.Info("send", "args", s)
		}, unrenderable},
		{"map containing itself, in a group after logger.With", func(l *slog.Logger) {
			m := map[string]any{"to": address}
			m["batch"] = []any{m}
			l.With(slog.Group("job", "args", m)).Info("send")
		}, unrenderable},
		{"too many values for the walk", func(l *slog.Logger) {
			batch := make([]any, maxWalkNodes+1)
			for i := range batch {
				batch[i] = "user"
			}
			batch[len(batch)-1] = address
			l.Info("send", "args", batch)
		}, unrenderable},
		{"map containing itself through a struct", func(l *slog.Logger) {
			m := map[string]any{"to": address}
			m["holder"] = holder{M: m}
			l.Info("send", "args", m)
		}, unrenderable},
		{"map containing itself through an unexported field", func(l *slog.Logger) {
			// %+v would loop; encoding/json skips the field and can render it.
			m := map[string]any{"to": address}
			m["holder"] = privateHolder{m: m}
			l.Info("send", "args", m)
		}, mail.RedactedAddress},
		{"json.Marshaler around a map containing itself", func(l *slog.Logger) {
			// %+v would loop; encoding/json calls MarshalJSON and doesn't.
			m := map[string]any{}
			m["self"] = m
			l.Info("send", "args", loopMarshaler{M: m})
		}, mail.RedactedAddress},
		{"pointer loop", func(l *slog.Logger) {
			n := &node{Name: address}
			n.Next = n
			l.Info("send", "args", n)
		}, mail.RedactedAddress},
		{"MarshalJSON error", func(l *slog.Logger) { l.Info("send", "args", jsonError{}) }, mail.RedactedAddress},
		{"MarshalText error, MarshalJSON works", func(l *slog.Logger) {
			l.Info("send", "args", textErrorJSONWorks{})
		}, mail.RedactedAddress},
		{"address in a key", func(l *slog.Logger) { l.Info("send", address, "x") }, mail.RedactedAddress},
		{"address in a key of kind Any", func(l *slog.Logger) { l.Info("send", slog.Any(address, []int{1})) }, mail.RedactedAddress},
		{"address in a group name", func(l *slog.Logger) { l.Info("send", slog.Group(address, "id", 1)) }, mail.RedactedAddress},
		{"address in a key in a group", func(l *slog.Logger) { l.Info("send", slog.Group("job", address, 1)) }, mail.RedactedAddress},
		{"address in a key after logger.With", func(l *slog.Logger) { l.With(address, 1).Info("send") }, mail.RedactedAddress},
		{"address in logger.WithGroup", func(l *slog.Logger) { l.WithGroup(address).Info("send", "id", 1) }, mail.RedactedAddress},
		{"groups nested past the cap", func(l *slog.Logger) {
			a := slog.String("to", address)
			for range maxGroupDepth + 4 {
				a = slog.Group("g", a)
			}
			l.Info("send", a)
		}, tooDeep},
		{"group containing itself", func(l *slog.Logger) {
			attrs := []slog.Attr{slog.String("to", address), {}}
			attrs[1] = slog.Attr{Key: "self", Value: slog.GroupValue(attrs...)}
			l.Info("send", slog.Attr{Key: "job", Value: slog.GroupValue(attrs...)})
		}, tooDeep},
	}
	for _, tt := range tests {
		for _, inner := range innerHandlers {
			t.Run(tt.name+"/"+inner.name, func(t *testing.T) {
				var out bytes.Buffer
				tt.log(slog.New(redactingHandler{inner: inner.new(&out)}))
				if strings.Contains(out.String(), address) || !strings.Contains(out.String(), tt.want) {
					t.Errorf("logged %s, want the address replaced with %s", out.String(), tt.want)
				}
			})
		}
	}
}

// node can point to itself; %+v prints the nested pointer as an address,
// and encoding/json follows it.
type node struct {
	Name string
	Next *node
}

// recordingHandler keeps the attributes it is given, so a test can see
// their values rather than how they were rendered.
type recordingHandler struct {
	attrs *[]slog.Attr
}

func (recordingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h recordingHandler) Handle(_ context.Context, r slog.Record) error {
	r.Attrs(func(a slog.Attr) bool {
		*h.attrs = append(*h.attrs, a)
		return true
	})
	return nil
}

func (h recordingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	*h.attrs = append(*h.attrs, attrs...)
	return h
}

func (h recordingHandler) WithGroup(string) slog.Handler { return h }

// TestRedactingHandlerKeepsValuesWithoutAddresses checks that a value of
// kind Any with no address in it reaches the inner handler as it was
// logged, still of kind Any, so redaction doesn't change the shape of
// River's logs.
func TestRedactingHandlerKeepsValuesWithoutAddresses(t *testing.T) {
	shared := []any{"user 42"}
	sharedNode := &node{Name: "user 42"}
	values := map[string]any{
		"shared slice":   []any{shared, shared, map[string]any{"again": shared}},
		"shared pointer": []*node{sharedNode, sharedNode, {Next: sharedNode}},
		"slice":          []int64{1, 2, 3},
		"map":            map[string]string{"kind": "welcome_email"},
		"struct":         recipient{To: "user 42"},
		"pointer":        &recipient{To: "user 42"},
		"bytes":          []byte("no address here"),
		"marshaler":      idMarshaler{},
		"nil":            nil,
		"at sign only":   []string{"@", "a@", "@b"},
	}
	for name, value := range values {
		t.Run(name, func(t *testing.T) {
			var got []slog.Attr
			l := slog.New(redactingHandler{inner: recordingHandler{attrs: &got}})
			l.With("bound", value).Info("send", "args", value, slog.Group("job", "nested", value))
			if len(got) != 3 {
				t.Fatalf("got %d attributes, want 3: %v", len(got), got)
			}
			vals := []slog.Value{got[0].Value, got[1].Value}
			if group := got[2].Value; group.Kind() == slog.KindGroup && len(group.Group()) == 1 {
				vals = append(vals, group.Group()[0].Value)
			} else {
				t.Fatalf("group attribute is %v, want a group of one", group)
			}
			for _, v := range vals {
				if v.Kind() != slog.KindAny || !reflect.DeepEqual(v.Any(), value) {
					t.Errorf("inner handler got %v (kind %v), want %#v of kind Any", v, v.Kind(), value)
				}
			}
		})
	}
}

// dag shares each level's node between both children, so a renderer that
// follows the pointers reaches 2^depth leaves.
type dag struct {
	To   string
	L, R *dag
}

// TestRedactingHandlerBoundsSharedValues attacks the handler with values
// that are small in memory but exponential to render, because each level
// shares one pointer, slice or map between its children: rendering them in
// full to check them would let one log line take seconds or hours. Each
// must be logged quickly, with a bounded line, and without the address
// held at the bottom.
func TestRedactingHandlerBoundsSharedValues(t *testing.T) {
	const address = "ada@example.com"
	const depth = 30
	values := map[string]func() any{
		"pointers": func() any {
			d := &dag{To: address}
			for range depth {
				d = &dag{L: d, R: d}
			}
			return d
		},
		"slices": func() any {
			var s any = []any{address}
			for range depth {
				s = []any{s, s}
			}
			return s
		},
		"maps": func() any {
			var m any = map[string]any{"to": address}
			for range depth {
				m = map[string]any{"l": m, "r": m}
			}
			return m
		},
	}
	for name, value := range values {
		for _, inner := range innerHandlers {
			t.Run(name+"/"+inner.name, func(t *testing.T) {
				v := value()
				var out bytes.Buffer
				l := slog.New(redactingHandler{inner: inner.new(&out)})
				start := time.Now()
				l.Info("send", "args", v)
				if elapsed := time.Since(start); elapsed > time.Second {
					t.Errorf("logging took %v, want under a second", elapsed)
				}
				if out.Len() > 4096 || strings.Contains(out.String(), address) {
					t.Errorf("logged %d bytes: %.300s; want a short line without the address", out.Len(), out.String())
				}
			})
		}
	}
}

type cycleBehindUnexported struct{ m map[string]any }
type embeddedDAG struct{ D *dag }
type outerDAG struct{ embeddedDAG }
type textDAG struct{ D *dag }

func (textDAG) MarshalText() ([]byte, error) { return []byte("user 42"), nil }

func deepDAG(n int) *dag {
	d := &dag{}
	for range n {
		d = &dag{L: d, R: d}
	}
	return d
}

// TestRedactingHandlerFlagsWhatFmtCantPrint: a map that contains itself
// behind an unexported field, with no address. JSON renders it as {}; %+v
// would overflow the stack, so it must not be passed to the handler as is.
func TestRedactingHandlerFlagsWhatFmtCantPrint(t *testing.T) {
	m := map[string]any{"id": 42}
	m["self"] = m
	for _, inner := range innerHandlers {
		var out bytes.Buffer
		slog.New(redactingHandler{inner: inner.new(&out)}).Info("send", "args", cycleBehindUnexported{m: m})
		if !strings.Contains(out.String(), "{}") || strings.Contains(out.String(), unrenderable) {
			t.Errorf("%s: logged %s, want its JSON form {}", inner.name, out.String())
		}
	}
}

// TestRedactingHandlerWalksEmbeddedStructs: encoding/json follows the
// exported fields of an embedded unexported struct, so the JSON walk must
// too, or a shared-pointer value hidden there is encoded unbounded.
func TestRedactingHandlerWalksEmbeddedStructs(t *testing.T) {
	v := outerDAG{embeddedDAG{deepDAG(30)}}
	for _, inner := range innerHandlers {
		var out bytes.Buffer
		done := make(chan struct{})
		go func() {
			slog.New(redactingHandler{inner: inner.new(&out)}).Info("send", "args", v)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: logging did not finish in 5s", inner.name)
		}
	}
}

// TestRedactingHandlerStopsAtTextMarshalers: encoding/json calls
// MarshalText instead of walking the value, so a TextMarshaler holding a
// large value is checkable and keeps its kind.
func TestRedactingHandlerStopsAtTextMarshalers(t *testing.T) {
	var got []slog.Attr
	slog.New(redactingHandler{inner: recordingHandler{attrs: &got}}).Info("x", "v", textDAG{D: deepDAG(30)})
	if got[0].Value.Kind() != slog.KindAny {
		t.Errorf("kind %v, want Any", got[0].Value.Kind())
	}
}
