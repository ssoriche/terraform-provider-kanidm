package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// readResource refreshes a resource whose state holds only the given string
// attributes, and returns the new state.
func readResource(t *testing.T, srv tfprotov6.ProviderServer, typeName string, attrs map[string]string) tftypes.Value {
	t.Helper()
	ctx := context.Background()

	schemas, err := srv.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	typ, ok := schemas.ResourceSchemas[typeName].ValueType().(tftypes.Object)
	if !ok {
		t.Fatalf("%s: schema is not an object", typeName)
	}

	values := make(map[string]tftypes.Value, len(typ.AttributeTypes))
	for name, attrType := range typ.AttributeTypes {
		switch v, set := attrs[name]; {
		case set:
			values[name] = tftypes.NewValue(attrType, v)
		case name == "scope_map": // blocks are empty rather than null
			values[name] = tftypes.NewValue(attrType, []tftypes.Value{})
		default:
			values[name] = tftypes.NewValue(attrType, nil)
		}
	}

	resp, err := srv.ReadResource(ctx, &tfprotov6.ReadResourceRequest{
		TypeName:     typeName,
		CurrentState: dynamic(t, typ, tftypes.NewValue(typ, values)),
	})
	if err != nil {
		t.Fatal(err)
	}
	failOnDiagnostics(t, resp.Diagnostics)

	state, err := resp.NewState.Unmarshal(typ)
	if err != nil {
		t.Fatal(err)
	}

	return state
}

func TestReadMissingEntry(t *testing.T) {
	resources := map[string]map[string]string{
		"kanidm_group":           {"id": "gone"},
		"kanidm_oauth2_basic":    {"name": "gone"},
		"kanidm_person":          {"id": "gone"},
		"kanidm_service_account": {"id": "gone"},
	}
	responses := map[string]http.HandlerFunc{
		// What Kanidm sends when a lookup matches nothing.
		"200 with null body": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("null")) },
		"404":                http.NotFound,
	}

	for response, handler := range responses {
		for typeName, attrs := range resources {
			t.Run(typeName+"/"+response, func(t *testing.T) {
				server := httptest.NewServer(handler)
				t.Cleanup(server.Close)

				if state := readResource(t, newTestServer(t, server.URL), typeName, attrs); !state.IsNull() {
					t.Errorf("resource should be removed from state, got %s", state)
				}
			})
		}
	}
}

func TestReadExistingEntry(t *testing.T) {
	for typeName, key := range map[string]string{
		"kanidm_group":           "id",
		"kanidm_oauth2_basic":    "name",
		"kanidm_person":          "id",
		"kanidm_service_account": "id",
	} {
		t.Run(typeName, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"attrs": map[string]any{
					"name":                   []string{"present"},
					"oauth2_rs_basic_secret": []string{"hidden"},
				}})
			}))
			t.Cleanup(server.Close)

			state := readResource(t, newTestServer(t, server.URL), typeName, map[string]string{key: "present"})

			var attrs map[string]tftypes.Value
			if err := state.As(&attrs); err != nil {
				t.Fatal(err)
			}
			if want := tftypes.NewValue(tftypes.String, "present"); !attrs[key].Equal(want) {
				t.Errorf("%s = %s, want %s", key, attrs[key], want)
			}
		})
	}
}
