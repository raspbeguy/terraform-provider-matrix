package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"maunium.net/go/mautrix/id"
)

var _ datasource.DataSource = &roomPowerLevelsDataSource{}
var _ datasource.DataSourceWithConfigure = &roomPowerLevelsDataSource{}

type roomPowerLevelsDataSource struct{ client *Client }

type roomPowerLevelsDataSourceModel struct {
	RoomID        types.String `tfsdk:"room_id"`
	Creators      types.Set    `tfsdk:"creators"`
	Users         types.Map    `tfsdk:"users"`
	UsersDefault  types.Int64  `tfsdk:"users_default"`
	EventsDefault types.Int64  `tfsdk:"events_default"`
	StateDefault  types.Int64  `tfsdk:"state_default"`
	Ban           types.Int64  `tfsdk:"ban"`
	Kick          types.Int64  `tfsdk:"kick"`
	Redact        types.Int64  `tfsdk:"redact"`
	Invite        types.Int64  `tfsdk:"invite"`
	Events        types.Map    `tfsdk:"events"`
	Notifications types.Map    `tfsdk:"notifications"`
}

func NewRoomPowerLevelsDataSource() datasource.DataSource {
	return &roomPowerLevelsDataSource{}
}

func (d *roomPowerLevelsDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_room_power_levels"
}

func (d *roomPowerLevelsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	level := func(desc string) schema.Int64Attribute {
		return schema.Int64Attribute{Computed: true, Description: desc}
	}
	resp.Schema = schema.Schema{
		Description: "Reads the power levels of a room or a space, with the default values of the Matrix specification filled in.\n\n" +
			"A level that `m.room.power_levels` does not set has its default: 0 for `users_default`, `events_default` and `invite`, and 50 for `state_default`, `ban`, `kick`, `redact` and the `room` notification. A room without `m.room.power_levels` gives its creator 100 and every other user 0, with the same defaults for the other levels.\n\n" +
			"In a room of version 12 or later, the creators outrank every level, and they are never in `users`. `creators` lists them. To list the admins of a room, join the two: `setunion(creators, [for user, level in users : user if level >= 100])`.\n\n" +
			"Before room version 10, a level can be a string, such as `\"50\"`. Before room version 6, a level can have a fraction, such as `50.5`. The data source reads both as numbers, and drops the fraction as Synapse does. A room version that the provider does not know gets the rules of the newest version.\n\n" +
			"The data source reads the whole state of the room, because the creators are in `m.room.create`. A homeserver shows it to an account that is in the room, and to anyone when the room's history visibility is `world_readable`. A refusal or any other failure is an error.\n\nA homeserver can answer an account that is no longer joined, for example one that left or was banned, with the state at the time its membership changed. When the account's own membership is not `join`, the data source asks the homeserver whether it shows the current state, with `GET /joined_members`. If the homeserver refuses, the data source reports an error, because the state may not be current.",
		Attributes: map[string]schema.Attribute{
			"room_id": schema.StringAttribute{
				Required:    true,
				Description: "ID of the room or space.",
			},
			"creators": schema.SetAttribute{
				ElementType: types.StringType,
				Computed:    true,
				Description: "The creators of a room of version 12 or later. They outrank every level, and they are not in `users`. Empty for an older room.",
			},
			"users": schema.MapAttribute{
				ElementType: types.Int64Type,
				Computed:    true,
				Description: "Level of each user that the room lists, keyed by user ID. Every other user has `users_default`, except the creators of a room of version 12 or later.",
			},
			"users_default":  level("Level of a user that `users` does not list."),
			"events_default": level("Level needed to send a message event that `events` does not list."),
			"state_default":  level("Level needed to send a state event that `events` does not list."),
			"ban":            level("Level needed to ban a user."),
			"kick":           level("Level needed to kick a user."),
			"redact":         level("Level needed to redact the events of other users."),
			"invite":         level("Level needed to invite a user."),
			"events": schema.MapAttribute{
				ElementType: types.Int64Type,
				Computed:    true,
				Description: "Level needed to send each event type that the room lists, keyed by event type.",
			},
			"notifications": schema.MapAttribute{
				ElementType: types.Int64Type,
				Computed:    true,
				Description: "Level needed to send each kind of notification, keyed by kind. `room` is always there.",
			},
		},
	}
}

func (d *roomPowerLevelsDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	c, err := clientFromDataSource(req)
	if err != nil {
		resp.Diagnostics.AddError("Provider configuration error", err.Error())
		return
	}
	d.client = c
}

func (d *roomPowerLevelsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var cfg roomPowerLevelsDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() || d.client == nil {
		return
	}
	roomID := id.RoomID(cfg.RoomID.ValueString())
	state, err := readRoomState(ctx, d.client, roomID, "room")
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the power levels of "+string(roomID), err.Error())
		return
	}
	pl, err := computePowerLevels(state, roomID)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the power levels of "+string(roomID), err.Error())
		return
	}

	creators, diags := types.SetValueFrom(ctx, types.StringType, pl.Creators)
	resp.Diagnostics.Append(diags...)
	users, diags := types.MapValueFrom(ctx, types.Int64Type, pl.Users)
	resp.Diagnostics.Append(diags...)
	events, diags := types.MapValueFrom(ctx, types.Int64Type, pl.Events)
	resp.Diagnostics.Append(diags...)
	notifications, diags := types.MapValueFrom(ctx, types.Int64Type, pl.Notifications)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	cfg.Creators = creators
	cfg.Users = users
	cfg.Events = events
	cfg.Notifications = notifications
	cfg.UsersDefault = types.Int64Value(pl.UsersDefault)
	cfg.EventsDefault = types.Int64Value(pl.EventsDefault)
	cfg.StateDefault = types.Int64Value(pl.StateDefault)
	cfg.Ban = types.Int64Value(pl.Ban)
	cfg.Kick = types.Int64Value(pl.Kick)
	cfg.Redact = types.Int64Value(pl.Redact)
	cfg.Invite = types.Int64Value(pl.Invite)
	resp.Diagnostics.Append(resp.State.Set(ctx, &cfg)...)
}
