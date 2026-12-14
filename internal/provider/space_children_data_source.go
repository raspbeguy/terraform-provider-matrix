package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

var _ datasource.DataSource = &spaceChildrenDataSource{}
var _ datasource.DataSourceWithConfigure = &spaceChildrenDataSource{}

type spaceChildrenDataSource struct{ client *Client }

type spaceChildrenDataSourceModel struct {
	SpaceID  types.String `tfsdk:"space_id"`
	RoomIDs  types.Set    `tfsdk:"room_ids"`
	Children types.Map    `tfsdk:"children"`
}

// spaceChildEntryModel is one entry of children.
type spaceChildEntryModel struct {
	Via       []string     `tfsdk:"via"`
	Order     types.String `tfsdk:"order"`
	Suggested bool         `tfsdk:"suggested"`
}

var spaceChildEntryType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"via":       types.ListType{ElemType: types.StringType},
	"order":     types.StringType,
	"suggested": types.BoolType,
}}

func NewSpaceChildrenDataSource() datasource.DataSource {
	return &spaceChildrenDataSource{}
}

func (d *spaceChildrenDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_space_children"
}

func (d *spaceChildrenDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Lists the children of a space: the rooms and spaces that its `m.space.child` events name.\n\n" +
			"The list holds the direct children only. A child space is in the list, but its own children are not: to go one level down, read that space with another `matrix_space_children`. The data source does not say whether a child is a room or a space.\n\n" +
			"A child whose `via` is missing or empty is not in the list. The Matrix specification says that clients ignore such a child, and `matrix_space_child` removes a link that way.\n\n" +
			"The data source reads the whole state of the space, which holds one event for each member. A homeserver shows it to an account that is in the space, and to anyone when the space's history visibility is `world_readable`. A refusal or any other failure is an error, not an empty list.\n\n" +
			"A homeserver can answer an account that is no longer joined, for example one that left or was banned, with the state at the time its membership changed. When the account's own membership is not `join`, the data source asks the homeserver whether it shows the current state, with `GET /joined_members`. If the homeserver refuses, the data source reports an error, because the state may not be current.\n\n" +
			"`space_id` must name a space. The ID of a room is an error, because a room has no children.",
		Attributes: map[string]schema.Attribute{
			"space_id": schema.StringAttribute{
				Required:    true,
				Description: "ID of the space, for example `matrix_space.team.id`.",
			},
			"room_ids": schema.SetAttribute{
				ElementType: types.StringType,
				Computed:    true,
				Description: "IDs of the children, rooms and spaces together.",
			},
			"children": schema.MapNestedAttribute{
				Computed:    true,
				Description: "The link to each child, keyed by the child's ID.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"via": schema.ListAttribute{
							ElementType: types.StringType,
							Computed:    true,
							Description: "Servers to join the child through, in the order that the space holds them.",
						},
						"order": schema.StringAttribute{
							Computed:    true,
							Description: "The string that clients sort the children by. Null when the link sets none, or sets one that clients ignore: a value that is not a string, an empty string, a string of more than 50 characters, or one with a character outside the printable ASCII range, from space to `~`.",
						},
						"suggested": schema.BoolAttribute{
							Computed:    true,
							Description: "Whether clients suggest the child to users. False when the link does not set it to true.",
						},
					},
				},
			},
		},
	}
}

func (d *spaceChildrenDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	c, err := clientFromDataSource(req)
	if err != nil {
		resp.Diagnostics.AddError("Provider configuration error", err.Error())
		return
	}
	d.client = c
}

// rawStateEvent keeps the content as bytes, so that one field of the wrong type
// in one event does not fail the whole response.
type rawStateEvent struct {
	Type     string          `json:"type"`
	StateKey *string         `json:"state_key"`
	Content  json.RawMessage `json:"content"`
}

// spaceChildLink keeps each field as bytes for the same reason. The
// specification tells clients to ignore a field of the wrong type, not the
// whole link.
type spaceChildLink struct {
	Via       json.RawMessage `json:"via"`
	Order     json.RawMessage `json:"order"`
	Suggested json.RawMessage `json:"suggested"`
}

// parseSpaceChild returns the link that content describes, and false when
// clients ignore it. A link needs a via that is a non-empty list of strings:
// that is the test Synapse applies in _has_valid_via, and an empty content is
// how matrix_space_child removes a link.
func parseSpaceChild(content json.RawMessage) (spaceChildEntryModel, bool) {
	var link spaceChildLink
	if err := json.Unmarshal(content, &link); err != nil {
		return spaceChildEntryModel{}, false
	}
	// Pointers, because JSON null decodes into a string without an error.
	var via []*string
	if err := json.Unmarshal(link.Via, &via); err != nil || len(via) == 0 {
		return spaceChildEntryModel{}, false
	}
	var entry spaceChildEntryModel
	for _, server := range via {
		if server == nil {
			return spaceChildEntryModel{}, false
		}
		entry.Via = append(entry.Via, *server)
	}
	var order *string
	if json.Unmarshal(link.Order, &order) == nil && order != nil && validSpaceOrder(*order) {
		entry.Order = types.StringValue(*order)
	} else {
		entry.Order = types.StringNull()
	}
	var suggested bool
	entry.Suggested = json.Unmarshal(link.Suggested, &suggested) == nil && suggested
	return entry, true
}

// validSpaceOrder applies the rule of the specification to the order of a space
// child: 1 to 50 characters, each from \x20 to \x7E. Clients treat any other
// order as though the link set none.
func validSpaceOrder(order string) bool {
	if len(order) == 0 || len(order) > 50 {
		return false
	}
	for i := 0; i < len(order); i++ {
		if order[i] < 0x20 || order[i] > 0x7E {
			return false
		}
	}
	return true
}

// listSpaceChildren returns the children of spaceID, keyed by room ID.
//
// It reads the whole state, because no endpoint returns the state events of one
// type. That state also holds m.room.create, which says whether spaceID is a
// space, and the caller's own m.room.member, which stateIsCurrent uses to tell
// whether the state is current.
func listSpaceChildren(ctx context.Context, c *Client, spaceID id.RoomID) (map[string]spaceChildEntryModel, error) {
	var state []rawStateEvent
	_, err := c.MX.MakeRequest(ctx, http.MethodGet, c.MX.BuildClientURL("v3", "rooms", spaceID, "state"), nil, &state)
	if err != nil {
		if forbiddenErr(err) {
			return nil, fmt.Errorf("%w\n\nA homeserver shows the state of a space to an account that is in it, "+
				"and to anyone when the space's history visibility is world_readable. Make %s join the space, "+
				"or remove this data source", err, c.MX.UserID)
		}
		return nil, err
	}

	var (
		createFound bool
		roomType    string
		own         string
		children    = map[string]spaceChildEntryModel{}
	)
	for _, evt := range state {
		if evt.StateKey == nil {
			continue
		}
		switch evt.Type {
		case event.StateCreate.Type:
			if *evt.StateKey != "" {
				continue
			}
			var create struct {
				Type json.RawMessage `json:"type"`
			}
			if err := json.Unmarshal(evt.Content, &create); err != nil {
				return nil, fmt.Errorf("the m.room.create event of %s is not valid: %w", spaceID, err)
			}
			createFound = true
			_ = json.Unmarshal(create.Type, &roomType)
		case event.StateMember.Type:
			if *evt.StateKey != string(c.MX.UserID) {
				continue
			}
			var m membershipOnly
			if err := json.Unmarshal(evt.Content, &m); err != nil {
				return nil, fmt.Errorf("the m.room.member event for %s is not valid: %w", c.MX.UserID, err)
			}
			own = string(m.Membership)
		case event.StateSpaceChild.Type:
			if *evt.StateKey == "" {
				continue
			}
			if entry, ok := parseSpaceChild(evt.Content); ok {
				children[*evt.StateKey] = entry
			}
		}
	}
	current, err := stateIsCurrent(ctx, c, spaceID, own)
	if err != nil {
		return nil, err
	}
	if !current {
		return nil, &notJoinedError{userID: c.MX.UserID, roomID: spaceID, membership: own, what: "state", noun: "space"}
	}
	if !createFound {
		return nil, fmt.Errorf("the state of %s has no m.room.create event", spaceID)
	}
	if roomType != string(event.RoomTypeSpace) {
		return nil, fmt.Errorf("%s is a room, not a space, so it has no children. Use the ID of a space", spaceID)
	}
	return children, nil
}

func (d *spaceChildrenDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var cfg spaceChildrenDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() || d.client == nil {
		return
	}
	spaceID := id.RoomID(cfg.SpaceID.ValueString())
	children, err := listSpaceChildren(ctx, d.client, spaceID)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the children of "+string(spaceID), err.Error())
		return
	}

	roomIDs := make([]string, 0, len(children))
	for roomID := range children {
		roomIDs = append(roomIDs, roomID)
	}
	roomIDsValue, diags := types.SetValueFrom(ctx, types.StringType, roomIDs)
	resp.Diagnostics.Append(diags...)
	childrenValue, diags := types.MapValueFrom(ctx, spaceChildEntryType, children)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	cfg.RoomIDs = roomIDsValue
	cfg.Children = childrenValue
	resp.Diagnostics.Append(resp.State.Set(ctx, &cfg)...)
}
