package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/frontegg/terraform-provider-agenco/internal/client"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.Resource                = &ToolsImportResource{}
	_ resource.ResourceWithImportState = &ToolsImportResource{}
	_ resource.ResourceWithModifyPlan  = &ToolsImportResource{}
)

// schemaTypes are the schema formats the API can import tools from.
var schemaTypes = []string{"openapi", "graphql"}

func NewToolsImportResource() resource.Resource {
	return &ToolsImportResource{}
}

// ToolsImportResource imports tools into a source from an OpenAPI or GraphQL document.
type ToolsImportResource struct {
	client *client.Client
}

// ToolsImportResourceModel is the Terraform state for a tools import.
type ToolsImportResourceModel struct {
	ID            types.String `tfsdk:"id"`
	ApplicationID types.String `tfsdk:"application_id"`
	SourceID      types.String `tfsdk:"source_id"`
	SchemaFile    types.String `tfsdk:"schema_file"`
	SchemaType    types.String `tfsdk:"schema_type"`
	SchemaHash    types.String `tfsdk:"schema_hash"`
	ToolsCount    types.Int64  `tfsdk:"tools_count"`
	Prune         types.Bool   `tfsdk:"prune"`
	PrunedCount   types.Int64  `tfsdk:"pruned_count"`
}

func (r *ToolsImportResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_tools_import"
}

func (r *ToolsImportResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Imports tools into an MCP source from an OpenAPI or GraphQL document. Tools new to the " +
			"source are activated; tools it already has keep their active status. The import is re-run " +
			"whenever the file contents change, and deletes nothing unless prune is true. It fails rather " +
			"than take over a tool name that a tool outside this source already holds. Destroying the " +
			"resource deletes every tool of this source and none of the application's other sources.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description: "Synthetic ID, formed as application_id/source_id.",
				Computed:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"application_id": schema.StringAttribute{
				Description: "Application the tools are imported into.",
				Required:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"source_id": schema.StringAttribute{
				Description: "Source the imported tools are attached to.",
				Required:    true,
				// An empty ID would drop the source filter, so prune and destroy would reach
				// every tool of the application.
				Validators: []validator.String{
					stringvalidator.LengthAtLeast(1),
				},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"schema_file": schema.StringAttribute{
				Description: "Path to the OpenAPI or GraphQL document to import. A file that does not exist " +
					"yet when Terraform plans is imported during the apply.",
				Required: true,
			},
			"schema_type": schema.StringAttribute{
				Description: fmt.Sprintf("Format of the document. One of: %v.", schemaTypes),
				Required:    true,
				Validators: []validator.String{
					stringvalidator.OneOf(schemaTypes...),
				},
			},
			"schema_hash": schema.StringAttribute{
				Description: "SHA-256 of the imported document, used to detect content changes.",
				Computed:    true,
			},
			"tools_count": schema.Int64Attribute{
				Description: "Number of tools written by the last import.",
				Computed:    true,
			},
			"prune": schema.BoolAttribute{
				Description: "After each import, delete the source's tools that are not in the document. " +
					"Leave false when a source holds tools from several documents. The import fails if " +
					"the document yields no tools. Defaults to false.",
				Optional: true,
				Computed: true,
				// A schema default rather than one applied only on create: removing the attribute
				// must turn pruning off again.
				Default: booldefault.StaticBool(false),
			},
			"pruned_count": schema.Int64Attribute{
				Description: "Number of tools deleted by the last import; 0 when prune is false.",
				Computed:    true,
			},
		},
	}
}

func (r *ToolsImportResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.client = configureClient(req.ProviderData, &resp.Diagnostics)
}

func (r *ToolsImportResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan ToolsImportResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	r.runImport(ctx, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// ModifyPlan hashes the document into the plan. Editing the file leaves the configuration
// untouched, so this is what makes Terraform see a change and re-run the import.
func (r *ToolsImportResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return // destroy
	}

	var schemaFile, stateHash types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("schema_file"), &schemaFile)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("schema_hash"), &stateHash)...)
	// The path can come from another resource and not be known until apply.
	if resp.Diagnostics.HasError() || schemaFile.IsUnknown() {
		return
	}

	// A missing file may be written by another resource during this apply. Its hash is not known
	// until then, so the import is planned.
	hash := types.StringUnknown()
	contents, err := os.ReadFile(schemaFile.ValueString())
	switch {
	case err == nil:
		hash = types.StringValue(hashContents(contents))
	case !errors.Is(err, fs.ErrNotExist):
		resp.Diagnostics.AddAttributeError(
			path.Root("schema_file"),
			"Unable to read schema file",
			fmt.Sprintf("%s: %s", schemaFile.ValueString(), err.Error()),
		)
		return
	}

	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("schema_hash"), hash)...)
	// The framework only marks the counts unknown when the configuration changed, and a
	// re-import triggered by the file alone can change them too.
	if !hash.Equal(stateHash) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("tools_count"), types.Int64Unknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("pruned_count"), types.Int64Unknown())...)
	}
}

// Read makes no API call: nothing records which document produced a tool. schema_hash stays the
// hash of the document last imported, which is what ModifyPlan compares the file against.
func (r *ToolsImportResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state ToolsImportResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// State written by 1.0.x has neither attribute. Filling in the defaults keeps the upgrade
	// itself from planning an update.
	if state.Prune.IsNull() {
		state.Prune = types.BoolValue(false)
		state.PrunedCount = types.Int64Value(0)
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *ToolsImportResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan ToolsImportResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	r.runImport(ctx, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *ToolsImportResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state ToolsImportResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	err := r.client.DeleteSourceTools(ctx, state.ApplicationID.ValueString(), state.SourceID.ValueString())
	if err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Unable to delete imported tools", err.Error())
	}
}

// ImportState accepts "application_id/source_id" and adopts an import that already happened,
// without calling the API. schema_file and schema_type cannot be recovered — the API stores no
// record of which document produced a tool — so they must be present in configuration, and
// schema_hash stays unset until the next apply re-runs the import.
func (r *ToolsImportResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	segments, err := splitImportID(req.ID, 2)
	if err != nil {
		resp.Diagnostics.AddError(
			"Invalid import ID",
			fmt.Sprintf("Expected \"application_id/source_id\": %s", err.Error()),
		)
		return
	}

	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("application_id"), segments[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("source_id"), segments[1])...)

	resp.Diagnostics.AddWarning(
		"Imported tools_import will re-run on the next apply",
		"schema_file and schema_type are not recoverable from the API, so schema_hash could not be "+
			"restored. Add both to your configuration; the next apply re-imports the document and "+
			"upserts the tools. That rewrites tool definitions for this source and keeps each tool's "+
			"active status; it creates the tools the document has and the source lacks, and deletes "+
			"nothing unless prune is true.",
	)
}

func (r *ToolsImportResource) runImport(ctx context.Context, plan *ToolsImportResourceModel, diagnostics *diag.Diagnostics) {
	schemaPath := plan.SchemaFile.ValueString()
	contents, err := os.ReadFile(schemaPath)
	if err != nil {
		diagnostics.AddError(
			"Unable to read schema file",
			fmt.Sprintf("%s: %s", schemaPath, err.Error()),
		)
		return
	}

	// The file can be rewritten between plan and apply; importing it then would send a document
	// nobody planned and contradict the planned hash.
	hash := hashContents(contents)
	if !plan.SchemaHash.IsUnknown() && plan.SchemaHash.ValueString() != hash {
		diagnostics.AddError(
			"Schema file changed after planning",
			fmt.Sprintf("%s no longer matches the planned schema_hash. Run plan again.", schemaPath),
		)
		return
	}

	count, pruned, err := r.client.ImportAndUpsertTools(
		ctx,
		plan.ApplicationID.ValueString(),
		plan.SourceID.ValueString(),
		plan.SchemaType.ValueString(),
		contents,
		filepath.Base(schemaPath),
		plan.Prune.ValueBool(),
	)
	if err != nil {
		diagnostics.AddError("Unable to import tools", err.Error())
		return
	}

	plan.ID = types.StringValue(fmt.Sprintf("%s/%s", plan.ApplicationID.ValueString(), plan.SourceID.ValueString()))
	plan.SchemaHash = types.StringValue(hash)
	plan.ToolsCount = types.Int64Value(int64(count))
	plan.PrunedCount = types.Int64Value(int64(pruned))
}

func hashContents(contents []byte) string {
	sum := sha256.Sum256(contents)
	return hex.EncodeToString(sum[:])
}
