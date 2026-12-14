package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var _ datasource.DataSource = &joinedRoomsDataSource{}
var _ datasource.DataSourceWithConfigure = &joinedRoomsDataSource{}

type joinedRoomsDataSource struct{ client *Client }

type joinedRoomsDataSourceModel struct {
	RoomIDs types.Set `tfsdk:"room_ids"`
}

func NewJoinedRoomsDataSource() datasource.DataSource {
	return &joinedRoomsDataSource{}
}

func (d *joinedRoomsDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_joined_rooms"
}

func (d *joinedRoomsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Lists the rooms and spaces that the account of the provider has joined, from `GET /joined_rooms`.\n\n" +
			"A space is a room, so the list holds both. A room where the account is only invited, or where it knocked, is not in the list.\n\n" +
			"Use it in a `check` block to find rooms that the account is in but Terraform does not manage. In a `check` block, an error from the data source is a warning, so the plan continues. A failure is an error, not an empty list, because an empty list would make such a check pass. An answer without the `joined_rooms` list is a failure too.",
		Attributes: map[string]schema.Attribute{
			"room_ids": schema.SetAttribute{
				ElementType: types.StringType,
				Computed:    true,
				Description: "IDs of the rooms and spaces that the account has joined.",
			},
		},
	}
}

func (d *joinedRoomsDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	c, err := clientFromDataSource(req)
	if err != nil {
		resp.Diagnostics.AddError("Provider configuration error", err.Error())
		return
	}
	d.client = c
}

func (d *joinedRoomsDataSource) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	if d.client == nil {
		return
	}
	joined, err := d.client.MX.JoinedRooms(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Failed to list the joined rooms", err.Error())
		return
	}
	// The specification requires joined_rooms. An answer without it is not an
	// account in no room, and an empty list would make a check pass.
	if joined == nil || joined.JoinedRooms == nil {
		resp.Diagnostics.AddError("Failed to list the joined rooms",
			"The homeserver answered GET /joined_rooms without a joined_rooms list. "+
				"A proxy in front of the homeserver can cause this.")
		return
	}
	roomIDs := make([]string, 0, len(joined.JoinedRooms))
	for _, roomID := range joined.JoinedRooms {
		roomIDs = append(roomIDs, string(roomID))
	}
	value, diags := types.SetValueFrom(ctx, types.StringType, roomIDs)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &joinedRoomsDataSourceModel{RoomIDs: value})...)
}
