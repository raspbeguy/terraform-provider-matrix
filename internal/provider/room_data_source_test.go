package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// roomStateServer resolves one alias and answers each state read from a script,
// keyed by event type. Anything not named answers 200. The account's own
// m.room.member answers with membership, or with an empty content when it is "".
type roomStateServer struct {
	t          *testing.T
	statuses   map[string]int
	membership string
	seen       []string
}

func (s *roomStateServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if strings.Contains(r.URL.Path, "/directory/room/") {
		s.seen = append(s.seen, "resolve")
		_, _ = w.Write([]byte(`{"room_id":"!room:example.com","servers":["example.com"]}`))
		return
	}

	// GET /joined_members answers with statuses["joined_members"]. A test
	// that does not script it expects no such request.
	if strings.HasSuffix(r.URL.Path, "/joined_members") {
		s.seen = append(s.seen, "joined_members")
		status, scripted := s.statuses["joined_members"]
		if !scripted {
			s.t.Errorf("unexpected request to %s", r.URL.Path)
			status = http.StatusInternalServerError
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			errcode := "M_UNKNOWN"
			if status == http.StatusForbidden {
				errcode = "M_FORBIDDEN"
			}
			_, _ = w.Write([]byte(`{"errcode":"` + errcode + `","error":"server said no"}`))
			return
		}
		_, _ = w.Write([]byte(`{"joined":{}}`))
		return
	}

	idx := strings.Index(r.URL.Path, "/state/")
	if idx < 0 {
		s.t.Errorf("unexpected request to %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	evtType := strings.TrimSuffix(r.URL.Path[idx+len("/state/"):], "/")
	if evtType == "m.room.member/@bot:example.com" {
		evtType = "m.room.member"
	}
	s.seen = append(s.seen, evtType)

	if status, scripted := s.statuses[evtType]; scripted && status != http.StatusOK {
		w.WriteHeader(status)
		errcode := "M_UNKNOWN"
		switch status {
		case http.StatusForbidden:
			errcode = "M_FORBIDDEN"
		case http.StatusNotFound:
			errcode = "M_NOT_FOUND"
		}
		_, _ = w.Write([]byte(`{"errcode":"` + errcode + `","error":"server said no"}`))
		return
	}

	switch evtType {
	case "m.room.name":
		_, _ = w.Write([]byte(`{"name":"Ops"}`))
	case "m.room.topic":
		_, _ = w.Write([]byte(`{"topic":"On call"}`))
	case "m.room.avatar":
		_, _ = w.Write([]byte(`{"url":"mxc://example.com/abc"}`))
	case "m.room.member":
		if s.membership == "" {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		_, _ = w.Write([]byte(`{"membership":"` + s.membership + `"}`))
	default:
		_, _ = w.Write([]byte(`{}`))
	}
}

// readRoomData drives the data source against a scripted server and returns the
// resulting state and diagnostics.
func readRoomData(t *testing.T, statuses map[string]int) (tfsdk.State, *roomStateServer, diagnosticsRecorder) {
	t.Helper()
	return readRoomDataAs(t, statuses, "join")
}

// readRoomDataAs is readRoomData for an account whose own membership is
// membership.
func readRoomDataAs(t *testing.T, statuses map[string]int, membership string) (tfsdk.State, *roomStateServer, diagnosticsRecorder) {
	t.Helper()
	handler := &roomStateServer{t: t, statuses: statuses, membership: membership}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	mcli, err := mautrix.NewClient(srv.URL, "@bot:example.com", "token")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	// No retries, so a scripted failure is answered once and the request list
	// stays readable.
	mcli.DefaultHTTPRetries = 0

	ds := &roomDataSource{client: &Client{MX: mcli}}
	ctx := context.Background()

	var schemaResp datasource.SchemaResponse
	ds.Schema(ctx, datasource.SchemaRequest{}, &schemaResp)
	if schemaResp.Diagnostics.HasError() {
		t.Fatalf("schema: %v", schemaResp.Diagnostics)
	}

	cfg := tfsdk.State{Schema: schemaResp.Schema}
	if diags := cfg.Set(ctx, &roomDataSourceModel{
		Alias:     types.StringValue("#team:example.com"),
		RoomID:    types.StringNull(),
		Servers:   types.ListNull(types.StringType),
		Name:      types.StringNull(),
		Topic:     types.StringNull(),
		AvatarURL: types.StringNull(),
	}); diags.HasError() {
		t.Fatalf("building config: %v", diags)
	}

	resp := datasource.ReadResponse{State: tfsdk.State{Schema: schemaResp.Schema}}
	ds.Read(ctx, datasource.ReadRequest{
		Config: tfsdk.Config(cfg),
	}, &resp)
	return resp.State, handler, diagnosticsRecorder{d: resp.Diagnostics}
}

func attrString(t *testing.T, st tfsdk.State, name string) types.String {
	t.Helper()
	var v types.String
	if diags := st.GetAttribute(context.Background(), path.Root(name), &v); diags.HasError() {
		t.Fatalf("reading %s: %v", name, diags)
	}
	return v
}

// TestRoomDataSourceReportsWhatItCannotRead is the regression test for issue
// #60.
//
// The three state reads discarded their error, so a gateway restart came back
// as a null name and a null topic. Those flow into whatever consumes them, and
// a plan that removes a room's name because of a transient failure looks exactly
// like one that removes it on purpose.
func TestRoomDataSourceReportsWhatItCannotRead(t *testing.T) {
	cases := []struct {
		name      string
		statuses  map[string]int
		wantError bool
		wantName  string // "" means null
	}{
		{
			name:     "every read succeeds",
			statuses: nil,
			wantName: "Ops",
		},
		{
			// The documented case: a homeserver will not show room state to
			// someone who is not in the room. Synapse answers 403 M_FORBIDDEN
			// from check_user_in_room_or_world_readable.
			name:     "a refusal leaves the attribute null",
			statuses: map[string]int{"m.room.name": http.StatusForbidden},
		},
		{
			// getState already absorbs this, so a room that sets no name is
			// not an error. The row pins that it stays that way.
			name:     "a room with no name event is not an error",
			statuses: map[string]int{"m.room.name": http.StatusNotFound},
		},
		{
			name:      "a gateway error is reported",
			statuses:  map[string]int{"m.room.name": http.StatusBadGateway},
			wantError: true,
		},
		{
			name:      "an exhausted rate limit is reported",
			statuses:  map[string]int{"m.room.name": http.StatusTooManyRequests},
			wantError: true,
		},
		{
			// Not only the first read is guarded.
			name:      "a failure on the second read is reported",
			statuses:  map[string]int{"m.room.topic": http.StatusInternalServerError},
			wantError: true,
		},
		{
			name:      "a failure on the third read is reported",
			statuses:  map[string]int{"m.room.avatar": http.StatusServiceUnavailable},
			wantError: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, _, rec := readRoomData(t, c.statuses)
			if got := rec.d.HasError(); got != c.wantError {
				t.Fatalf("HasError = %v, want %v (%v)", got, c.wantError, rec.d)
			}
			if c.wantError {
				// Nothing is written after a failed read, so no half-filled
				// object reaches a configuration that consumes it.
				if !st.Raw.IsNull() {
					t.Errorf("state was set despite a failed read")
				}
				return
			}
			name := attrString(t, st, "name")
			if c.wantName == "" {
				if !name.IsNull() {
					t.Errorf("name = %v, want null", name)
				}
				return
			}
			if name.ValueString() != c.wantName {
				t.Errorf("name = %q, want %q", name.ValueString(), c.wantName)
			}
		})
	}
}

// TestRoomDataSourceStopsAfterOneFailure keeps a single outage to a single
// diagnostic. All three reads hit the same homeserver, so without the guard one
// gateway restart reports the same failure three times.
func TestRoomDataSourceStopsAfterOneFailure(t *testing.T) {
	st, server, rec := readRoomData(t, map[string]int{
		"m.room.name":   http.StatusBadGateway,
		"m.room.topic":  http.StatusBadGateway,
		"m.room.avatar": http.StatusBadGateway,
	})
	if !rec.d.HasError() {
		t.Fatal("want an error")
	}
	if len(rec.d) != 1 {
		t.Errorf("got %d diagnostics, want 1: %v", len(rec.d), rec.d)
	}
	if !strings.Contains(rec.d[0].Summary(), "m.room.name") {
		t.Errorf("the error must name the event that failed; got %q", rec.d[0].Summary())
	}
	// The reads after the failure are not attempted at all.
	if want := []string{"resolve", "m.room.member", "m.room.name"}; strings.Join(server.seen, ",") != strings.Join(want, ",") {
		t.Errorf("requests = %v, want %v", server.seen, want)
	}
	if !st.Raw.IsNull() {
		t.Errorf("state was set despite a failed read")
	}
}

// TestRoomDataSourceIgnoresStaleState covers an account that left the room. A
// homeserver answers it with the state at the time it left, so the name it gets
// is old and looks current. The account's own membership shows the case.
func TestRoomDataSourceIgnoresStaleState(t *testing.T) {
	const three = "m.room.name,m.room.topic,m.room.avatar"
	cases := []struct {
		name       string
		membership string
		statuses   map[string]int
		wantError  string // a substring of the summary of the error, or "" for none
		wantName   string // "" means null
		wantReads  string // the state reads after the resolve
	}{
		{
			name:       "a member reads the values",
			membership: "join",
			wantName:   "Ops",
			wantReads:  "m.room.member," + three,
		},
		{
			// Synapse answers an account that left with the state at its leave
			// event, and refuses it /joined_members.
			name:       "an account that left gets null, and no read is made",
			membership: "leave",
			statuses:   map[string]int{"joined_members": http.StatusForbidden},
			wantReads:  "m.room.member,joined_members",
		},
		{
			// Synapse serves the current state of a world_readable room to an
			// account that left and forgot it, and answers /joined_members.
			name:       "an account that left reads the values when the homeserver confirms them",
			membership: "leave",
			statuses:   map[string]int{"joined_members": http.StatusOK},
			wantName:   "Ops",
			wantReads:  "m.room.member,joined_members," + three,
		},
		{
			// A world_readable room shows its state to an account that was
			// never in it, and that state is current.
			name:       "an account that was never in the room reads the values",
			membership: "join",
			statuses:   map[string]int{"m.room.member": http.StatusNotFound},
			wantName:   "Ops",
			wantReads:  "m.room.member," + three,
		},
		{
			// Synapse shows a banned account the current state of a
			// world_readable room, and answers it /joined_members.
			name:       "a banned account reads the values when the homeserver confirms them",
			membership: "ban",
			statuses:   map[string]int{"joined_members": http.StatusOK},
			wantName:   "Ops",
			wantReads:  "m.room.member,joined_members," + three,
		},
		{
			// Another homeserver can answer a banned account with the state at
			// its ban event.
			name:       "a banned account that the homeserver does not confirm gets null",
			membership: "ban",
			statuses:   map[string]int{"joined_members": http.StatusForbidden},
			wantReads:  "m.room.member,joined_members",
		},
		{
			// The three reads would be refused the same way.
			name:       "a refusal gives null, and no read is made",
			membership: "join",
			statuses:   map[string]int{"m.room.member": http.StatusForbidden},
			wantReads:  "m.room.member",
		},
		{
			name:       "any other failure is an error",
			membership: "join",
			statuses:   map[string]int{"m.room.member": http.StatusBadGateway},
			wantError:  "m.room.member",
			wantReads:  "m.room.member",
		},
		{
			name:       "a failed check is an error",
			membership: "invite",
			statuses:   map[string]int{"joined_members": http.StatusBadGateway},
			wantError:  "/joined_members",
			wantReads:  "m.room.member,joined_members",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, server, rec := readRoomDataAs(t, c.statuses, c.membership)
			if got := strings.Join(server.seen[1:], ","); got != c.wantReads {
				t.Errorf("reads = %s, want %s", got, c.wantReads)
			}
			if got, want := rec.d.HasError(), c.wantError != ""; got != want {
				t.Fatalf("HasError = %v, want %v (%v)", got, want, rec.d)
			}
			if c.wantError != "" {
				if !strings.Contains(rec.d[0].Summary(), c.wantError) {
					t.Errorf("the error must name %s; got %q", c.wantError, rec.d[0].Summary())
				}
				if !st.Raw.IsNull() {
					t.Errorf("state was set despite a failed read")
				}
				return
			}
			if got := attrString(t, st, "room_id").ValueString(); got != "!room:example.com" {
				t.Errorf("room_id = %q, want it resolved in every case", got)
			}
			name := attrString(t, st, "name")
			topic := attrString(t, st, "topic")
			if c.wantName == "" {
				if !name.IsNull() || !topic.IsNull() {
					t.Errorf("name = %v, topic = %v, want null", name, topic)
				}
				return
			}
			if name.ValueString() != c.wantName {
				t.Errorf("name = %q, want %q", name.ValueString(), c.wantName)
			}
		})
	}
}

// TestAccRoomData_LeftRoomGivesNull is the end-to-end case of
// TestRoomDataSourceIgnoresStaleState. It also pins the assumption behind it:
// Synapse answers an account that left with the name the room had at that
// time, and no error, and refuses it /joined_members. If Synapse refused the
// name instead, the attributes would be null anyway, and the membership check
// would only save requests.
func TestAccRoomData_LeftRoomGivesNull(t *testing.T) {
	testAccSkipUnlessAcc(t)
	testAccPreCheck(t)
	ctx := context.Background()
	c := testAccClient(t)
	const roomName = "tf-acc-room-data-left"
	localpart := acctest.RandomWithPrefix("tf-acc-room-data-left")
	created, err := c.MX.CreateRoom(ctx, &mautrix.ReqCreateRoom{
		Name:          roomName,
		Topic:         "stale",
		Preset:        "private_chat",
		RoomAliasName: localpart,
	})
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	// The alias resolves after the account leaves, so it outlives the test
	// unless it is removed. Its creator may remove it.
	alias := id.NewRoomAlias(localpart, homeserverFromMXID(string(c.MX.UserID)))
	t.Cleanup(func() { _, _ = c.MX.DeleteAlias(context.Background(), alias) })
	if _, err := c.MX.LeaveRoom(ctx, created.RoomID); err != nil {
		t.Fatalf("LeaveRoom: %v", err)
	}

	var name event.RoomNameEventContent
	if err := c.MX.StateEvent(ctx, created.RoomID, event.StateRoomName, "", &name); err != nil || name.Name != roomName {
		t.Fatalf("Synapse no longer answers an account that left with the old state (name %q, error %v). "+
			"Check whether the membership check of the matrix_room data source is still needed.", name.Name, err)
	}

	const ds = "data.matrix_room.left"
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: fmt.Sprintf(`
terraform {
  required_providers {
    matrix = { source = "raspbeguy/matrix" }
  }
}

provider "matrix" {}

data "matrix_room" "left" {
  alias = %q
}
`, alias),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(ds, "room_id", string(created.RoomID)),
					resource.TestCheckNoResourceAttr(ds, "name"),
					resource.TestCheckNoResourceAttr(ds, "topic"),
				),
			},
		},
	})
}
