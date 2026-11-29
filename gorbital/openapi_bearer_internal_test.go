package gorbital

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"gorbital.dev/modules/openapi"
)

// TestBearerDescriptionNamesOnlyServedRoutes: the bearer scheme names the
// login and API key routes only when the app serves them (ADR-0089), and
// an app with both keeps the v0.1 text the frozen contracts hold.
func TestBearerDescriptionNamesOnlyServedRoutes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		paths []string
		want  string
	}{
		{"login and API keys", []string{"/v1/auth/login", "/v1/auth/api-keys"}, bearerDescription},
		{"login only", []string{"/v1/auth/login"}, bearerSessionDescription},
		{"API keys only", []string{"/v1/auth/api-keys"}, bearerAPIKeyDescription},
		{"neither", nil, bearerOtherDescription},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := openapi.New(http.NewServeMux(), "t", "v0.0.0", openapi.WithBearerAuth(bearerDescription))
			for _, p := range tc.paths {
				huma.Register(api, huma.Operation{OperationID: "op" + p, Method: http.MethodPost, Path: p},
					func(context.Context, *struct{}) (*struct{}, error) { return nil, nil })
			}
			// A GET alone isn't the route the description names.
			huma.Register(api, huma.Operation{OperationID: "list-keys", Method: http.MethodGet, Path: "/v1/auth/api-keys"},
				func(context.Context, *struct{}) (*struct{}, error) { return nil, nil })
			describeBearer(api)
			if got := api.OpenAPI().Components.SecuritySchemes[openapi.BearerScheme].Description; got != tc.want {
				t.Errorf("description = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBearerDescriptionWithoutAScheme(t *testing.T) {
	api := openapi.New(http.NewServeMux(), "t", "v0.0.0")
	describeBearer(api) // must not panic
	if _, ok := api.OpenAPI().Components.SecuritySchemes[openapi.BearerScheme]; ok {
		t.Error("describeBearer added a bearer scheme the API didn't declare")
	}
}

// TestExportedDocumentDescribesTheBearerRoutesItServes: the document
// orb and api/openapi.json are written from runs describeBearer, so an app
// that serves neither login nor API keys doesn't name them.
func TestExportedDocumentDescribesTheBearerRoutesItServes(t *testing.T) {
	var buf bytes.Buffer
	if err := writeOpenAPI(&buf, options{name: "t"}); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Components struct {
			SecuritySchemes map[string]struct{ Description string } `json:"securitySchemes"`
		} `json:"components"`
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if got := doc.Components.SecuritySchemes[openapi.BearerScheme].Description; got != bearerOtherDescription {
		t.Errorf("bearer description = %q, want %q", got, bearerOtherDescription)
	}
}
