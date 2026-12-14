package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"maunium.net/go/mautrix/id"
)

var _ datasource.DataSource = &roomStateDataSource{}
var _ datasource.DataSourceWithConfigure = &roomStateDataSource{}

type roomStateDataSource struct{ client *Client }

type roomStateDataSourceModel struct {
	RoomID    types.String `tfsdk:"room_id"`
	EventType types.String `tfsdk:"event_type"`
	Events    types.Map    `tfsdk:"events"`
}

type roomStateEntryModel struct {
	ContentJSON string `tfsdk:"content_json"`
	Sender      string `tfsdk:"sender"`
}

var roomStateEntryType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"content_json": types.StringType,
	"sender":       types.StringType,
}}

func NewRoomStateDataSource() datasource.DataSource {
	return &roomStateDataSource{}
}

func (d *roomStateDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_room_state"
}

func (d *roomStateDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Reads the state events of one type in a room or a space, for example the pinned events or a custom event.\n\n" +
			"`events` holds one entry for each state key. An event with empty content is not in it. Matrix cannot delete a state event, so an empty content means that someone removed the event. The `matrix_room_state` resource removes an event that way.\n\n" +
			"The content is what the room holds. The data source does not add the default values of the Matrix specification. For example, a room without `m.room.history_visibility` uses `shared`, a room without `m.room.guest_access` uses `forbidden`, and an `m.room.server_acl` without `allow` allows no server.\n\n" +
			"Some event types have rules that a plain read does not apply. Use the typed data sources for them: `matrix_space_children` for `m.space.child`, `matrix_space_parents` for `m.space.parent`, and `matrix_room_power_levels` for `m.room.power_levels`. In `m.room.create`, the creator is the `sender` of the event since room version 11, not a field of the content.\n\n" +
			"The data source reads the whole state of the room, because no endpoint returns the events of one type. A homeserver shows it to an account that is in the room, and to anyone when the room's history visibility is `world_readable`. A refusal or any other failure is an error, not an empty map.\n\n" +
			"A homeserver can answer an account that is no longer joined, for example one that left or was banned, with the state at the time its membership changed. When the account's own membership is not `join`, the data source asks the homeserver whether it shows the current state, with `GET /joined_members`. If the homeserver refuses, the data source reports an error, because the state may not be current.",
		Attributes: map[string]schema.Attribute{
			"room_id": schema.StringAttribute{
				Required:    true,
				Description: "ID of the room or space.",
			},
			"event_type": schema.StringAttribute{
				Required:    true,
				Description: "Type of the state events to read, for example `m.room.pinned_events`.",
			},
			"events": schema.MapNestedAttribute{
				Computed:    true,
				Description: "The events of that type, keyed by state key. Most event types use the empty state key, so read them as `events[\"\"]`.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"content_json": schema.StringAttribute{
							Computed:    true,
							Description: "The content of the event, as JSON with sorted keys. Decode it with `jsondecode`.",
						},
						"sender": schema.StringAttribute{
							Computed:    true,
							Description: "The user who sent the event.",
						},
					},
				},
			},
		},
	}
}

func (d *roomStateDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	c, err := clientFromDataSource(req)
	if err != nil {
		resp.Diagnostics.AddError("Provider configuration error", err.Error())
		return
	}
	d.client = c
}

// normalizeContent returns content as JSON with sorted keys, and false when it
// is empty. Sorted keys keep the value the same from one plan to the next, so a
// resource that takes it does not see a change that is only an order.
//
// Numbers stay as they are written, and <, > and & are not escaped, so the
// value is the content and not a re-encoding of it.
func normalizeContent(content json.RawMessage) (string, bool, error) {
	dec := json.NewDecoder(bytes.NewReader(content))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", false, err
	}
	if v == nil {
		return "", false, nil
	}
	if obj, ok := v.(map[string]any); ok && len(obj) == 0 {
		return "", false, nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", false, err
	}
	return string(bytes.TrimRight(buf.Bytes(), "\n")), true, nil
}

// listStateEvents returns the events of evtType in roomID, keyed by state key,
// without the events whose content is empty.
func listStateEvents(ctx context.Context, c *Client, roomID id.RoomID, evtType string) (map[string]roomStateEntryModel, error) {
	state, err := readRoomState(ctx, c, roomID, "room")
	if err != nil {
		return nil, err
	}
	out := map[string]roomStateEntryModel{}
	for _, evt := range state.ofType(evtType) {
		content, ok, err := normalizeContent(evt.Content)
		if err != nil {
			return nil, fmt.Errorf("the content of the %s event with state key %q is not valid JSON: %w", evtType, *evt.StateKey, err)
		}
		if ok {
			out[*evt.StateKey] = roomStateEntryModel{ContentJSON: content, Sender: evt.Sender}
		}
	}
	return out, nil
}

func (d *roomStateDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var cfg roomStateDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() || d.client == nil {
		return
	}
	roomID := id.RoomID(cfg.RoomID.ValueString())
	events, err := listStateEvents(ctx, d.client, roomID, cfg.EventType.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the state of "+string(roomID), err.Error())
		return
	}
	value, diags := types.MapValueFrom(ctx, roomStateEntryType, events)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	cfg.Events = value
	resp.Diagnostics.Append(resp.State.Set(ctx, &cfg)...)
}
