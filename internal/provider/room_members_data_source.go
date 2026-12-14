package provider

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

var _ datasource.DataSource = &roomMembersDataSource{}
var _ datasource.DataSourceWithConfigure = &roomMembersDataSource{}

type roomMembersDataSource struct{ client *Client }

type roomMembersDataSourceModel struct {
	RoomID  types.String `tfsdk:"room_id"`
	Members types.Map    `tfsdk:"members"`
	Joined  types.Set    `tfsdk:"joined"`
}

func NewRoomMembersDataSource() datasource.DataSource {
	return &roomMembersDataSource{}
}

func (d *roomMembersDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_room_members"
}

func (d *roomMembersDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Lists the members of a room or a space.\n\n" +
			"A space is a room, so `room_id` accepts the ID of either. The list holds only the members of the room or space that `room_id` names. The members of a space are not the members of its child rooms: to know who is in a child room, read that room.\n\n" +
			"A homeserver shows the members to an account that is in the room, and to anyone when the room's history visibility is `world_readable`. A refusal or any other failure is an error, not an empty list. An empty list says that nobody is in the room, and a check that compares it with a list of allowed users would then pass.\n\n" +
			"A homeserver can answer an account that is no longer joined, for example one that left or was banned, with the members at the time its membership changed. When the account's own membership is not `join`, the data source asks the homeserver whether it shows the current members, with `GET /joined_members`. If the homeserver refuses, the data source reports an error, because the list may not be current.\n\n" +
			"Use it in a `check` block to find users that are in a room but must not be there. In a `check` block, an error from the data source is a warning, so the plan continues. The account that the provider uses is in the list too when it is in the room, so such a check must allow it: `data.matrix_whoami` gives its ID.",
		Attributes: map[string]schema.Attribute{
			"room_id": schema.StringAttribute{
				Required:    true,
				Description: "ID of the room or space, for example `matrix_room.ops.id` or `matrix_space.team.id`.",
			},
			"members": schema.MapAttribute{
				ElementType: types.StringType,
				Computed:    true,
				Description: "Membership of each user, keyed by user ID: `join`, `invite`, `knock` or `ban`. A user whose membership is `leave` is not in the map.",
			},
			"joined": schema.SetAttribute{
				ElementType: types.StringType,
				Computed:    true,
				Description: "IDs of the users whose membership is `join`.",
			},
		},
	}
}

func (d *roomMembersDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	c, err := clientFromDataSource(req)
	if err != nil {
		resp.Diagnostics.AddError("Provider configuration error", err.Error())
		return
	}
	d.client = c
}

// listMembers returns the membership of each user in roomID, keyed by user ID,
// without the users whose membership is leave.
//
// It asks for every membership, leave included, and drops leave itself. A
// not_membership=leave filter would also drop the caller's own leave, which is
// what stateIsCurrent needs to tell whether the list is current.
func listMembers(ctx context.Context, c *Client, roomID id.RoomID) (map[string]string, error) {
	resp, err := c.MX.Members(ctx, roomID)
	if err != nil {
		if forbiddenErr(err) {
			return nil, fmt.Errorf("%w\n\nA homeserver shows the members of a room to an account that is in it, "+
				"and to anyone when the room's history visibility is world_readable. Make %s join the room, "+
				"or remove this data source", err, c.MX.UserID)
		}
		return nil, err
	}

	var own string
	members := make(map[string]string, len(resp.Chunk))
	for _, evt := range resp.Chunk {
		if evt.Type.Type != event.StateMember.Type || evt.StateKey == nil {
			continue
		}
		// Parsed here rather than through evt.Content.AsMember: mautrix discards
		// the parse error, and AsMember then returns an empty membership.
		var m membershipOnly
		if err := json.Unmarshal(evt.Content.VeryRaw, &m); err != nil {
			return nil, fmt.Errorf("the m.room.member event for %s is not valid: %w", *evt.StateKey, err)
		}
		if *evt.StateKey == string(c.MX.UserID) {
			own = string(m.Membership)
		}
		if m.Membership != event.MembershipLeave {
			members[*evt.StateKey] = string(m.Membership)
		}
	}
	current, err := stateIsCurrent(ctx, c, roomID, own)
	if err != nil {
		return nil, err
	}
	if !current {
		return nil, &notJoinedError{userID: c.MX.UserID, roomID: roomID, membership: own, what: "members", noun: "room"}
	}
	return members, nil
}

func (d *roomMembersDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var cfg roomMembersDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() || d.client == nil {
		return
	}
	roomID := id.RoomID(cfg.RoomID.ValueString())
	members, err := listMembers(ctx, d.client, roomID)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the members of "+string(roomID), err.Error())
		return
	}

	joined := make([]string, 0, len(members))
	for user, membership := range members {
		if membership == string(event.MembershipJoin) {
			joined = append(joined, user)
		}
	}
	membersValue, diags := types.MapValueFrom(ctx, types.StringType, members)
	resp.Diagnostics.Append(diags...)
	joinedValue, diags := types.SetValueFrom(ctx, types.StringType, joined)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	cfg.Members = membersValue
	cfg.Joined = joinedValue
	resp.Diagnostics.Append(resp.State.Set(ctx, &cfg)...)
}
