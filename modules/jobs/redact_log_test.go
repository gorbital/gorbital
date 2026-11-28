package jobs

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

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
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			tt.log(slog.New(redactingHandler{inner: slog.NewJSONHandler(&out, nil)}))
			if strings.Contains(out.String(), address) || !strings.Contains(out.String(), mail.RedactedAddress) {
				t.Errorf("logged %s, want the address replaced with %s", out.String(), mail.RedactedAddress)
			}
		})
	}
}
