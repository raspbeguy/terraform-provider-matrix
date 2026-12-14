package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

var _ datasource.DataSource = &spaceParentsDataSource{}
var _ datasource.DataSourceWithConfigure = &spaceParentsDataSource{}

type spaceParentsDataSource struct{ client *Client }

type spaceParentsDataSourceModel struct {
	RoomID            types.String `tfsdk:"room_id"`
	RoomIDs           types.Set    `tfsdk:"room_ids"`
	Parents           types.Map    `tfsdk:"parents"`
	UnverifiedRoomIDs types.Set    `tfsdk:"unverified_room_ids"`
}

// spaceParentEntryModel is one entry of parents.
type spaceParentEntryModel struct {
	Via       []string `tfsdk:"via"`
	Canonical bool     `tfsdk:"canonical"`
}

var spaceParentEntryType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"via":       types.ListType{ElemType: types.StringType},
	"canonical": types.BoolType,
}}

func NewSpaceParentsDataSource() datasource.DataSource {
	return &spaceParentsDataSource{}
}

func (d *spaceParentsDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_space_parents"
}

func (d *spaceParentsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Lists the spaces that a room or a space names as its parents, in its `m.space.parent` events.\n\n" +
			"A link needs a `via` that is a non-empty list of strings, like a link in `matrix_space_children`. A link without one is not in the list.\n\n" +
			"Any admin of a room can name a parent, so the Matrix specification tells clients to ignore a parent link unless one of these is true: the parent space lists the room as a child, or the sender of the link is joined to the parent space and may add children to it. The data source reads each parent space to check it, and leaves out a link that fails both tests.\n\n" +
			"The specification also tells clients to ignore a link when they cannot read the parent space. The account cannot read it when it is not in the space and the space is not `world_readable`, or when the homeserver does not confirm that it shows the current state of the space. Such a link is not in `room_ids` or `parents`: its parent is in `unverified_room_ids`.\n\n" +
			"The data source reads the whole state of the room, then the whole state of each parent space. A refusal or any other failure to read the room is an error, not an empty list. A homeserver can answer an account that is no longer joined to the room with the state at the time its membership changed. When the account's own membership is not `join`, the data source asks the homeserver whether it shows the current state, with `GET /joined_members`. If the homeserver refuses, the data source reports an error.",
		Attributes: map[string]schema.Attribute{
			"room_id": schema.StringAttribute{
				Required:    true,
				Description: "ID of the room or space.",
			},
			"room_ids": schema.SetAttribute{
				ElementType: types.StringType,
				Computed:    true,
				Description: "IDs of the parent spaces whose link passed the test of the specification.",
			},
			"unverified_room_ids": schema.SetAttribute{
				ElementType: types.StringType,
				Computed:    true,
				Description: "IDs of the parent spaces that the account cannot read, so the data source cannot check their link.",
			},
			"parents": schema.MapNestedAttribute{
				Computed:    true,
				Description: "The link to each parent space, keyed by the parent's ID.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"via": schema.ListAttribute{
							ElementType: types.StringType,
							Computed:    true,
							Description: "Servers to join the parent through, in the order that the room holds them.",
						},
						"canonical": schema.BoolAttribute{
							Computed:    true,
							Description: "Whether the room names this parent as its main one. False when the link does not set it to true.",
						},
					},
				},
			},
		},
	}
}

func (d *spaceParentsDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	c, err := clientFromDataSource(req)
	if err != nil {
		resp.Diagnostics.AddError("Provider configuration error", err.Error())
		return
	}
	d.client = c
}

// parentLink is the result of the test of the specification on a parent link.
type parentLink int

const (
	parentConfirmed  parentLink = iota // The link passed.
	parentRejected                     // The link failed: clients ignore it.
	parentUnverified                   // The account cannot read the parent: clients ignore the link too.
)

// checkSpaceParent applies the test of the specification to a parent link that
// sender put in roomID. The link passes when parentID lists roomID as a child,
// or when sender is joined to parentID and may send m.space.child there.
//
// The link is unverified when the account cannot read parentID, when the
// homeserver does not confirm that it shows the current state of parentID, or
// when the power levels of parentID cannot be read. parentID is a room that the
// owner of roomID may not control, so none of these fail the data source.
func checkSpaceParent(ctx context.Context, c *Client, roomID, parentID id.RoomID, sender string) (parentLink, error) {
	parent, err := readRoomState(ctx, c, parentID, "space")
	if err != nil {
		var notJoined *notJoinedError
		if forbiddenErr(err) || notFoundErr(err) || errors.As(err, &notJoined) {
			return parentUnverified, nil
		}
		return parentUnverified, fmt.Errorf("could not read the parent space %s: %w", parentID, err)
	}
	if child := parent.get(event.StateSpaceChild.Type, string(roomID)); child != nil {
		var link struct {
			Via json.RawMessage `json:"via"`
		}
		if json.Unmarshal(child.Content, &link) == nil {
			if _, ok := parseVia(link.Via); ok {
				return parentConfirmed, nil
			}
		}
	}
	// The specification: a sender that left the parent, or that someone
	// removed, no longer makes the link valid.
	if membershipIn(parent, sender) != string(event.MembershipJoin) {
		return parentRejected, nil
	}
	pl, err := computePowerLevels(parent, parentID)
	if err != nil {
		return parentUnverified, nil
	}
	if pl.maySendState(sender, event.StateSpaceChild.Type) {
		return parentConfirmed, nil
	}
	return parentRejected, nil
}

// listSpaceParents returns the parent links of roomID that pass the test of the
// specification, keyed by parent ID, and the IDs of the parents that the
// account cannot read.
func listSpaceParents(ctx context.Context, c *Client, roomID id.RoomID) (map[string]spaceParentEntryModel, []string, error) {
	state, err := readRoomState(ctx, c, roomID, "room")
	if err != nil {
		return nil, nil, err
	}
	parents := map[string]spaceParentEntryModel{}
	unverified := []string{}
	for _, evt := range state.ofType(event.StateSpaceParent.Type) {
		if *evt.StateKey == "" {
			continue
		}
		var link struct {
			Via       json.RawMessage `json:"via"`
			Canonical json.RawMessage `json:"canonical"`
		}
		if json.Unmarshal(evt.Content, &link) != nil {
			continue
		}
		via, ok := parseVia(link.Via)
		if !ok {
			continue
		}
		parentID := id.RoomID(*evt.StateKey)
		result, err := checkSpaceParent(ctx, c, roomID, parentID, evt.Sender)
		if err != nil {
			return nil, nil, err
		}
		switch result {
		case parentConfirmed:
			parents[string(parentID)] = spaceParentEntryModel{Via: via, Canonical: jsonTrue(link.Canonical)}
		case parentUnverified:
			unverified = append(unverified, string(parentID))
		}
	}
	return parents, unverified, nil
}

func (d *spaceParentsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var cfg spaceParentsDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() || d.client == nil {
		return
	}
	roomID := id.RoomID(cfg.RoomID.ValueString())
	parents, unverified, err := listSpaceParents(ctx, d.client, roomID)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the parents of "+string(roomID), err.Error())
		return
	}

	roomIDs := make([]string, 0, len(parents))
	for parentID := range parents {
		roomIDs = append(roomIDs, parentID)
	}
	roomIDsValue, diags := types.SetValueFrom(ctx, types.StringType, roomIDs)
	resp.Diagnostics.Append(diags...)
	parentsValue, diags := types.MapValueFrom(ctx, spaceParentEntryType, parents)
	resp.Diagnostics.Append(diags...)
	unverifiedValue, diags := types.SetValueFrom(ctx, types.StringType, unverified)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	cfg.RoomIDs = roomIDsValue
	cfg.Parents = parentsValue
	cfg.UnverifiedRoomIDs = unverifiedValue
	resp.Diagnostics.Append(resp.State.Set(ctx, &cfg)...)
}
