package provider

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// fakeAnchor answers each "METHOD path" with a status and a JSON body, and records the
// request bodies it got.
type fakeAnchor struct {
	answers  map[string]fakeAnswer
	requests map[string]map[string]any
}

type fakeAnswer struct {
	status int
	body   string
}

func newFakeAnchor(answers map[string]fakeAnswer) *fakeAnchor {
	return &fakeAnchor{answers: answers, requests: map[string]map[string]any{}}
}

func (f *fakeAnchor) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	call := req.Method + " " + req.URL.Path
	raw, _ := io.ReadAll(req.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	f.requests[call] = body

	answer, ok := f.answers[call]
	if !ok {
		answer = fakeAnswer{http.StatusTeapot, `{"unexpected":"` + call + `"}`}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(answer.status)
	_, _ = io.WriteString(w, answer.body)
}

// planAndApply runs one resource change through the provider server as Terraform does:
// it plans config over prior, applies the plan, and refuses a new state that differs from
// a planned value. A nil prior creates the resource. It returns the new state and the
// apply errors.
func planAndApply(
	t *testing.T, anchor http.Handler, typeName string, prior, config map[string]tftypes.Value,
) (map[string]tftypes.Value, string) {
	t.Helper()
	ctx := t.Context()

	api := httptest.NewServer(anchor)
	t.Cleanup(api.Close)
	server, err := providerserver.NewProtocol6WithError(New("test")())()
	if err != nil {
		t.Fatal(err)
	}
	schemas, err := server.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}

	encode := func(typ tftypes.Type, value tftypes.Value) *tfprotov6.DynamicValue {
		t.Helper()
		encoded, encodeErr := tfprotov6.NewDynamicValue(typ, value)
		if encodeErr != nil {
			t.Fatal(encodeErr)
		}
		return &encoded
	}
	object := func(typ tftypes.Object, set map[string]tftypes.Value) tftypes.Value {
		values := make(map[string]tftypes.Value, len(typ.AttributeTypes))
		for name, attributeType := range typ.AttributeTypes {
			values[name] = tftypes.NewValue(attributeType, nil)
		}
		maps.Copy(values, set)
		return tftypes.NewValue(typ, values)
	}

	providerType := schemas.Provider.ValueType().(tftypes.Object)
	configured, err := server.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{
		Config: encode(providerType, object(providerType, map[string]tftypes.Value{
			"base_url": tftypes.NewValue(tftypes.String, api.URL),
			"token":    tftypes.NewValue(tftypes.String, "test"),
		})),
	})
	if err != nil || len(configured.Diagnostics) > 0 {
		t.Fatalf("configure: %v %s", err, diagnosticText(configured.Diagnostics))
	}

	schema := schemas.ResourceSchemas[typeName]
	resourceType := schema.ValueType().(tftypes.Object)
	proposed := maps.Clone(config)
	for _, attribute := range schema.Block.Attributes {
		if _, set := config[attribute.Name]; set || !attribute.Computed {
			continue
		}
		if value, known := prior[attribute.Name]; known {
			proposed[attribute.Name] = value
		}
	}
	priorValue := tftypes.NewValue(resourceType, nil)
	if prior != nil {
		priorValue = object(resourceType, prior)
	}
	configValue := encode(resourceType, object(resourceType, config))

	planned, err := server.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{
		TypeName:         typeName,
		PriorState:       encode(resourceType, priorValue),
		ProposedNewState: encode(resourceType, object(resourceType, proposed)),
		Config:           configValue,
	})
	if err != nil || len(planned.Diagnostics) > 0 {
		t.Fatalf("plan: %v %s", err, diagnosticText(planned.Diagnostics))
	}
	applied, err := server.ApplyResourceChange(ctx, &tfprotov6.ApplyResourceChangeRequest{
		TypeName:       typeName,
		PriorState:     encode(resourceType, priorValue),
		PlannedState:   planned.PlannedState,
		Config:         configValue,
		PlannedPrivate: planned.PlannedPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}

	decode := func(encoded *tfprotov6.DynamicValue) map[string]tftypes.Value {
		t.Helper()
		value, decodeErr := encoded.Unmarshal(resourceType)
		if decodeErr != nil {
			t.Fatal(decodeErr)
		}
		attributes := map[string]tftypes.Value{}
		if value.IsNull() {
			return nil
		}
		if decodeErr = value.As(&attributes); decodeErr != nil {
			t.Fatal(decodeErr)
		}
		return attributes
	}

	state, applyErrors := decode(applied.NewState), diagnosticText(applied.Diagnostics)
	if applyErrors == "" {
		for name, want := range decode(planned.PlannedState) {
			if want.IsFullyKnown() && !want.Equal(state[name]) {
				t.Errorf("inconsistent result after apply: %s was planned as %s, but is now %s", name, want, state[name])
			}
		}
	}
	return state, applyErrors
}

func diagnosticText(diagnostics []*tfprotov6.Diagnostic) string {
	lines := make([]string, 0, len(diagnostics))
	for _, d := range diagnostics {
		lines = append(lines, d.Summary+": "+d.Detail)
	}
	return strings.Join(lines, "\n")
}

func tfString(value string) tftypes.Value { return tftypes.NewValue(tftypes.String, value) }

func tfStrings(values ...string) tftypes.Value {
	elements := make([]tftypes.Value, 0, len(values))
	for _, value := range values {
		elements = append(elements, tfString(value))
	}
	return tftypes.NewValue(tftypes.Set{ElementType: tftypes.String}, elements)
}

func requireNoApplyError(t *testing.T, applyErrors string) {
	t.Helper()
	if applyErrors != "" {
		t.Fatalf("apply: %s", applyErrors)
	}
}

func TestProductUpdateKeepsTheIDAndClearsTheDescription(t *testing.T) {
	anchor := newFakeAnchor(map[string]fakeAnswer{
		"PUT /v1/products/prd_1": {http.StatusOK, `{"id":"prd_1","name":"new"}`},
	})
	state, applyErrors := planAndApply(t, anchor, "anchor_product",
		map[string]tftypes.Value{"id": tfString("prd_1"), "name": tfString("old"), "description": tfString("text")},
		map[string]tftypes.Value{"name": tfString("new")},
	)
	requireNoApplyError(t, applyErrors)
	if got := anchor.requests["PUT /v1/products/prd_1"]["description"]; got != "" {
		t.Errorf("a removed description must send an empty string, got %#v", got)
	}
	if !state["id"].Equal(tfString("prd_1")) {
		t.Errorf("id = %s", state["id"])
	}
}

func TestLicenseUpdatesClearARemovedDescription(t *testing.T) {
	fieldType := licenseFieldObjectType().TerraformType(t.Context())
	fields := tftypes.NewValue(tftypes.Set{ElementType: fieldType}, []tftypes.Value{
		licenseFieldValue(t, "sso_enabled", "BOOLEAN", ""),
	})
	for _, tc := range []struct {
		typeName string
		call     string
		answer   string
		config   map[string]tftypes.Value
	}{
		{
			"anchor_license_schema", "PUT /v1/products/prd_1/licensing/schema",
			`{"id":"lic_1","product_id":"prd_1","fields":[{"name":"sso_enabled","type":"BOOLEAN"}]}`,
			map[string]tftypes.Value{"fields": fields},
		},
		{
			"anchor_license_template", "PUT /v1/products/prd_1/licensing/templates/lic_1",
			`{"id":"lic_1","product_id":"prd_1","name":"pro","status":"ACTIVE","values":{}}`,
			map[string]tftypes.Value{"name": tfString("pro"), "values": tfString(`{}`)},
		},
	} {
		t.Run(tc.typeName, func(t *testing.T) {
			tc.config["product_id"] = tfString("prd_1")
			prior := maps.Clone(tc.config)
			prior["id"] = tfString("lic_1")
			prior["description"] = tfString("text")
			if tc.typeName == "anchor_license_template" {
				prior["archived"] = tftypes.NewValue(tftypes.Bool, false)
			}

			anchor := newFakeAnchor(map[string]fakeAnswer{tc.call: {http.StatusOK, tc.answer}})
			_, applyErrors := planAndApply(t, anchor, tc.typeName, prior, tc.config)
			requireNoApplyError(t, applyErrors)
			if got := anchor.requests[tc.call]["description"]; got != "" {
				t.Errorf("a removed description must send an empty string, got %#v", got)
			}
		})
	}
}

func TestProductRoleWithoutPermissions(t *testing.T) {
	const role = `{"id":"role_1","product_id":"prd_1","name":"viewer","resource_type":"organization","permissions":[]}`
	config := map[string]tftypes.Value{
		"product_id": tfString("prd_1"), "name": tfString("viewer"), "resource_type": tfString("organization"),
	}
	with := func(permissions tftypes.Value) map[string]tftypes.Value {
		values := maps.Clone(config)
		values["permissions"] = permissions
		return values
	}
	answers := map[string]fakeAnswer{
		"POST /v1/products/prd_1/roles":                          {http.StatusCreated, role},
		"PUT /v1/products/prd_1/roles/role_1":                    {http.StatusOK, role},
		"GET /v1/products/prd_1/roles/role_1":                    {http.StatusOK, role},
		"DELETE /v1/products/prd_1/roles/role_1/permissions/a:b": {http.StatusNoContent, ``},
	}
	prior := with(tfStrings("a:b"))
	prior["id"] = tfString("role_1")

	for _, tc := range []struct {
		name          string
		prior, config map[string]tftypes.Value
	}{
		{"created without the attribute", nil, config},
		{"created with an empty set", nil, with(tfStrings())},
		{"attribute removed", prior, config},
		{"set emptied", prior, with(tfStrings())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, applyErrors := planAndApply(t, newFakeAnchor(answers), "anchor_product_role", tc.prior, tc.config)
			requireNoApplyError(t, applyErrors)
		})
	}
}

func TestCreateKeepsAResourceWhoseFollowUpCallFails(t *testing.T) {
	refused := fakeAnswer{http.StatusInternalServerError, `{}`}
	for _, tc := range []struct {
		typeName string
		answers  map[string]fakeAnswer
		config   map[string]tftypes.Value
		undone   string
	}{
		{
			"anchor_license_template",
			map[string]fakeAnswer{
				"POST /v1/products/prd_1/licensing/templates": {
					http.StatusCreated,
					`{"id":"new_1","product_id":"prd_1","name":"pro","status":"ACTIVE","values":{}}`,
				},
				"POST /v1/products/prd_1/licensing/templates/new_1/archive": refused,
			},
			map[string]tftypes.Value{
				"name": tfString("pro"), "values": tfString(`{}`), "archived": tftypes.NewValue(tftypes.Bool, true),
			},
			"archived",
		},
		{
			"anchor_product_resource_type",
			map[string]fakeAnswer{
				"POST /v1/products/prd_1/resource-types": {
					http.StatusCreated,
					`{"id":"new_1","product_id":"prd_1","slug":"folder","name":"Folder","parent_types":["organization"]}`,
				},
				"PATCH /v1/products/prd_1/resource-types/new_1": refused,
			},
			map[string]tftypes.Value{
				"slug": tfString("folder"), "name": tfString("Folder"), "parent_types": tfStrings("organization"),
				"allows_custom_roles": tftypes.NewValue(tftypes.Bool, true),
			},
			"allows_custom_roles",
		},
	} {
		t.Run(tc.typeName, func(t *testing.T) {
			tc.config["product_id"] = tfString("prd_1")
			state, applyErrors := planAndApply(t, newFakeAnchor(tc.answers), tc.typeName, nil, tc.config)
			if !strings.Contains(applyErrors, "failed with status 500") {
				t.Fatalf("expected the follow-up call to fail, got %q", applyErrors)
			}
			if state == nil {
				t.Fatal("the created resource is missing from state")
			}
			if !state["id"].Equal(tfString("new_1")) || !state[tc.undone].Equal(tftypes.NewValue(tftypes.Bool, false)) {
				t.Fatalf("unexpected state: %v", state)
			}
		})
	}
}

func TestProductPermissionImportID(t *testing.T) {
	server, err := providerserver.NewProtocol6WithError(New("test")())()
	if err != nil {
		t.Fatal(err)
	}
	for id, accepted := range map[string]bool{
		"prd_1:flows:read": true,
		"prd_1:admin":      true,
		"prd_1":            false,
		"prd_1: ":          false,
		":flows:read":      false,
	} {
		resp, importErr := server.ImportResourceState(t.Context(), &tfprotov6.ImportResourceStateRequest{
			TypeName: "anchor_product_permission", ID: id,
		})
		if importErr != nil {
			t.Fatal(importErr)
		}
		if got := len(resp.Diagnostics) == 0; got != accepted {
			t.Errorf("import %q accepted = %v, want %v: %s", id, got, accepted, diagnosticText(resp.Diagnostics))
		}
	}
}
