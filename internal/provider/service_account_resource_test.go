package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	adminUUID  = "d0000000-0000-4000-8000-000000000001"
	adminSPN   = "terraform-admin@idm.example.com"
	groupUUID  = "00000000-0000-0000-0000-000000000001"
	groupSPN   = "idm_admins@idm.example.com"
	personUUID = "d0000000-0000-4000-8000-000000000002"
	personSPN  = "alice@idm.example.com"
)

type mockEntry struct{ kind, uuid, spn string }

// mockKanidm serves the endpoints used by service accounts. Like Kanidm, it
// answers lookups that match nothing with 200 and a null body.
type mockKanidm struct {
	*httptest.Server
	managedBy string // value returned for the app account's entry_managed_by
	status    int    // when set, returned for manager lookups

	mu       sync.Mutex
	requests []string
}

func newMockKanidm(t *testing.T, managedBy string) *mockKanidm {
	t.Helper()

	entries := []mockEntry{
		{"service_account", adminUUID, adminSPN},
		{"group", groupUUID, groupSPN},
		{"person", personUUID, personSPN},
	}

	m := &mockKanidm{managedBy: managedBy}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.requests = append(m.requests, r.Method+" "+r.URL.EscapedPath()+" "+string(body))
		m.mu.Unlock()

		reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		if r.Method != http.MethodGet {
			if strings.HasSuffix(r.URL.Path, "/_api_token") {
				reply("new.api.token")
				return
			}
			reply(nil)
			return
		}

		kind, id, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
		if kind == "service_account" && id == "app" {
			reply(map[string]any{"attrs": map[string]any{
				"name": []string{"app"}, "displayname": []string{"App"}, "entry_managed_by": []string{m.managedBy},
			}})
			return
		}
		if m.status != 0 {
			w.WriteHeader(m.status)
			return
		}
		for _, e := range entries {
			name, _, _ := strings.Cut(e.spn, "@")
			if e.kind == kind && slices.Contains([]string{e.uuid, e.spn, name}, id) {
				reply(map[string]any{"attrs": map[string]any{
					"uuid": []string{e.uuid}, "spn": []string{e.spn}, "name": []string{name},
				}})
				return
			}
		}
		reply(nil)
	}))
	t.Cleanup(m.Close)

	return m
}

// writes returns the requests that were not reads.
func (m *mockKanidm) writes() []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	return slices.DeleteFunc(slices.Clone(m.requests), func(r string) bool { return strings.HasPrefix(r, "GET ") })
}

var serviceAccountType = tftypes.Object{AttributeTypes: map[string]tftypes.Type{
	"id":               tftypes.String,
	"displayname":      tftypes.String,
	"api_token":        tftypes.String,
	"entry_managed_by": tftypes.Set{ElementType: tftypes.String},
}}

// account builds a service account value. token is a string, nil or tftypes.UnknownValue.
func account(displayName string, token any, managedBy ...any) tftypes.Value {
	managers := make([]tftypes.Value, 0, len(managedBy))
	for _, m := range managedBy {
		managers = append(managers, tftypes.NewValue(tftypes.String, m))
	}

	return tftypes.NewValue(serviceAccountType, map[string]tftypes.Value{
		"id":               tftypes.NewValue(tftypes.String, "app"),
		"displayname":      tftypes.NewValue(tftypes.String, displayName),
		"api_token":        tftypes.NewValue(tftypes.String, token),
		"entry_managed_by": tftypes.NewValue(tftypes.Set{ElementType: tftypes.String}, managers),
	})
}

func dynamic(t *testing.T, typ tftypes.Type, v tftypes.Value) *tfprotov6.DynamicValue {
	t.Helper()
	dv, err := tfprotov6.NewDynamicValue(typ, v)
	if err != nil {
		t.Fatal(err)
	}

	return &dv
}

func decode(t *testing.T, dv *tfprotov6.DynamicValue) tftypes.Value {
	t.Helper()
	v, err := dv.Unmarshal(serviceAccountType)
	if err != nil {
		t.Fatal(err)
	}

	return v
}

func newTestServer(t *testing.T, serverURL string) tfprotov6.ProviderServer {
	t.Helper()
	srv, err := providerserver.NewProtocol6WithError(New("test")())()
	if err != nil {
		t.Fatal(err)
	}

	typ := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"url": tftypes.String, "token": tftypes.String}}
	resp, err := srv.ConfigureProvider(context.Background(), &tfprotov6.ConfigureProviderRequest{
		Config: dynamic(t, typ, tftypes.NewValue(typ, map[string]tftypes.Value{
			"url":   tftypes.NewValue(tftypes.String, serverURL),
			"token": tftypes.NewValue(tftypes.String, "test"),
		})),
	})
	if err != nil {
		t.Fatal(err)
	}
	failOnDiagnostics(t, resp.Diagnostics)

	return srv
}

func failOnDiagnostics(t *testing.T, diags []*tfprotov6.Diagnostic) {
	t.Helper()
	for _, d := range diags {
		t.Fatalf("unexpected diagnostic: %s: %s", d.Summary, d.Detail)
	}
}

// plan runs PlanResourceChange the way Terraform does: the proposed state is the
// configuration with computed values carried over from the prior state.
func plan(t *testing.T, srv tfprotov6.ProviderServer, prior, config, proposed tftypes.Value) *tfprotov6.PlanResourceChangeResponse {
	t.Helper()
	resp, err := srv.PlanResourceChange(context.Background(), &tfprotov6.PlanResourceChangeRequest{
		TypeName:         "kanidm_service_account",
		PriorState:       dynamic(t, serviceAccountType, prior),
		Config:           dynamic(t, serviceAccountType, config),
		ProposedNewState: dynamic(t, serviceAccountType, proposed),
	})
	if err != nil {
		t.Fatal(err)
	}

	return resp
}

func TestServiceAccountPlan(t *testing.T) {
	const token = "existing.api.token"

	tests := map[string]struct {
		stateToken  any
		stateBy     []any
		displayName string
		configBy    []any
		want        tftypes.Value
	}{
		"uuid in state, service account SPN in config": {
			token, []any{adminUUID}, "App", []any{adminSPN}, account("App", token, adminUUID),
		},
		"uuid in state, group SPN in config": {
			token, []any{groupUUID}, "App", []any{groupSPN}, account("App", token, groupUUID),
		},
		"uuid in state, person SPN in config": {
			token, []any{personUUID}, "App", []any{personSPN}, account("App", token, personUUID),
		},
		"uuid in state, short name in config": {
			token, []any{adminUUID}, "App", []any{"terraform-admin"}, account("App", token, adminUUID),
		},
		"SPN in state, uuid in config": {
			token, []any{adminSPN}, "App", []any{adminUUID}, account("App", token, adminSPN),
		},
		"no token in state": {
			nil, []any{groupUUID}, "App", []any{groupSPN}, account("App", nil, groupUUID),
		},
		"different manager is still a change": {
			token, []any{adminUUID}, "App", []any{groupSPN}, account("App", token, groupSPN),
		},
		"unresolvable manager is still a change": {
			token, []any{adminUUID}, "App", []any{"missing@idm.example.com"}, account("App", token, "missing@idm.example.com"),
		},
		"extra manager is still a change": {
			token, []any{adminUUID}, "App", []any{adminSPN, groupSPN}, account("App", token, adminSPN, groupSPN),
		},
		"two names for one manager do not match two managers": {
			token, []any{adminUUID, groupUUID}, "App", []any{adminSPN, "terraform-admin"},
			account("App", token, adminSPN, "terraform-admin"),
		},
		"unknown manager is left alone": {
			token, []any{adminUUID}, "App", []any{tftypes.UnknownValue}, account("App", token, tftypes.UnknownValue),
		},
		"displayname change keeps token and manager": {
			token, []any{adminUUID}, "Renamed", []any{adminSPN}, account("Renamed", token, adminUUID),
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			m := newMockKanidm(t, adminUUID)
			resp := plan(t, newTestServer(t, m.URL),
				account("App", tt.stateToken, tt.stateBy...),
				account(tt.displayName, nil, tt.configBy...),
				account(tt.displayName, tt.stateToken, tt.configBy...),
			)
			failOnDiagnostics(t, resp.Diagnostics)

			if got := decode(t, resp.PlannedState); !got.Equal(tt.want) {
				t.Errorf("planned state:\n got %s\nwant %s", got, tt.want)
			}
			if w := m.writes(); len(w) > 0 {
				t.Errorf("planning must not write to Kanidm, got %v", w)
			}
		})
	}
}

func TestServiceAccountPlanLookupErrors(t *testing.T) {
	for name, tt := range map[string]struct {
		status    int
		wantError bool
	}{
		"forbidden is treated as a change": {http.StatusForbidden, false},
		"server error fails the plan":      {http.StatusInternalServerError, true},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMockKanidm(t, adminUUID)
			m.status = tt.status
			resp := plan(t, newTestServer(t, m.URL),
				account("App", "a.b.c", adminUUID), account("App", nil, adminSPN), account("App", "a.b.c", adminSPN))

			// Only errors stop Terraform; a warning would let the apply go ahead.
			got := slices.ContainsFunc(resp.Diagnostics, func(d *tfprotov6.Diagnostic) bool {
				return d.Severity == tfprotov6.DiagnosticSeverityError
			})
			if got != tt.wantError {
				t.Fatalf("diagnostics = %v, want error %v", resp.Diagnostics, tt.wantError)
			}
			if want := account("App", "a.b.c", adminSPN); !tt.wantError && !decode(t, resp.PlannedState).Equal(want) {
				t.Errorf("planned state = %s, want %s", decode(t, resp.PlannedState), want)
			}
		})
	}
}

func TestServiceAccountCreatePlansUnknownToken(t *testing.T) {
	m := newMockKanidm(t, adminUUID)
	resp := plan(t, newTestServer(t, m.URL),
		tftypes.NewValue(serviceAccountType, nil),
		account("App", nil, adminSPN),
		account("App", tftypes.UnknownValue, adminSPN))
	failOnDiagnostics(t, resp.Diagnostics)

	if got, want := decode(t, resp.PlannedState), account("App", tftypes.UnknownValue, adminSPN); !got.Equal(want) {
		t.Errorf("planned state = %s, want %s", got, want)
	}
}

func TestServiceAccountUpdateKeepsToken(t *testing.T) {
	m := newMockKanidm(t, adminUUID)
	srv := newTestServer(t, m.URL)
	prior := account("App", "a.b.c", adminUUID)
	config := account("App", nil, groupSPN)
	planned := plan(t, srv, prior, config, account("App", "a.b.c", groupSPN))
	failOnDiagnostics(t, planned.Diagnostics)

	resp, err := srv.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName:     "kanidm_service_account",
		PriorState:   dynamic(t, serviceAccountType, prior),
		Config:       dynamic(t, serviceAccountType, config),
		PlannedState: planned.PlannedState,
	})
	if err != nil {
		t.Fatal(err)
	}
	failOnDiagnostics(t, resp.Diagnostics)

	if got, want := decode(t, resp.NewState), account("App", "a.b.c", groupSPN); !got.Equal(want) {
		t.Errorf("new state = %s, want %s", got, want)
	}

	w := m.writes()
	if len(w) != 1 || !strings.HasPrefix(w[0], "PATCH /v1/service_account/app ") || !strings.Contains(w[0], groupSPN) {
		t.Errorf("want a single PATCH setting %s, got %v", groupSPN, w)
	}
}

func TestServiceAccountLookupEscapesIdentifier(t *testing.T) {
	m := newMockKanidm(t, adminUUID)
	plan(t, newTestServer(t, m.URL),
		account("App", "a.b.c", adminUUID), account("App", nil, "../x?y"), account("App", "a.b.c", "../x?y"))

	want := "GET /v1/group/" + url.PathEscape("../x?y") + " "
	if !slices.ContainsFunc(m.requests, func(r string) bool { return strings.HasPrefix(r, want) }) {
		t.Errorf("want a request starting with %q, got %v", want, m.requests)
	}
}
