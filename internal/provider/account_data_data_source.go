package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"maunium.net/go/mautrix/id"
)

var _ datasource.DataSource = &accountDataDataSource{}
var _ datasource.DataSourceWithConfigure = &accountDataDataSource{}

type accountDataDataSource struct{ client *Client }

type accountDataDataSourceModel struct {
	RoomID      types.String `tfsdk:"room_id"`
	EventType   types.String `tfsdk:"event_type"`
	ContentJSON types.String `tfsdk:"content_json"`
}

func NewAccountDataDataSource() datasource.DataSource {
	return &accountDataDataSource{}
}

func (d *accountDataDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_account_data"
}

func (d *accountDataDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Reads one entry of the account data of the account that the provider uses. Without `room_id`, the entry is global. With `room_id`, it is the entry of that room or space.\n\n" +
			"For example, `m.direct` maps each user to the direct chats that the account has with that user.\n\n" +
			"`content_json` is null when the account has no entry of this type, and when the entry is an empty object, which is how `matrix_account_data` removes one. Any other failure is an error.",
		Attributes: map[string]schema.Attribute{
			"room_id": schema.StringAttribute{
				Optional:    true,
				Validators:  []validator.String{roomIDValidator{}},
				Description: "ID of the room or space that the entry belongs to. Leave it out for global account data.",
			},
			"event_type": schema.StringAttribute{
				Required:    true,
				Description: "Type of the entry, for example `m.direct`.",
			},
			"content_json": schema.StringAttribute{
				Computed:    true,
				Description: "Content of the entry, as JSON with sorted keys. Use `jsondecode` to read it. Null when there is no entry.",
			},
		},
	}
}

func (d *accountDataDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	c, err := clientFromDataSource(req)
	if err != nil {
		resp.Diagnostics.AddError("Provider configuration error", err.Error())
		return
	}
	d.client = c
}

func (d *accountDataDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var cfg accountDataDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() || d.client == nil {
		return
	}
	evtType := cfg.EventType.ValueString()
	content, found, err := readAccountData(ctx, d.client, id.RoomID(cfg.RoomID.ValueString()), evtType)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the account data "+evtType, err.Error())
		return
	}
	cfg.ContentJSON = types.StringNull()
	if found {
		cfg.ContentJSON = types.StringValue(content)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &cfg)...)
}
