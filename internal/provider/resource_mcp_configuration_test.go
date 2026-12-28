package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const mcpConfigurationType = "agenco_mcp_configuration"

// mcpConfigurationHarness drives the resource over the provider protocol against a fake API that,
// like the real one, keeps the stored tenantSelectionEnabled when a request leaves it out.
type mcpConfigurationHarness struct {
	t          *testing.T
	server     tfprotov6.ProviderServer
	objectType tftypes.Object
	stored     bool
	requests   []map[string]any
}

func newMcpConfigurationHarness(t *testing.T, stored bool) *mcpConfigurationHarness {
	t.Helper()
	ctx := context.Background()
	harness := &mcpConfigurationHarness{t: t, stored: stored}

	const configurationsPath = "/app-integrations/resources/app-mcp-configurations/v1"
	respond := func(w http.ResponseWriter) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "config", "appId": "app", "baseUrl": "https://example.com", "apiTimeout": 5000,
			"behaviorRiskThreshold": "high", "tenantSelectionEnabled": harness.stored,
		})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /auth/vendor", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"token":"test-token","expiresIn":3600}`))
	})
	mux.HandleFunc("GET "+configurationsPath, func(w http.ResponseWriter, _ *http.Request) { respond(w) })
	mux.HandleFunc("POST "+configurationsPath, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		harness.requests = append(harness.requests, body)
		if value, ok := body["tenantSelectionEnabled"].(bool); ok {
			harness.stored = value
		}
		respond(w)
	})
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)

	harness.server = providerserver.NewProtocol6(New("test")())()
	schemas, err := harness.server.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatalf("GetProviderSchema: %v", err)
	}
	harness.objectType = schemas.ResourceSchemas[mcpConfigurationType].ValueType().(tftypes.Object)

	providerType := schemas.Provider.ValueType().(tftypes.Object)
	providerValues := map[string]any{"base_url": api.URL, "client_id": "client-id", "secret": "secret"}
	values := map[string]tftypes.Value{}
	for name, attributeType := range providerType.AttributeTypes {
		values[name] = tftypes.NewValue(attributeType, providerValues[name])
	}
	providerConfig, err := tfprotov6.NewDynamicValue(providerType, tftypes.NewValue(providerType, values))
	if err != nil {
		t.Fatalf("encode provider configuration: %v", err)
	}
	configured, err := harness.server.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{Config: &providerConfig})
	if err != nil || len(configured.Diagnostics) != 0 {
		t.Fatalf("ConfigureProvider: %v %v", err, configured.Diagnostics)
	}
	return harness
}

// object builds a resource value with every attribute not listed left null. A nil map is the
// absent object.
func (h *mcpConfigurationHarness) object(attributes map[string]any) *tfprotov6.DynamicValue {
	h.t.Helper()
	value := tftypes.NewValue(h.objectType, nil)
	if attributes != nil {
		values := map[string]tftypes.Value{}
		for name, attributeType := range h.objectType.AttributeTypes {
			values[name] = tftypes.NewValue(attributeType, attributes[name])
		}
		value = tftypes.NewValue(h.objectType, values)
	}
	encoded, err := tfprotov6.NewDynamicValue(h.objectType, value)
	if err != nil {
		h.t.Fatalf("encode: %v", err)
	}
	return &encoded
}

func (h *mcpConfigurationHarness) decode(encoded *tfprotov6.DynamicValue) tftypes.Value {
	h.t.Helper()
	value, err := encoded.Unmarshal(h.objectType)
	if err != nil {
		h.t.Fatalf("decode: %v", err)
	}
	return value
}

func (h *mcpConfigurationHarness) tenantSelection(encoded *tfprotov6.DynamicValue) *bool {
	h.t.Helper()
	var attributes map[string]tftypes.Value
	if err := h.decode(encoded).As(&attributes); err != nil {
		h.t.Fatalf("decode: %v", err)
	}
	var enabled *bool
	if err := attributes["tenant_selection_enabled"].As(&enabled); err != nil {
		h.t.Fatalf("decode tenant_selection_enabled: %v", err)
	}
	return enabled
}

// apply plans and applies one change, returning the new state.
func (h *mcpConfigurationHarness) apply(prior, proposed, config *tfprotov6.DynamicValue) *tfprotov6.DynamicValue {
	h.t.Helper()
	ctx := context.Background()
	planned, err := h.server.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{
		TypeName: mcpConfigurationType, PriorState: prior, ProposedNewState: proposed, Config: config,
	})
	if err != nil || len(planned.Diagnostics) != 0 {
		h.t.Fatalf("PlanResourceChange: %v %v", err, planned.Diagnostics)
	}
	applied, err := h.server.ApplyResourceChange(ctx, &tfprotov6.ApplyResourceChangeRequest{
		TypeName: mcpConfigurationType, PriorState: prior, PlannedState: planned.PlannedState, Config: config,
	})
	if err != nil || len(applied.Diagnostics) != 0 {
		h.t.Fatalf("ApplyResourceChange: %v %v", err, applied.Diagnostics)
	}
	return applied.NewState
}

func TestMcpConfigurationSendsTenantSelection(t *testing.T) {
	h := newMcpConfigurationHarness(t, false)
	config := h.object(map[string]any{"application_id": "app", "tenant_selection_enabled": true})

	state := h.apply(h.object(nil), config, config)

	if sent := h.requests[0]["tenantSelectionEnabled"]; sent != true {
		t.Errorf("tenantSelectionEnabled sent = %v, want true", sent)
	}
	if got := h.tenantSelection(state); got == nil || !*got {
		t.Errorf("tenant_selection_enabled = %v, want true", got)
	}
}

// Creating is an upsert, so neither the first apply nor a later unrelated change may carry a value
// for an unset attribute.
func TestMcpConfigurationUnsetTenantSelectionKeepsStoredValue(t *testing.T) {
	h := newMcpConfigurationHarness(t, true)
	config := h.object(map[string]any{"application_id": "app"})

	state := h.apply(h.object(nil), config, config)

	var proposed map[string]tftypes.Value
	if err := h.decode(state).As(&proposed); err != nil {
		t.Fatalf("decode: %v", err)
	}
	proposed["base_url"] = tftypes.NewValue(tftypes.String, "https://api.example.com")
	changed, err := tfprotov6.NewDynamicValue(h.objectType, tftypes.NewValue(h.objectType, proposed))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	state = h.apply(state, &changed, h.object(map[string]any{
		"application_id": "app", "base_url": "https://api.example.com",
	}))

	if len(h.requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(h.requests))
	}
	for _, request := range h.requests {
		if sent, ok := request["tenantSelectionEnabled"]; ok {
			t.Errorf("tenantSelectionEnabled sent = %v, want it omitted", sent)
		}
	}
	if got := h.tenantSelection(state); got == nil || !*got {
		t.Errorf("tenant_selection_enabled = %v, want the stored true", got)
	}
}

// State written by v1.2.0 has no tenant_selection_enabled. Refresh must fill it from the API and
// the following plan must be empty.
func TestMcpConfigurationUpgradeFromStateWithoutTenantSelection(t *testing.T) {
	ctx := context.Background()
	h := newMcpConfigurationHarness(t, true)

	upgraded, err := h.server.UpgradeResourceState(ctx, &tfprotov6.UpgradeResourceStateRequest{
		TypeName: mcpConfigurationType,
		RawState: &tfprotov6.RawState{JSON: []byte(`{"id":"config","application_id":"app",
			"base_url":"https://example.com","api_timeout":5000,"external_authorization_url":null,
			"enable_advanced_tools":false,"slim_semantic_search_enabled":false,
			"integration_tools_enabled":false,"behavior_risk_threshold":"high",
			"behavior_risk_actions":null,"list_tool_page_size":null}`)},
	})
	if err != nil || len(upgraded.Diagnostics) != 0 {
		t.Fatalf("UpgradeResourceState: %v %v", err, upgraded.Diagnostics)
	}
	read, err := h.server.ReadResource(ctx, &tfprotov6.ReadResourceRequest{
		TypeName: mcpConfigurationType, CurrentState: upgraded.UpgradedState,
	})
	if err != nil || len(read.Diagnostics) != 0 {
		t.Fatalf("ReadResource: %v %v", err, read.Diagnostics)
	}
	if got := h.tenantSelection(read.NewState); got == nil || !*got {
		t.Errorf("tenant_selection_enabled after refresh = %v, want true", got)
	}

	planned, err := h.server.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{
		TypeName: mcpConfigurationType, PriorState: read.NewState, ProposedNewState: read.NewState,
		Config: h.object(map[string]any{"application_id": "app"}),
	})
	if err != nil || len(planned.Diagnostics) != 0 {
		t.Fatalf("PlanResourceChange: %v %v", err, planned.Diagnostics)
	}
	if !h.decode(planned.PlannedState).Equal(h.decode(read.NewState)) {
		t.Errorf("plan is not empty: %s", h.decode(planned.PlannedState))
	}
}
