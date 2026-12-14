package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const stateTestCaller = "@bot:example.com"

// fakeRoom is what the fake homeserver answers for one room. GET /state gives
// the events when status is 200, the error otherwise. GET /joined_members gives
// joinedStatus, and a request there when joinedStatus is 0 is an error.
type fakeRoom struct {
	status       int
	events       []map[string]any
	joinedStatus int
}

// multiRoomServer answers GET /state and GET /joined_members for several
// rooms, and records which rooms were read.
type multiRoomServer struct {
	t     *testing.T
	rooms map[string]fakeRoom
	read  []string
}

func (s *multiRoomServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	const prefix = "/_matrix/client/v3/rooms/"
	rest, ok := strings.CutPrefix(r.URL.Path, prefix)
	roomID, endpoint, _ := strings.Cut(rest, "/")
	if r.Method != http.MethodGet || !ok || (endpoint != "state" && endpoint != "joined_members") {
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	room, ok := s.rooms[roomID]
	if !ok {
		s.t.Errorf("unexpected read of %s", roomID)
		room = fakeRoom{status: http.StatusNotFound}
	}
	if endpoint == "joined_members" {
		if room.joinedStatus == 0 {
			s.t.Errorf("unexpected request to /joined_members of %s", roomID)
			room.joinedStatus = http.StatusInternalServerError
		}
		if room.joinedStatus != http.StatusOK {
			s.fail(w, room.joinedStatus)
			return
		}
		_, _ = w.Write([]byte(`{"joined":{}}`))
		return
	}
	s.read = append(s.read, roomID)
	if room.status != http.StatusOK {
		s.fail(w, room.status)
		return
	}
	_ = json.NewEncoder(w).Encode(room.events)
}

// fail answers with a Matrix error for status.
func (s *multiRoomServer) fail(w http.ResponseWriter, status int) {
	errcode := "M_UNKNOWN"
	switch status {
	case http.StatusForbidden:
		errcode = "M_FORBIDDEN"
	case http.StatusNotFound:
		errcode = "M_NOT_FOUND"
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"errcode":"` + errcode + `","error":"server said no"}`))
}

func ev(evtType, stateKey, sender string, content any) map[string]any {
	return map[string]any{"type": evtType, "state_key": stateKey, "sender": sender, "content": content}
}

func createEv(sender string, content map[string]any) map[string]any {
	return ev("m.room.create", "", sender, content)
}

func memberEv(user, membership string) map[string]any {
	return ev("m.room.member", user, user, map[string]any{"membership": membership})
}

// readDataSource drives a data source against a fake homeserver, with config
// as its configuration.
func readDataSource(t *testing.T, ds datasource.DataSource, srvState *multiRoomServer, config any) (tfsdk.State, diagnosticsRecorder) {
	t.Helper()
	srvState.t = t
	srv := httptest.NewServer(srvState)
	defer srv.Close()

	mcli, err := mautrix.NewClient(srv.URL, stateTestCaller, "token")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	mcli.DefaultHTTPRetries = 0
	client := &Client{MX: mcli}
	switch d := ds.(type) {
	case *roomStateDataSource:
		d.client = client
	case *roomPowerLevelsDataSource:
		d.client = client
	case *spaceParentsDataSource:
		d.client = client
	default:
		t.Fatalf("unknown data source %T", ds)
	}

	ctx := context.Background()
	var schemaResp datasource.SchemaResponse
	ds.Schema(ctx, datasource.SchemaRequest{}, &schemaResp)
	if schemaResp.Diagnostics.HasError() {
		t.Fatalf("schema: %v", schemaResp.Diagnostics)
	}
	cfg := tfsdk.State{Schema: schemaResp.Schema}
	if diags := cfg.Set(ctx, config); diags.HasError() {
		t.Fatalf("building config: %v", diags)
	}
	resp := datasource.ReadResponse{State: tfsdk.State{Schema: schemaResp.Schema}}
	ds.Read(ctx, datasource.ReadRequest{Config: tfsdk.Config(cfg)}, &resp)
	return resp.State, diagnosticsRecorder{d: resp.Diagnostics}
}

func wantError(t *testing.T, st tfsdk.State, diags diagnosticsRecorder, want string) {
	t.Helper()
	if !diags.d.HasError() {
		t.Fatalf("want an error with %q, got none", want)
	}
	if !strings.Contains(fmt.Sprint(diags.d), want) {
		t.Errorf("error %v does not contain %q", diags.d, want)
	}
	if !st.Raw.IsNull() {
		t.Errorf("state was set after a failed read")
	}
}

// ---------------------------------------------------------------------------
// computePowerLevels
// ---------------------------------------------------------------------------

func TestComputePowerLevels(t *testing.T) {
	fullPL := map[string]any{
		"users":          map[string]any{"@admin:example.com": 100, "@mod:example.com": 50},
		"users_default":  10,
		"events_default": 20,
		"state_default":  60,
		"ban":            70,
		"kick":           71,
		"redact":         72,
		"invite":         5,
		"events":         map[string]any{"m.space.child": 80},
		"notifications":  map[string]any{"room": 40},
	}
	cases := []struct {
		name    string
		state   []map[string]any
		wantErr string
		want    string // fmt.Sprintf("%+v") of the result
	}{
		{
			name: "every level set",
			state: []map[string]any{
				createEv("@admin:example.com", map[string]any{"room_version": "11"}),
				ev("m.room.power_levels", "", "@admin:example.com", fullPL),
			},
			want: "{Creators:[] Users:map[@admin:example.com:100 @mod:example.com:50] UsersDefault:10 EventsDefault:20 StateDefault:60 Ban:70 Kick:71 Redact:72 Invite:5 Events:map[m.space.child:80] Notifications:map[room:40]}",
		},
		{
			name: "an empty event gives the defaults of the specification",
			state: []map[string]any{
				createEv("@admin:example.com", map[string]any{"room_version": "11"}),
				ev("m.room.power_levels", "", "@admin:example.com", map[string]any{}),
			},
			// The creator is not special while the event exists.
			want: "{Creators:[] Users:map[] UsersDefault:0 EventsDefault:0 StateDefault:50 Ban:50 Kick:50 Redact:50 Invite:0 Events:map[] Notifications:map[room:50]}",
		},
		{
			name: "no event gives the creator 100 and state_default 50",
			state: []map[string]any{
				createEv("@admin:example.com", map[string]any{"room_version": "11"}),
			},
			want: "{Creators:[] Users:map[@admin:example.com:100] UsersDefault:0 EventsDefault:0 StateDefault:50 Ban:50 Kick:50 Redact:50 Invite:0 Events:map[] Notifications:map[room:50]}",
		},
		{
			// Version 11 removed the creator field, so a stray one is ignored.
			name: "version 11 takes the creator from the sender",
			state: []map[string]any{
				createEv("@sender:example.com", map[string]any{"room_version": "11", "creator": "@other:example.com"}),
			},
			want: "{Creators:[] Users:map[@sender:example.com:100] UsersDefault:0 EventsDefault:0 StateDefault:50 Ban:50 Kick:50 Redact:50 Invite:0 Events:map[] Notifications:map[room:50]}",
		},
		{
			name: "version 10 takes the creator from the content",
			state: []map[string]any{
				createEv("@sender:example.com", map[string]any{"room_version": "10", "creator": "@other:example.com"}),
			},
			want: "{Creators:[] Users:map[@other:example.com:100] UsersDefault:0 EventsDefault:0 StateDefault:50 Ban:50 Kick:50 Redact:50 Invite:0 Events:map[] Notifications:map[room:50]}",
		},
		{
			name: "a room without room_version is version 1, which accepts string levels",
			state: []map[string]any{
				createEv("@admin:example.com", map[string]any{"creator": "@admin:example.com"}),
				ev("m.room.power_levels", "", "@admin:example.com", map[string]any{
					"users": map[string]any{"@admin:example.com": "100"}, "ban": " 75 ", "kick": "+60",
				}),
			},
			want: "{Creators:[] Users:map[@admin:example.com:100] UsersDefault:0 EventsDefault:0 StateDefault:50 Ban:75 Kick:60 Redact:50 Invite:0 Events:map[] Notifications:map[room:50]}",
		},
		{
			name: "version 10 refuses a string level",
			state: []map[string]any{
				createEv("@admin:example.com", map[string]any{"room_version": "10"}),
				ev("m.room.power_levels", "", "@admin:example.com", map[string]any{"ban": "50"}),
			},
			wantErr: "ban: \"50\" is not an integer",
		},
		{
			name: "version 12 lists the creators apart from users",
			state: []map[string]any{
				createEv("@founder:example.com", map[string]any{
					"room_version": "12", "additional_creators": []string{"@cofounder:example.com", "@founder:example.com"},
				}),
				ev("m.room.power_levels", "", "@founder:example.com", map[string]any{"users": map[string]any{"@mod:example.com": 50}}),
			},
			want: "{Creators:[@cofounder:example.com @founder:example.com] Users:map[@mod:example.com:50] UsersDefault:0 EventsDefault:0 StateDefault:50 Ban:50 Kick:50 Redact:50 Invite:0 Events:map[] Notifications:map[room:50]}",
		},
		{
			name: "version 12 without the event gives nobody 100",
			state: []map[string]any{
				createEv("@founder:example.com", map[string]any{"room_version": "12"}),
			},
			want: "{Creators:[@founder:example.com] Users:map[] UsersDefault:0 EventsDefault:0 StateDefault:50 Ban:50 Kick:50 Redact:50 Invite:0 Events:map[] Notifications:map[room:50]}",
		},
		{
			// Such as org.matrix.hydra.11, the prototype of version 12.
			name: "an unknown room version gets the rules of the newest version",
			state: []map[string]any{
				createEv("@founder:example.com", map[string]any{"room_version": "org.example.custom", "additional_creators": []string{"@cofounder:example.com"}}),
				ev("m.room.power_levels", "", "@founder:example.com", map[string]any{"users": map[string]any{"@mod:example.com": 50}}),
			},
			want: "{Creators:[@cofounder:example.com @founder:example.com] Users:map[@mod:example.com:50] UsersDefault:0 EventsDefault:0 StateDefault:50 Ban:50 Kick:50 Redact:50 Invite:0 Events:map[] Notifications:map[room:50]}",
		},
		{
			// Synapse reads the level with int(), which drops the fraction.
			name: "version 5 accepts a level with a fraction",
			state: []map[string]any{
				createEv("@admin:example.com", map[string]any{"room_version": "5", "creator": "@admin:example.com"}),
				ev("m.room.power_levels", "", "@admin:example.com", map[string]any{
					"users": map[string]any{"@admin:example.com": json.Number("100.0")}, "ban": json.Number("75.9"), "kick": json.Number("-0.5"),
				}),
			},
			want: "{Creators:[] Users:map[@admin:example.com:100] UsersDefault:0 EventsDefault:0 StateDefault:50 Ban:75 Kick:0 Redact:50 Invite:0 Events:map[] Notifications:map[room:50]}",
		},
		{
			name: "version 6 refuses a level with a fraction",
			state: []map[string]any{
				createEv("@admin:example.com", map[string]any{"room_version": "6", "creator": "@admin:example.com"}),
				ev("m.room.power_levels", "", "@admin:example.com", map[string]any{"ban": json.Number("50.5")}),
			},
			wantErr: "ban: 50.5 is not an integer",
		},
		{
			name:    "state without m.room.create is an error",
			state:   []map[string]any{ev("m.room.power_levels", "", "@admin:example.com", fullPL)},
			wantErr: "has no m.room.create event",
		},
		{
			name: "a users field of the wrong type is an error",
			state: []map[string]any{
				createEv("@admin:example.com", map[string]any{"room_version": "11"}),
				ev("m.room.power_levels", "", "@admin:example.com", map[string]any{"users": []string{"@admin:example.com"}}),
			},
			wantErr: "the m.room.power_levels event of !room:example.com is not valid",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(tc.state)
			var state roomState
			if err := json.Unmarshal(raw, &state); err != nil {
				t.Fatalf("state: %v", err)
			}
			pl, err := computePowerLevels(state, "!room:example.com")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want one with %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := fmt.Sprintf("%+v", *pl); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestPowerLevelsMaySendState(t *testing.T) {
	pl := &powerLevels{
		Creators:     []string{"@founder:example.com"},
		Users:        map[string]int64{"@admin:example.com": 100, "@mod:example.com": 50, "@muted:example.com": -1},
		UsersDefault: 0,
		StateDefault: 50,
		Events:       map[string]int64{"m.space.child": 100},
	}
	cases := []struct {
		user, evtType string
		want          bool
	}{
		{"@founder:example.com", "m.space.child", true}, // outranks every level
		{"@admin:example.com", "m.space.child", true},
		{"@mod:example.com", "m.space.child", false}, // events overrides state_default
		{"@mod:example.com", "m.room.topic", true},   // state_default applies
		{"@nobody:example.com", "m.room.topic", false},
		{"@muted:example.com", "m.room.topic", false},
	}
	for _, tc := range cases {
		if got := pl.maySendState(tc.user, tc.evtType); got != tc.want {
			t.Errorf("maySendState(%s, %s) = %v, want %v", tc.user, tc.evtType, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// matrix_room_state
// ---------------------------------------------------------------------------

func TestRoomStateDataSource(t *testing.T) {
	baseRoom := []map[string]any{
		createEv(stateTestCaller, map[string]any{"room_version": "11"}),
		memberEv(stateTestCaller, "join"),
		ev("org.example.config", "", "@alice:example.com", map[string]any{
			"b": 1, "a": "<x> & y", "big": json.Number("12345678901234567890"), "nested": map[string]any{"z": true, "y": nil},
		}),
		ev("org.example.config", "second", stateTestCaller, map[string]any{"enabled": false}),
		// Removed: Matrix cannot delete a state event.
		ev("org.example.config", "removed", stateTestCaller, map[string]any{}),
		ev("org.example.config", "nulled", stateTestCaller, nil),
		ev("org.example.other", "", stateTestCaller, map[string]any{"x": 1}),
	}
	cases := []struct {
		name      string
		room      fakeRoom
		eventType string
		wantErr   string
		want      map[string]roomStateEntryModel
	}{
		{
			name:      "the events of the type, with sorted keys and without the removed ones",
			room:      fakeRoom{status: http.StatusOK, events: baseRoom},
			eventType: "org.example.config",
			want: map[string]roomStateEntryModel{
				"":       {ContentJSON: `{"a":"<x> & y","b":1,"big":12345678901234567890,"nested":{"y":null,"z":true}}`, Sender: "@alice:example.com"},
				"second": {ContentJSON: `{"enabled":false}`, Sender: stateTestCaller},
			},
		},
		{
			// The creator is the sender since room version 11.
			name:      "the sender of m.room.create",
			room:      fakeRoom{status: http.StatusOK, events: baseRoom},
			eventType: "m.room.create",
			want:      map[string]roomStateEntryModel{"": {ContentJSON: `{"room_version":"11"}`, Sender: stateTestCaller}},
		},
		{
			name:      "a type that the room does not hold gives an empty map, not null",
			room:      fakeRoom{status: http.StatusOK, events: baseRoom},
			eventType: "m.room.pinned_events",
			want:      map[string]roomStateEntryModel{},
		},
		{
			// Synapse answers an account that left with the state at its leave
			// event, and refuses it /joined_members.
			name: "an account that left reads stale state",
			room: fakeRoom{status: http.StatusOK, joinedStatus: http.StatusForbidden, events: []map[string]any{
				createEv(stateTestCaller, map[string]any{"room_version": "11"}),
				memberEv(stateTestCaller, "leave"),
			}},
			eventType: "m.room.create",
			wantErr:   `@bot:example.com is not in !room:example.com: its membership is "leave"`,
		},
		{
			name: "a banned account that the homeserver does not confirm is an error",
			room: fakeRoom{status: http.StatusOK, joinedStatus: http.StatusForbidden, events: []map[string]any{
				createEv(stateTestCaller, map[string]any{"room_version": "11"}),
				memberEv(stateTestCaller, "ban"),
			}},
			eventType: "m.room.create",
			wantErr:   `its membership is "ban"`,
		},
		{
			// Synapse serves the current state of a world_readable room to an
			// account that left and forgot it, and answers /joined_members.
			name: "an account that left reads current state when the homeserver confirms it",
			room: fakeRoom{status: http.StatusOK, joinedStatus: http.StatusOK, events: []map[string]any{
				createEv(stateTestCaller, map[string]any{"room_version": "11"}),
				memberEv(stateTestCaller, "leave"),
			}},
			eventType: "m.room.create",
			want:      map[string]roomStateEntryModel{"": {ContentJSON: `{"room_version":"11"}`, Sender: stateTestCaller}},
		},
		{
			name:      "a refusal is an error",
			room:      fakeRoom{status: http.StatusForbidden},
			eventType: "m.room.create",
			wantErr:   "Make " + stateTestCaller + " join the room",
		},
		{
			name:      "any other failure is an error",
			room:      fakeRoom{status: http.StatusInternalServerError},
			eventType: "m.room.create",
			wantErr:   "server said no",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &multiRoomServer{rooms: map[string]fakeRoom{"!room:example.com": tc.room}}
			st, diags := readDataSource(t, &roomStateDataSource{}, srv, &roomStateDataSourceModel{
				RoomID:    types.StringValue("!room:example.com"),
				EventType: types.StringValue(tc.eventType),
				Events:    types.MapNull(roomStateEntryType),
			})
			if tc.wantErr != "" {
				wantError(t, st, diags, tc.wantErr)
				return
			}
			if diags.d.HasError() {
				t.Fatalf("unexpected error: %v", diags.d)
			}
			var got map[string]roomStateEntryModel
			if d := st.GetAttribute(context.Background(), path.Root("events"), &got); d.HasError() {
				t.Fatalf("reading events: %v", d)
			}
			if got == nil {
				t.Fatalf("events is null")
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("events = %v\nwant     %v", got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// matrix_room_power_levels
// ---------------------------------------------------------------------------

func TestRoomPowerLevelsDataSource(t *testing.T) {
	room := fakeRoom{status: http.StatusOK, events: []map[string]any{
		createEv("@founder:example.com", map[string]any{"room_version": "12"}),
		memberEv(stateTestCaller, "join"),
		ev("m.room.power_levels", "", "@founder:example.com", map[string]any{
			"users": map[string]any{stateTestCaller: 100}, "events": map[string]any{"m.room.name": 75},
		}),
	}}
	srv := &multiRoomServer{rooms: map[string]fakeRoom{"!room:example.com": room}}
	st, diags := readDataSource(t, &roomPowerLevelsDataSource{}, srv, &roomPowerLevelsDataSourceModel{
		RoomID:        types.StringValue("!room:example.com"),
		Creators:      types.SetNull(types.StringType),
		Users:         types.MapNull(types.Int64Type),
		Events:        types.MapNull(types.Int64Type),
		Notifications: types.MapNull(types.Int64Type),
	})
	if diags.d.HasError() {
		t.Fatalf("unexpected error: %v", diags.d)
	}
	var got roomPowerLevelsDataSourceModel
	if d := st.Get(context.Background(), &got); d.HasError() {
		t.Fatalf("reading state: %v", d)
	}
	for name, pair := range map[string][2]string{
		"creators":      {got.Creators.String(), `["@founder:example.com"]`},
		"users":         {got.Users.String(), `{"@bot:example.com":100}`},
		"state_default": {got.StateDefault.String(), "50"},
		"ban":           {got.Ban.String(), "50"},
		"invite":        {got.Invite.String(), "0"},
		"events":        {got.Events.String(), `{"m.room.name":75}`},
		"notifications": {got.Notifications.String(), `{"room":50}`},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s = %s, want %s", name, pair[0], pair[1])
		}
	}

	t.Run("a refusal is an error", func(t *testing.T) {
		srv := &multiRoomServer{rooms: map[string]fakeRoom{"!room:example.com": {status: http.StatusForbidden}}}
		st, diags := readDataSource(t, &roomPowerLevelsDataSource{}, srv, &roomPowerLevelsDataSourceModel{
			RoomID:        types.StringValue("!room:example.com"),
			Creators:      types.SetNull(types.StringType),
			Users:         types.MapNull(types.Int64Type),
			Events:        types.MapNull(types.Int64Type),
			Notifications: types.MapNull(types.Int64Type),
		})
		wantError(t, st, diags, "join the room")
	})
}

// ---------------------------------------------------------------------------
// matrix_space_parents
// ---------------------------------------------------------------------------

// parentSpace is the state of a space whose m.space.child events need level 50,
// with @admin at 100 and @mod at 49, both joined. An extra event replaces the
// event with the same type and state key, or is added.
func parentSpace(extra ...map[string]any) fakeRoom {
	events := []map[string]any{
		createEv("@admin:example.com", map[string]any{"room_version": "11", "type": "m.space"}),
		memberEv(stateTestCaller, "join"),
		memberEv("@admin:example.com", "join"),
		memberEv("@mod:example.com", "join"),
		ev("m.room.power_levels", "", "@admin:example.com", map[string]any{
			"users": map[string]any{"@admin:example.com": 100, "@mod:example.com": 49},
		}),
	}
next:
	for _, e := range extra {
		for i, old := range events {
			if old["type"] == e["type"] && old["state_key"] == e["state_key"] {
				events[i] = e
				continue next
			}
		}
		events = append(events, e)
	}
	return fakeRoom{status: http.StatusOK, events: events}
}

func TestSpaceParentsDataSource(t *testing.T) {
	const room = "!room:example.com"
	childLink := func(roomID string, via any) map[string]any {
		return ev("m.space.child", roomID, "@admin:example.com", map[string]any{"via": via})
	}
	parentLink := func(parent, sender string, content map[string]any) map[string]any {
		return ev("m.space.parent", parent, sender, content)
	}
	via := map[string]any{"via": []string{"example.com"}}

	rooms := map[string]fakeRoom{
		room: {status: http.StatusOK, events: []map[string]any{
			createEv("@admin:example.com", map[string]any{"room_version": "11"}),
			memberEv(stateTestCaller, "join"),
			// The parent lists the room: confirmed, even from a sender
			// without power there.
			parentLink("!listed:example.com", "@mod:example.com", map[string]any{"via": []string{"b.example.com", "a.example.com"}, "canonical": true}),
			// The sender may add children: confirmed.
			parentLink("!powerful:example.com", "@admin:example.com", via),
			// Neither: clients ignore it.
			parentLink("!claimed:example.com", "@mod:example.com", via),
			// A removed child link does not count as a listing.
			parentLink("!unlisted:example.com", "@mod:example.com", via),
			// In version 12, a creator outranks every level.
			parentLink("!v12:example.com", "@founder:example.com", via),
			// A room version that mautrix does not know gets the newest rules.
			parentLink("!custom:example.com", "@founder:example.com", via),
			// A sender that left the parent no longer counts.
			parentLink("!departed:example.com", "@admin:example.com", via),
			// The homeserver confirms that it shows the current state.
			parentLink("!forgotten:example.com", "@admin:example.com", via),
			// The account cannot check these: unverified.
			parentLink("!private:example.com", "@mod:example.com", via),
			parentLink("!left:example.com", "@mod:example.com", via),
			parentLink("!gone:example.com", "@mod:example.com", via),
			parentLink("!badlevels:example.com", "@admin:example.com", via),
			// Not a valid link, so the parent is never read.
			parentLink("!novia:example.com", "@admin:example.com", map[string]any{}),
			parentLink("!emptyvia:example.com", "@admin:example.com", map[string]any{"via": []string{}}),
			// A child link is not a parent.
			childLink("!child:example.com", []string{"example.com"}),
		}},
		"!listed:example.com":   parentSpace(childLink(room, []string{"example.com"})),
		"!powerful:example.com": parentSpace(),
		"!claimed:example.com":  parentSpace(childLink("!another:example.com", []string{"example.com"})),
		"!unlisted:example.com": parentSpace(childLink(room, []string{})),
		"!v12:example.com": {status: http.StatusOK, events: []map[string]any{
			createEv("@founder:example.com", map[string]any{"room_version": "12", "type": "m.space"}),
			memberEv(stateTestCaller, "join"),
			memberEv("@founder:example.com", "join"),
			ev("m.room.power_levels", "", "@founder:example.com", map[string]any{"state_default": 100}),
		}},
		"!custom:example.com": {status: http.StatusOK, events: []map[string]any{
			createEv("@founder:example.com", map[string]any{"room_version": "org.example.custom", "type": "m.space"}),
			memberEv(stateTestCaller, "join"),
			memberEv("@founder:example.com", "join"),
			ev("m.room.power_levels", "", "@founder:example.com", map[string]any{"state_default": 100}),
		}},
		"!departed:example.com": parentSpace(memberEv("@admin:example.com", "leave")),
		"!forgotten:example.com": func() fakeRoom {
			r := parentSpace(memberEv(stateTestCaller, "leave"))
			r.joinedStatus = http.StatusOK
			return r
		}(),
		"!private:example.com": {status: http.StatusForbidden},
		"!left:example.com": {status: http.StatusOK, joinedStatus: http.StatusForbidden, events: []map[string]any{
			createEv("@admin:example.com", map[string]any{"room_version": "11", "type": "m.space"}),
			memberEv(stateTestCaller, "leave"),
		}},
		"!gone:example.com": {status: http.StatusNotFound},
		"!badlevels:example.com": parentSpace(ev("m.room.power_levels", "", "@admin:example.com", map[string]any{
			"users": []string{"@admin:example.com"},
		})),
	}
	srv := &multiRoomServer{rooms: rooms}
	st, diags := readDataSource(t, &spaceParentsDataSource{}, srv, &spaceParentsDataSourceModel{
		RoomID:            types.StringValue(room),
		RoomIDs:           types.SetNull(types.StringType),
		Parents:           types.MapNull(spaceParentEntryType),
		UnverifiedRoomIDs: types.SetNull(types.StringType),
	})
	if diags.d.HasError() {
		t.Fatalf("unexpected error: %v", diags.d)
	}
	var parents map[string]spaceParentEntryModel
	if d := st.GetAttribute(context.Background(), path.Root("parents"), &parents); d.HasError() {
		t.Fatalf("reading parents: %v", d)
	}
	got := map[string]string{}
	for parentID, p := range parents {
		got[parentID] = fmt.Sprintf("via=%s canonical=%v", strings.Join(p.Via, ","), p.Canonical)
	}
	want := map[string]string{
		"!listed:example.com":    "via=b.example.com,a.example.com canonical=true",
		"!powerful:example.com":  "via=example.com canonical=false",
		"!v12:example.com":       "via=example.com canonical=false",
		"!custom:example.com":    "via=example.com canonical=false",
		"!forgotten:example.com": "via=example.com canonical=false",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("parents =\n%v\nwant\n%v", got, want)
	}

	var roomIDs []string
	if d := st.GetAttribute(context.Background(), path.Root("room_ids"), &roomIDs); d.HasError() {
		t.Fatalf("reading room_ids: %v", d)
	}
	sort.Strings(roomIDs)
	wantIDs := make([]string, 0, len(want))
	for parentID := range want {
		wantIDs = append(wantIDs, parentID)
	}
	sort.Strings(wantIDs)
	if fmt.Sprint(roomIDs) != fmt.Sprint(wantIDs) {
		t.Errorf("room_ids = %v, want %v", roomIDs, wantIDs)
	}
	var unverified []string
	if d := st.GetAttribute(context.Background(), path.Root("unverified_room_ids"), &unverified); d.HasError() {
		t.Fatalf("reading unverified_room_ids: %v", d)
	}
	sort.Strings(unverified)
	wantUnverified := []string{"!badlevels:example.com", "!gone:example.com", "!left:example.com", "!private:example.com"}
	if fmt.Sprint(unverified) != fmt.Sprint(wantUnverified) {
		t.Errorf("unverified_room_ids = %v, want %v", unverified, wantUnverified)
	}
	for _, read := range srv.read {
		if read == "!novia:example.com" || read == "!emptyvia:example.com" {
			t.Errorf("read %s, whose link is not valid", read)
		}
	}
}

func TestSpaceParentsDataSourceFailures(t *testing.T) {
	const room = "!room:example.com"
	withParent := func(parent fakeRoom) map[string]fakeRoom {
		return map[string]fakeRoom{
			room: {status: http.StatusOK, events: []map[string]any{
				createEv("@admin:example.com", map[string]any{"room_version": "11"}),
				memberEv(stateTestCaller, "join"),
				ev("m.space.parent", "!parent:example.com", "@admin:example.com", map[string]any{"via": []string{"example.com"}}),
			}},
			"!parent:example.com": parent,
		}
	}
	cases := []struct {
		name    string
		rooms   map[string]fakeRoom
		wantErr string
	}{
		{
			name:    "a refusal for the room is an error",
			rooms:   map[string]fakeRoom{room: {status: http.StatusForbidden}},
			wantErr: "join the room",
		},
		{
			name: "an account that left the room reads stale state",
			rooms: map[string]fakeRoom{room: {status: http.StatusOK, joinedStatus: http.StatusForbidden, events: []map[string]any{
				createEv("@admin:example.com", map[string]any{"room_version": "11"}),
				memberEv(stateTestCaller, "leave"),
			}}},
			wantErr: `@bot:example.com is not in !room:example.com: its membership is "leave"`,
		},
		{
			// Only a refusal, a missing room or a stale answer means "cannot
			// tell".
			name:    "a failure to read a parent is an error",
			rooms:   withParent(fakeRoom{status: http.StatusInternalServerError}),
			wantErr: "could not read the parent space !parent:example.com",
		},
		{
			name: "a failed check of a parent is an error",
			rooms: withParent(fakeRoom{status: http.StatusOK, joinedStatus: http.StatusBadGateway, events: []map[string]any{
				createEv("@admin:example.com", map[string]any{"room_version": "11", "type": "m.space"}),
				memberEv(stateTestCaller, "leave"),
			}}),
			wantErr: "could not check whether the homeserver shows the current state of !parent:example.com",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, diags := readDataSource(t, &spaceParentsDataSource{}, &multiRoomServer{rooms: tc.rooms}, &spaceParentsDataSourceModel{
				RoomID:            types.StringValue(room),
				RoomIDs:           types.SetNull(types.StringType),
				Parents:           types.MapNull(spaceParentEntryType),
				UnverifiedRoomIDs: types.SetNull(types.StringType),
			})
			wantError(t, st, diags, tc.wantErr)
		})
	}
}

// ---------------------------------------------------------------------------
// Acceptance
// ---------------------------------------------------------------------------

const testAccTerraformHeader = `
terraform {
  required_providers {
    matrix = { source = "raspbeguy/matrix" }
  }
}

provider "matrix" {}
`

// testAccRoomStateDataConfig writes a custom event through the resource when
// withEvent is true. Without it, destroy has written empty content.
func testAccRoomStateDataConfig(withEvent bool) string {
	event := ""
	depends := ""
	if withEvent {
		event = `
resource "matrix_room_state" "custom" {
  room_id      = matrix_room.test.id
  event_type   = "org.example.tf-acc"
  state_key    = "k"
  content_json = jsonencode({ b = 1, a = "x" })
}
`
		depends = "\n  depends_on = [matrix_room_state.custom]"
	}
	return testAccTerraformHeader + `
resource "matrix_room" "test" {
  name         = "tf-acc-room-state-data"
  preset       = "private_chat"
  room_version = "11"
}
` + event + `
data "matrix_room_state" "custom" {
  room_id    = matrix_room.test.id
  event_type = "org.example.tf-acc"` + depends + `
}

data "matrix_room_state" "create" {
  room_id    = matrix_room.test.id
  event_type = "m.room.create"
}
`
}

func TestAccRoomStateData(t *testing.T) {
	testAccSkipUnlessAcc(t)
	caller := testAccUserID(t)
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: testAccRoomStateDataConfig(true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("data.matrix_room_state.custom", "events.%", "1"),
					resource.TestCheckResourceAttr("data.matrix_room_state.custom", "events.k.content_json", `{"a":"x","b":1}`),
					resource.TestCheckResourceAttr("data.matrix_room_state.custom", "events.k.sender", caller),
					// Since room version 11, the creator is the sender.
					resource.TestCheckResourceAttr("data.matrix_room_state.create", "events.%", "1"),
					resource.TestCheckResourceAttr("data.matrix_room_state.create", "events..sender", caller),
				),
			},
			{Config: testAccRoomStateDataConfig(true), PlanOnly: true},
			// Destroying the resource writes empty content. The data source
			// read during the plan of that step, so the step after it checks.
			{Config: testAccRoomStateDataConfig(false)},
			{
				Config: testAccRoomStateDataConfig(false),
				Check:  resource.TestCheckResourceAttr("data.matrix_room_state.custom", "events.%", "0"),
			},
		},
	})
}

func TestAccRoomPowerLevelsData(t *testing.T) {
	testAccSkipUnlessAcc(t)
	testAccPreCheck(t)
	caller := testAccUserID(t)

	// Version 12 rooms are made here rather than through matrix_room, so the
	// test does not depend on what that resource does with them.
	v12, err := testAccClient(t).MX.CreateRoom(context.Background(), &mautrix.ReqCreateRoom{
		Name:        "tf-acc-power-levels-data-v12",
		Preset:      "private_chat",
		RoomVersion: "12",
	})
	if err != nil {
		t.Fatalf("CreateRoom with room version 12: %v", err)
	}

	config := testAccTerraformHeader + fmt.Sprintf(`
resource "matrix_room" "test" {
  name         = "tf-acc-power-levels-data"
  preset       = "private_chat"
  room_version = "11"
}

resource "matrix_space" "test" {
  name         = "tf-acc-power-levels-data-space"
  preset       = "private_chat"
  room_version = "11"
}

data "matrix_room_power_levels" "room" {
  room_id = matrix_room.test.id
}

data "matrix_room_power_levels" "space" {
  room_id = matrix_space.test.id
}

data "matrix_room_power_levels" "v12" {
  room_id = %q
}
`, v12.RoomID)

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("data.matrix_room_power_levels.room", "creators.#", "0"),
					resource.TestCheckResourceAttr("data.matrix_room_power_levels.room", "users."+caller, "100"),
					resource.TestCheckResourceAttr("data.matrix_room_power_levels.room", "state_default", "50"),
					resource.TestCheckResourceAttr("data.matrix_room_power_levels.room", "notifications.room", "50"),
					// matrix_space applies these at creation.
					resource.TestCheckResourceAttr("data.matrix_room_power_levels.space", "events_default", "100"),
					resource.TestCheckResourceAttr("data.matrix_room_power_levels.space", "invite", "50"),
					// In version 12 the creator outranks every level, and the
					// users map must not list it.
					resource.TestCheckResourceAttr("data.matrix_room_power_levels.v12", "creators.#", "1"),
					resource.TestCheckTypeSetElemAttr("data.matrix_room_power_levels.v12", "creators.*", caller),
					resource.TestCheckNoResourceAttr("data.matrix_room_power_levels.v12", "users."+caller),
				),
			},
			{Config: config, PlanOnly: true},
		},
	})
}

// TestAccSpaceParentsData links a room to three parents:
//   - a space that lists it as a child, so the link passes;
//   - a space where the account lowered its own level below what
//     m.space.child needs, and that does not list the room, so clients ignore
//     the link;
//   - a space that the account left, so Synapse answers with the state at the
//     leave event and refuses /joined_members: the parent is unverified.
func TestAccSpaceParentsData(t *testing.T) {
	testAccSkipUnlessAcc(t)
	testAccPreCheck(t)
	ctx := context.Background()
	c := testAccClient(t)
	caller := testAccUserID(t)
	via := homeserverFromMXID(caller)

	// Version 11, because in version 12 a creator outranks every level and
	// cannot lower its own: a homeserver refuses a users map that lists a
	// creator. Synapse creates version 12 rooms by default.
	newSpace := func(name string) id.RoomID {
		t.Helper()
		resp, err := c.MX.CreateRoom(ctx, &mautrix.ReqCreateRoom{
			Name:            name,
			Preset:          "private_chat",
			RoomVersion:     "11",
			CreationContent: map[string]any{"type": "m.space"},
		})
		if err != nil {
			t.Fatalf("CreateRoom %s: %v", name, err)
		}
		return resp.RoomID
	}
	powerless := newSpace("tf-acc-space-parents-powerless")
	if _, err := c.MX.SendStateEvent(ctx, powerless, event.StatePowerLevels, "", map[string]any{
		"users":  map[string]any{caller: 50},
		"events": map[string]any{"m.space.child": 100, "m.room.power_levels": 100},
	}); err != nil {
		t.Fatalf("lowering the account's level: %v", err)
	}
	left := newSpace("tf-acc-space-parents-left")
	if _, err := c.MX.LeaveRoom(ctx, left); err != nil {
		t.Fatalf("LeaveRoom: %v", err)
	}

	config := testAccTerraformHeader + fmt.Sprintf(`
locals {
  via = %[1]q
}

resource "matrix_space" "parent" {
  name         = "tf-acc-space-parents-parent"
  preset       = "private_chat"
  room_version = "11"
}

resource "matrix_room" "child" {
  name         = "tf-acc-space-parents-child"
  preset       = "private_chat"
  room_version = "11"
}

resource "matrix_space_child" "link" {
  parent_space_id = matrix_space.parent.id
  child_room_id   = matrix_room.child.id
  via             = [local.via]
}

resource "matrix_room_state" "parent" {
  room_id      = matrix_room.child.id
  event_type   = "m.space.parent"
  state_key    = matrix_space.parent.id
  content_json = jsonencode({ via = [local.via], canonical = true })
}

# Two resources rather than a for_each: the state shim of the test harness
# does not support for_each.
resource "matrix_room_state" "powerless" {
  room_id      = matrix_room.child.id
  event_type   = "m.space.parent"
  state_key    = %[2]q
  content_json = jsonencode({ via = [local.via] })
}

resource "matrix_room_state" "left" {
  room_id      = matrix_room.child.id
  event_type   = "m.space.parent"
  state_key    = %[3]q
  content_json = jsonencode({ via = [local.via] })
}

data "matrix_space_parents" "child" {
  room_id = matrix_room.child.id
  depends_on = [
    matrix_space_child.link, matrix_room_state.parent,
    matrix_room_state.powerless, matrix_room_state.left,
  ]
}
`, via, powerless, left)

	const ds = "data.matrix_space_parents.child"
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(ds, "room_ids.#", "1"),
					resource.TestCheckResourceAttr(ds, "parents.%", "1"),
					func(s *terraform.State) error {
						parent := s.RootModule().Resources["matrix_space.parent"].Primary.ID
						return resource.ComposeAggregateTestCheckFunc(
							resource.TestCheckTypeSetElemAttr(ds, "room_ids.*", parent),
							resource.TestCheckResourceAttr(ds, "parents."+parent+".canonical", "true"),
							resource.TestCheckResourceAttr(ds, "parents."+parent+".via.0", via),
						)(s)
					},
					resource.TestCheckResourceAttr(ds, "unverified_room_ids.#", "1"),
					resource.TestCheckTypeSetElemAttr(ds, "unverified_room_ids.*", string(left)),
					resource.TestCheckNoResourceAttr(ds, "parents."+string(left)+".via.#"),
					resource.TestCheckNoResourceAttr(ds, "parents."+string(powerless)+".via.#"),
				),
			},
			{Config: config, PlanOnly: true},
		},
	})
}
