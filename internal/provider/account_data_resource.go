package provider

import (
	"context"
	"encoding/json"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"maunium.net/go/mautrix/id"
)

var (
	_ resource.Resource                = &accountDataResource{}
	_ resource.ResourceWithConfigure   = &accountDataResource{}
	_ resource.ResourceWithImportState = &accountDataResource{}
)

type accountDataResource struct{ client *Client }

type accountDataModel struct {
	ID          types.String `tfsdk:"id"`
	RoomID      types.String `tfsdk:"room_id"`
	EventType   types.String `tfsdk:"event_type"`
	ContentJSON types.String `tfsdk:"content_json"`
}

func NewAccountDataResource() resource.Resource { return &accountDataResource{} }

func (r *accountDataResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_account_data"
}

func (r *accountDataResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	forceNew := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		Description: "Manages one entry of the account data of the account that the provider uses. Account data is a JSON object that the homeserver keeps for the account, under an event type. Only the account can read it. Without `room_id`, the entry is global. With `room_id`, the entry belongs to that room or space, and it is still private to the account.\n\n" +
			"Clients and bots keep settings there. For example, `m.direct` lists the direct chats of the account, `m.ignored_user_list` makes the homeserver hide the events of some users, and a bot can keep its configuration under a type of its own, such as `com.example.bot.config`.\n\n" +
			"Creating the resource over an entry that the account already holds, with other content, is an error. Creating would replace that entry, for example a list of ignored users that a client wrote. Import the entry first: the plan then shows the change. An entry with the same content is adopted.\n\n" +
			"The homeserver manages `m.fully_read` and `m.push_rules` itself, and the Matrix specification tells it to refuse a client that sets them. This resource refuses them at plan time. It also refuses the types that hold the secrets of end-to-end encryption: `m.secret_storage.*`, `m.cross_signing.*` and `m.megolm_backup.v1`. The Terraform state would hold them, and destroy would erase them for good.\n\n" +
			"The specification has no way to delete account data, so destroy writes an empty object. The provider reads an empty object as no entry, so `content_json` must hold at least one key. When an entry moves to another resource address in the same apply, destroy does not erase what the new address wrote. Use a `moved` block to rename a resource all the same. Without one, a rename that also changes the content fails: the creation finds the old content and refuses.\n\n" +
			"`content_json` shows in plans. If it holds a secret, such as a token, wrap its value in `sensitive()`.\n\n" +
			"Declare each entry in one resource only. Two resources that write the same entry change it in turn at each apply, and the plan never settles.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "The event type for global account data, and `<room_id>|<event_type>` for the account data of a room.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"room_id": schema.StringAttribute{
				Optional:      true,
				PlanModifiers: forceNew,
				Validators:    []validator.String{roomIDValidator{}},
				Description:   "ID of the room or space that the entry belongs to. Leave it out for global account data.",
			},
			"event_type": schema.StringAttribute{
				Required:      true,
				PlanModifiers: forceNew,
				Validators:    []validator.String{accountDataTypeValidator{}},
				Description:   "Type of the entry, for example `m.direct` or `com.example.bot.config`.",
			},
			"content_json": schema.StringAttribute{
				Required:      true,
				PlanModifiers: []planmodifier.String{jsonSemanticEqualityModifier{}},
				Validators:    []validator.String{accountDataContentValidator{}},
				Description:   "Content of the entry, as a JSON object with at least one key. Use `jsonencode`. Compared semantically, so whitespace and key order do not show as a change.",
			},
		},
	}
}

func (r *accountDataResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	c, err := clientFromResource(req)
	if err != nil {
		resp.Diagnostics.AddError("Provider configuration error", err.Error())
		return
	}
	r.client = c
}

func (m *accountDataModel) roomID() id.RoomID { return id.RoomID(m.RoomID.ValueString()) }

// write sets the entry of m. The caller holds lockAccountData.
func (r *accountDataResource) write(ctx context.Context, m *accountDataModel) error {
	evtType := m.EventType.ValueString()
	if err := writeAccountData(ctx, r.client, m.roomID(), evtType, json.RawMessage(m.ContentJSON.ValueString())); err != nil {
		return err
	}
	rememberAccountDataWrite(r.client, m.roomID(), evtType)
	return nil
}

func (r *accountDataResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan accountDataModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	defer lockAccountData(r.client)()
	if err := checkNoOtherEntry(ctx, r.client, plan.roomID(), plan.EventType.ValueString(), plan.ContentJSON.ValueString()); err != nil {
		resp.Diagnostics.AddError("Refusing to replace existing account data", err.Error())
		return
	}
	if err := r.write(ctx, &plan); err != nil {
		resp.Diagnostics.AddError("Failed to set account data", err.Error())
		return
	}
	plan.ID = types.StringValue(accountDataID(plan.roomID(), plan.EventType.ValueString()))
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *accountDataResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state accountDataModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	content, found, err := readAccountData(ctx, r.client, state.roomID(), state.EventType.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to read account data", err.Error())
		return
	}
	if !found {
		// No entry, or an empty object: someone removed it.
		resp.State.RemoveResource(ctx)
		return
	}
	state.ContentJSON = types.StringValue(content)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *accountDataResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, prior accountDataModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.ID = prior.ID
	unlock := lockAccountData(r.client)
	err := r.write(ctx, &plan)
	unlock()
	if err != nil {
		resp.Diagnostics.AddError("Failed to update account data", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete writes an empty object, because the specification has no way to
// delete account data.
func (r *accountDataResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state accountDataModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	evtType := state.EventType.ValueString()
	// The validator refuses such a type in a configuration. This guards one
	// that reached the state another way.
	if encryptionAccountData(evtType) {
		resp.Diagnostics.AddError("Refusing to clear "+evtType, encryptionAccountDataWhy+
			"\n\nUse `terraform state rm` to drop the resource without touching the homeserver.")
		return
	}
	defer lockAccountData(r.client)()
	// Another address of this apply wrote the entry.
	if accountDataWrittenHere(r.client, state.roomID(), evtType) {
		return
	}
	err := writeAccountData(ctx, r.client, state.roomID(), evtType, json.RawMessage(`{}`))
	failedDestroy(&resp.Diagnostics, "Failed to clear account data", err)
}

func (r *accountDataResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	roomID, evtType := parseAccountDataID(req.ID)
	if evtType == "" {
		resp.Diagnostics.AddError("Invalid import ID", "Expected <event_type> for global account data, or <room_id>|<event_type> for the account data of a room.")
		return
	}
	if roomID != "" {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("room_id"), string(roomID))...)
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("event_type"), evtType)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), accountDataID(roomID, evtType))...)
}
