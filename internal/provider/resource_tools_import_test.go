package provider

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const toolsImportType = "agenco_tools_import"

// TestToolsImportDestroy checks that destroy hands the resource's own source to the client, whose
// scoping is covered in the client package.
func TestToolsImportDestroy(t *testing.T) {
	const toolsPath = "/app-integrations/resources/internal-tools/v1"
	var requests []string

	mux := http.NewServeMux()
	mux.HandleFunc("POST /auth/vendor", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"token":"test-token","expiresIn":3600}`))
	})
	mux.HandleFunc("GET "+toolsPath, func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, "list "+r.URL.Query().Get("sourceId"))
		_, _ = w.Write([]byte(`{"items":[{"id":"tool-1"}],"_metadata":{"totalPages":1}}`))
	})
	mux.HandleFunc("DELETE /", func(_ http.ResponseWriter, r *http.Request) {
		requests = append(requests, "delete "+r.URL.Path)
	})
	api := httptest.NewServer(mux)
	defer api.Close()

	ctx := context.Background()
	server := providerserver.NewProtocol6(New("test")())()
	schemas, err := server.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatalf("GetProviderSchema: %v", err)
	}

	encode := func(typ tftypes.Type, attributes map[string]string) *tfprotov6.DynamicValue {
		values := map[string]tftypes.Value{}
		for name, attributeType := range typ.(tftypes.Object).AttributeTypes {
			var value any
			if set, ok := attributes[name]; ok {
				value = set
			}
			values[name] = tftypes.NewValue(attributeType, value)
		}
		object := tftypes.NewValue(typ, values)
		if attributes == nil {
			object = tftypes.NewValue(typ, nil)
		}
		encoded, err := tfprotov6.NewDynamicValue(typ, object)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		return &encoded
	}

	configured, err := server.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{
		Config: encode(schemas.Provider.ValueType(), map[string]string{
			"base_url": api.URL, "client_id": "client-id", "secret": "secret",
		}),
	})
	if err != nil || len(configured.Diagnostics) != 0 {
		t.Fatalf("ConfigureProvider: %v %v", err, configured.Diagnostics)
	}

	resourceType := schemas.ResourceSchemas[toolsImportType].ValueType()
	applied, err := server.ApplyResourceChange(ctx, &tfprotov6.ApplyResourceChangeRequest{
		TypeName: toolsImportType,
		PriorState: encode(resourceType, map[string]string{
			"application_id": "app", "source_id": "source", "schema_type": "openapi",
		}),
		PlannedState: encode(resourceType, nil),
		Config:       encode(resourceType, nil),
	})
	if err != nil || len(applied.Diagnostics) != 0 {
		t.Fatalf("ApplyResourceChange: %v %v", err, applied.Diagnostics)
	}

	if want := []string{"list source", "delete " + toolsPath + "/tool-1"}; !slices.Equal(requests, want) {
		t.Errorf("requests = %q, want %q", requests, want)
	}
}

// TestToolsImportPlan drives refresh then plan over the provider protocol, as Terraform does, with
// the configuration held constant and only the document changing.
func TestToolsImportPlan(t *testing.T) {
	ctx := context.Background()
	server := providerserver.NewProtocol6(New("test")())()

	schemas, err := server.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatalf("GetProviderSchema: %v", err)
	}
	objectType := schemas.ResourceSchemas[toolsImportType].ValueType()

	encode := func(attributes map[string]tftypes.Value) *tfprotov6.DynamicValue {
		value := tftypes.NewValue(objectType, nil)
		if attributes != nil {
			value = tftypes.NewValue(objectType, attributes)
		}
		encoded, err := tfprotov6.NewDynamicValue(objectType, value)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		return &encoded
	}
	decode := func(encoded *tfprotov6.DynamicValue) map[string]tftypes.Value {
		value, err := encoded.Unmarshal(objectType)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		var attributes map[string]tftypes.Value
		if err := value.As(&attributes); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return attributes
	}

	text := func(value any) tftypes.Value { return tftypes.NewValue(tftypes.String, value) }
	number := func(value any) tftypes.Value { return tftypes.NewValue(tftypes.Number, value) }
	boolean := func(value any) tftypes.Value { return tftypes.NewValue(tftypes.Bool, value) }

	const imported, edited = `{"openapi":"3.0.0"}`, `{"openapi":"3.1.0"}`
	schemaFile := filepath.Join(t.TempDir(), "api.json")

	config := map[string]tftypes.Value{
		"id":             text(nil),
		"application_id": text("app"),
		"source_id":      text("source"),
		"schema_file":    text(schemaFile),
		"schema_type":    text("openapi"),
		"schema_hash":    text(nil),
		"tools_count":    number(nil),
		"prune":          boolean(nil),
		"pruned_count":   number(nil),
	}
	state := maps.Clone(config)
	state["id"] = text("app/source")
	state["schema_hash"] = text(hashContents([]byte(imported)))
	state["tools_count"] = number(3)
	state["prune"] = boolean(false)
	state["pruned_count"] = number(0)

	// State as 1.0.x wrote it, before prune existed.
	oldState := maps.Clone(state)
	oldState["prune"] = boolean(nil)
	oldState["pruned_count"] = number(nil)

	cases := []struct {
		name     string
		prior    map[string]tftypes.Value // nil on create
		document string                   // "" leaves no file
		prune    bool                     // set prune = true in the configuration
		wantHash string
		wantDiff bool
		wantErr  bool
	}{
		{name: "create", document: imported, wantHash: hashContents([]byte(imported)), wantDiff: true},
		{name: "unchanged", prior: state, document: imported, wantHash: hashContents([]byte(imported))},
		{name: "unchanged since 1.0.x", prior: oldState, document: imported, wantHash: hashContents([]byte(imported))},
		{name: "edited document", prior: state, document: edited, wantHash: hashContents([]byte(edited)), wantDiff: true},
		{name: "prune turned on", prior: state, document: imported, prune: true, wantHash: hashContents([]byte(imported)), wantDiff: true},
		{name: "missing document", prior: state, wantErr: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if err := os.RemoveAll(schemaFile); err != nil {
				t.Fatalf("remove schema file: %v", err)
			}
			if testCase.document != "" {
				if err := os.WriteFile(schemaFile, []byte(testCase.document), 0o600); err != nil {
					t.Fatalf("write schema file: %v", err)
				}
			}

			config := maps.Clone(config)
			if testCase.prune {
				config["prune"] = boolean(true)
			}

			// Terraform proposes the configuration, with computed values carried over from
			// the refreshed state.
			prior, proposed := encode(nil), config
			var refreshed map[string]tftypes.Value
			if testCase.prior != nil {
				read, err := server.ReadResource(ctx, &tfprotov6.ReadResourceRequest{
					TypeName:     toolsImportType,
					CurrentState: encode(testCase.prior),
				})
				if err != nil {
					t.Fatalf("ReadResource: %v", err)
				}
				prior, refreshed = read.NewState, decode(read.NewState)
				proposed = maps.Clone(config)
				for _, name := range []string{"id", "schema_hash", "tools_count", "prune", "pruned_count"} {
					if config[name].IsNull() {
						proposed[name] = refreshed[name]
					}
				}
			}

			plan, err := server.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{
				TypeName:         toolsImportType,
				PriorState:       prior,
				ProposedNewState: encode(proposed),
				Config:           encode(config),
			})
			if err != nil {
				t.Fatalf("PlanResourceChange: %v", err)
			}

			var errors []string
			for _, diagnostic := range plan.Diagnostics {
				if diagnostic.Severity == tfprotov6.DiagnosticSeverityError {
					errors = append(errors, diagnostic.Detail)
				}
			}
			if testCase.wantErr {
				if len(errors) != 1 || !strings.Contains(errors[0], schemaFile) {
					t.Errorf("errors = %q, want one naming %s", errors, schemaFile)
				}
				return
			}
			if len(errors) != 0 {
				t.Fatalf("unexpected errors: %q", errors)
			}

			planned := decode(plan.PlannedState)
			if want := text(testCase.wantHash); !planned["schema_hash"].Equal(want) {
				t.Errorf("schema_hash = %s, want %s", planned["schema_hash"], want)
			}
			for _, name := range []string{"tools_count", "pruned_count"} {
				if unknown := !planned[name].IsKnown(); unknown != testCase.wantDiff {
					t.Errorf("%s unknown = %t, want %t", name, unknown, testCase.wantDiff)
				}
			}
			if testCase.prior != nil && !testCase.wantDiff {
				for name, value := range planned {
					if !value.Equal(refreshed[name]) {
						t.Errorf("%s planned %s over %s, want no diff", name, value, refreshed[name])
					}
				}
			}
		})
	}
}
