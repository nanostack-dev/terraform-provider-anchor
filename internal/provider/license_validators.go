package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"

	nanoclient "github.com/nanostack-dev/anchor/clients/go"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

var (
	_ validator.String  = (*oneOfValidator)(nil)
	_ validator.Object  = (*nonEmptyObjectValidator)(nil)
	_ planmodifier.Bool = (*preventUnarchiveModifier)(nil)
)

// licenseFieldTypeNames lists the license field types the Anchor contract declares.
func licenseFieldTypeNames() []string {
	return []string{
		string(nanoclient.LicenseFieldTypeBOOLEAN),
		string(nanoclient.LicenseFieldTypeENUM),
		string(nanoclient.LicenseFieldTypeLIMIT),
		string(nanoclient.LicenseFieldTypeNUMBER),
		string(nanoclient.LicenseFieldTypeSTRING),
	}
}

func licenseUsageShapeNames() []string {
	return []string{
		string(nanoclient.GAUGE),
		string(nanoclient.WINDOWEDCOUNTER),
	}
}

// oneOfValidator refuses a string outside names, under the given error summary.
type oneOfValidator struct {
	summary string
	names   []string
}

func (v oneOfValidator) Description(_ context.Context) string {
	return "value must be one of: " + strings.Join(v.names, ", ")
}

func (v oneOfValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v oneOfValidator) ValidateString(
	_ context.Context,
	req validator.StringRequest,
	resp *validator.StringResponse,
) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() || slices.Contains(v.names, req.ConfigValue.ValueString()) {
		return
	}

	resp.Diagnostics.AddAttributeError(
		req.Path,
		v.summary,
		fmt.Sprintf("Expected one of %s, got: %q.", strings.Join(v.names, ", "), req.ConfigValue.ValueString()),
	)
}

// nonEmptyObjectValidator refuses an object whose every attribute is null.
//
// An empty rules object and an absent one mean the same thing to Anchor, which returns
// neither. Refusing the empty form keeps the configuration and the API response in step,
// so a plan does not report drift that no write can settle.
type nonEmptyObjectValidator struct {
	message string
}

func (v nonEmptyObjectValidator) Description(_ context.Context) string {
	return "object must set at least one attribute"
}

func (v nonEmptyObjectValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v nonEmptyObjectValidator) ValidateObject(
	_ context.Context,
	req validator.ObjectRequest,
	resp *validator.ObjectResponse,
) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}

	for _, attribute := range req.ConfigValue.Attributes() {
		if !attribute.IsNull() {
			return
		}
	}

	resp.Diagnostics.AddAttributeError(req.Path, "Empty Object", v.message)
}

// preventUnarchiveModifier refuses a plan that would move a license
// template's archived attribute from true back to false.
//
// Anchor has no route back from archived, so this is not a value the API
// could ever satisfy — refusing it at plan time, rather than letting the
// apply fail against the API, is the same guarantee stringplanmodifier.
// RequiresReplace gives for an immutable field, except there is no
// replacement that would help: recreating the resource would create a new
// template, not un-archive the old one, and that is not what a caller
// setting archived back to false means.
type preventUnarchiveModifier struct{}

func (m preventUnarchiveModifier) Description(_ context.Context) string {
	return "refuses a plan that would move archived from true back to false"
}

func (m preventUnarchiveModifier) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (m preventUnarchiveModifier) PlanModifyBool(
	_ context.Context,
	req planmodifier.BoolRequest,
	resp *planmodifier.BoolResponse,
) {
	// Nothing to compare against on create, and an unknown plan value cannot be
	// judged either way.
	if req.StateValue.IsNull() || req.StateValue.IsUnknown() || req.PlanValue.IsUnknown() {
		return
	}

	wasArchived := req.StateValue.ValueBool()
	staysArchived := req.PlanValue.ValueBool()
	if !wasArchived || staysArchived {
		return
	}

	resp.Diagnostics.AddAttributeError(
		req.Path,
		"Cannot Un-Archive a License Template",
		"This template is archived, and Anchor has no route back from archived. "+
			"Set archived back to true to match reality, or remove this resource "+
			"from state with 'terraform state rm' if you no longer want Terraform "+
			"to track it.",
	)
}
