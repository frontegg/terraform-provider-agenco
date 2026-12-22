package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	testDevelopmentID = "11111111-1111-4111-8111-111111111111"
	testProductionID  = "22222222-2222-4222-8222-222222222222"
	testUnknownID     = "33333333-3333-4333-8333-333333333333"
)

func newPortalTokenServer(t *testing.T) *httptest.Server {
	t.Helper()
	claims := fmt.Sprintf(`{"type":"tenantApiToken","customClaims":{"accountEnvironments":[
		{"id":%q,"environmentName":"development","createdAt":"2026-08-03T12:59:32.000Z"},
		{"id":%q,"environmentName":"production","createdAt":"2026-08-11T07:09:31.000Z"}]}}`, testDevelopmentID, testProductionID)
	encoding := base64.RawURLEncoding
	token := encoding.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + encoding.EncodeToString([]byte(claims)) + ".signature"

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_ = json.NewEncoder(writer).Encode(map[string]interface{}{"token": token, "expiresIn": 3600})
	}))
	t.Cleanup(server.Close)
	return server
}

func configureProvider(t *testing.T, environmentID interface{}) *provider.ConfigureResponse {
	t.Helper()
	ctx := context.Background()
	agencoProvider := New("test")()

	var schemaResponse provider.SchemaResponse
	agencoProvider.Schema(ctx, provider.SchemaRequest{}, &schemaResponse)

	configuredValues := map[string]interface{}{
		"base_url":       newPortalTokenServer(t).URL,
		"client_id":      "client-id",
		"secret":         "client-secret",
		"environment_id": environmentID,
	}
	attributes := map[string]tftypes.Value{}
	for name := range schemaResponse.Schema.Attributes {
		attributes[name] = tftypes.NewValue(tftypes.String, configuredValues[name])
	}

	request := provider.ConfigureRequest{Config: tfsdk.Config{
		Schema: schemaResponse.Schema,
		Raw:    tftypes.NewValue(schemaResponse.Schema.Type().TerraformType(ctx), attributes),
	}}
	var response provider.ConfigureResponse
	agencoProvider.Configure(ctx, request, &response)
	return &response
}

func hasEnvironmentDiagnostic(diagnostics diag.Diagnostics, detail string) bool {
	for _, diagnostic := range diagnostics {
		withPath, ok := diagnostic.(diag.DiagnosticWithPath)
		if ok && withPath.Path().Equal(path.Root("environment_id")) && strings.Contains(diagnostic.Detail(), detail) {
			return true
		}
	}
	return false
}

func TestConfigureAcceptsCoveredEnvironment(t *testing.T) {
	t.Setenv("FRONTEGG_ENVIRONMENT_ID", "")

	response := configureProvider(t, testProductionID)

	if len(response.Diagnostics) != 0 {
		t.Errorf("unexpected diagnostics: %v", response.Diagnostics)
	}
	if response.ResourceData == nil {
		t.Error("resources did not receive a client")
	}
}

func TestConfigureRejectsUncoveredEnvironment(t *testing.T) {
	t.Setenv("FRONTEGG_ENVIRONMENT_ID", "")

	response := configureProvider(t, testUnknownID)

	if !response.Diagnostics.HasError() || !hasEnvironmentDiagnostic(response.Diagnostics, testUnknownID) {
		t.Errorf("expected an environment_id error, got: %v", response.Diagnostics)
	}
	if response.ResourceData != nil {
		t.Error("resources received a client despite the mismatch")
	}
}

func TestConfigureReadsEnvironmentFromEnvironmentVariable(t *testing.T) {
	t.Setenv("FRONTEGG_ENVIRONMENT_ID", testUnknownID)

	response := configureProvider(t, nil)

	if !response.Diagnostics.HasError() || !hasEnvironmentDiagnostic(response.Diagnostics, testUnknownID) {
		t.Errorf("expected the environment variable to be checked, got: %v", response.Diagnostics)
	}
}

func TestConfigureRejectsUnknownEnvironmentValue(t *testing.T) {
	t.Setenv("FRONTEGG_ENVIRONMENT_ID", "")

	response := configureProvider(t, tftypes.UnknownValue)

	if !response.Diagnostics.HasError() || !hasEnvironmentDiagnostic(response.Diagnostics, "known at plan time") {
		t.Errorf("expected an unknown value error, got: %v", response.Diagnostics)
	}
}

func TestConfigureWarnsWhenEnvironmentIsImplicit(t *testing.T) {
	t.Setenv("FRONTEGG_ENVIRONMENT_ID", "")

	response := configureProvider(t, nil)

	if response.Diagnostics.HasError() {
		t.Fatalf("unexpected error: %v", response.Diagnostics)
	}
	if !hasEnvironmentDiagnostic(response.Diagnostics.Warnings(), testDevelopmentID) {
		t.Errorf("expected a warning naming the environment, got: %v", response.Diagnostics)
	}
	if response.ResourceData == nil {
		t.Error("resources did not receive a client")
	}
}
