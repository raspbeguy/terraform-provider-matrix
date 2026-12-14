package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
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
	"maunium.net/go/mautrix/synapseadmin"
)

const membersTestCaller = "@bot:example.com"

// membersServer answers /members with one m.room.member event per entry of
// memberships, or with status when it is not 200. It answers /joined_members
// with joinedStatus, and a request there when joinedStatus is 0 is an error.
type membersServer struct {
	t            *testing.T
	status       int
	memberships  map[string]string
	joinedStatus int
	queries      []string
	joinedCalls  int
}

func (s *membersServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/_matrix/client/v3/rooms/!room:example.com/joined_members" {
		s.joinedCalls++
		if s.joinedStatus == 0 {
			s.t.Errorf("unexpected request to /joined_members")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		writeScripted(w, s.joinedStatus, `{"joined":{}}`)
		return
	}
	if r.URL.Path != "/_matrix/client/v3/rooms/!room:example.com/members" {
		s.t.Errorf("unexpected request to %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	s.queries = append(s.queries, r.URL.RawQuery)
	if s.status != http.StatusOK {
		writeScripted(w, s.status, "")
		return
	}
	chunk := []map[string]any{
		// Not a member event, so not a member. A homeserver does not send
		// this, and the row pins that the filter is on the type.
		{"type": "m.room.name", "state_key": "", "content": map[string]any{"name": "Ops"}},
	}
	for user, membership := range s.memberships {
		chunk = append(chunk, map[string]any{
			"type": "m.room.member", "state_key": user, "sender": user,
			"event_id": "$" + strings.Trim(user, "@"), "room_id": "!room:example.com",
			"content": map[string]any{"membership": membership, "displayname": "x"},
		})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"chunk": chunk})
}

// writeScripted answers with body when status is 200, and with a Matrix error
// otherwise.
func writeScripted(w http.ResponseWriter, status int, body string) {
	if status == http.StatusOK {
		_, _ = w.Write([]byte(body))
		return
	}
	errcode := "M_UNKNOWN"
	if status == http.StatusForbidden {
		errcode = "M_FORBIDDEN"
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"errcode":"` + errcode + `","error":"server said no"}`))
}

// readRoomMembersData drives the data source against a scripted server.
func readRoomMembersData(t *testing.T, srvState *membersServer) (tfsdk.State, diagnosticsRecorder) {
	t.Helper()
	srvState.t = t
	srv := httptest.NewServer(srvState)
	defer srv.Close()

	mcli, err := mautrix.NewClient(srv.URL, membersTestCaller, "token")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	mcli.DefaultHTTPRetries = 0

	ds := &roomMembersDataSource{client: &Client{MX: mcli}}
	ctx := context.Background()

	var schemaResp datasource.SchemaResponse
	ds.Schema(ctx, datasource.SchemaRequest{}, &schemaResp)
	if schemaResp.Diagnostics.HasError() {
		t.Fatalf("schema: %v", schemaResp.Diagnostics)
	}

	cfg := tfsdk.State{Schema: schemaResp.Schema}
	if diags := cfg.Set(ctx, &roomMembersDataSourceModel{
		RoomID:  types.StringValue("!room:example.com"),
		Members: types.MapNull(types.StringType),
		Joined:  types.SetNull(types.StringType),
	}); diags.HasError() {
		t.Fatalf("building config: %v", diags)
	}

	resp := datasource.ReadResponse{State: tfsdk.State{Schema: schemaResp.Schema}}
	ds.Read(ctx, datasource.ReadRequest{Config: tfsdk.Config(cfg)}, &resp)
	return resp.State, diagnosticsRecorder{d: resp.Diagnostics}
}

func TestRoomMembersDataSource(t *testing.T) {
	everyMembership := map[string]string{
		membersTestCaller:     "join",
		"@alice:example.com":  "join",
		"@bob:example.com":    "invite",
		"@carol:example.org":  "knock",
		"@dave:example.org":   "ban",
		"@erin:example.com":   "leave",
		"@frank:example.net":  "join",
		"@gloria:example.net": "leave",
	}
	cases := []struct {
		name         string
		status       int
		memberships  map[string]string
		joinedStatus int    // the answer of /joined_members; 0 means it must not be asked
		wantErr      string // a substring of the error, or "" for none
		wantMembers  map[string]string
		wantJoined   []string
	}{
		{
			name:        "every membership but leave is listed",
			status:      http.StatusOK,
			memberships: everyMembership,
			wantMembers: map[string]string{
				membersTestCaller:    "join",
				"@alice:example.com": "join",
				"@bob:example.com":   "invite",
				"@carol:example.org": "knock",
				"@dave:example.org":  "ban",
				"@frank:example.net": "join",
			},
			wantJoined: []string{membersTestCaller, "@alice:example.com", "@frank:example.net"},
		},
		{
			// A world_readable room shows its members to an account that was
			// never in it. The list is current, so it is not an error.
			name:        "an account that was never in the room reads a current list",
			status:      http.StatusOK,
			memberships: map[string]string{"@alice:example.com": "join"},
			wantMembers: map[string]string{"@alice:example.com": "join"},
			wantJoined:  []string{"@alice:example.com"},
		},
		{
			name:        "an empty room gives empty values, not null ones",
			status:      http.StatusOK,
			memberships: map[string]string{},
			wantMembers: map[string]string{},
			wantJoined:  []string{},
		},
		{
			// Synapse answers an account that left with the state at its leave
			// event, and refuses it /joined_members. A check would pass on
			// that list.
			name:         "an account that left reads a stale list",
			status:       http.StatusOK,
			memberships:  map[string]string{membersTestCaller: "leave", "@alice:example.com": "join"},
			joinedStatus: http.StatusForbidden,
			wantErr:      `@bot:example.com is not in !room:example.com: its membership is "leave"`,
		},
		{
			// Another homeserver can answer a banned account the same way.
			name:         "a banned account that the homeserver does not confirm is an error",
			status:       http.StatusOK,
			memberships:  map[string]string{membersTestCaller: "ban", "@alice:example.com": "join"},
			joinedStatus: http.StatusForbidden,
			wantErr:      `its membership is "ban"`,
		},
		{
			// Synapse serves the current state to an account that left and
			// forgot a world_readable room, and answers /joined_members. The
			// account's own leave is still in that state.
			name:         "an account that left reads a current list when the homeserver confirms it",
			status:       http.StatusOK,
			memberships:  map[string]string{membersTestCaller: "leave", "@alice:example.com": "join"},
			joinedStatus: http.StatusOK,
			wantMembers:  map[string]string{"@alice:example.com": "join"},
			wantJoined:   []string{"@alice:example.com"},
		},
		{
			name:         "a failed check is an error",
			status:       http.StatusOK,
			memberships:  map[string]string{membersTestCaller: "invite"},
			joinedStatus: http.StatusBadGateway,
			wantErr:      "could not check whether the homeserver shows the current state",
		},
		{
			name:    "a refusal is an error, not an empty list",
			status:  http.StatusForbidden,
			wantErr: "Make " + membersTestCaller + " join the room",
		},
		{
			name:    "any other failure is an error",
			status:  http.StatusInternalServerError,
			wantErr: "server said no",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &membersServer{status: tc.status, memberships: tc.memberships, joinedStatus: tc.joinedStatus}
			st, diags := readRoomMembersData(t, srv)

			// The caller's own leave is the only sign of a stale list, so the
			// request must not filter leave out.
			for _, q := range srv.queries {
				if q != "" {
					t.Errorf("request query = %q, want none", q)
				}
			}

			if tc.wantErr != "" {
				if !diags.d.HasError() {
					t.Fatalf("want an error with %q, got none", tc.wantErr)
				}
				if !strings.Contains(fmt.Sprint(diags.d), tc.wantErr) {
					t.Errorf("error %v does not contain %q", diags.d, tc.wantErr)
				}
				// Nothing reaches state from a failed read.
				if !st.Raw.IsNull() {
					t.Errorf("state was set after a failed read")
				}
				return
			}
			if diags.d.HasError() {
				t.Fatalf("unexpected error: %v", diags.d)
			}

			var members map[string]string
			if d := st.GetAttribute(context.Background(), path.Root("members"), &members); d.HasError() {
				t.Fatalf("reading members: %v", d)
			}
			if members == nil {
				t.Fatalf("members is null")
			}
			if fmt.Sprint(members) != fmt.Sprint(tc.wantMembers) {
				t.Errorf("members = %v, want %v", members, tc.wantMembers)
			}

			var joined []string
			if d := st.GetAttribute(context.Background(), path.Root("joined"), &joined); d.HasError() {
				t.Fatalf("reading joined: %v", d)
			}
			if joined == nil {
				t.Fatalf("joined is null")
			}
			sort.Strings(joined)
			want := append([]string(nil), tc.wantJoined...)
			sort.Strings(want)
			if fmt.Sprint(joined) != fmt.Sprint(want) {
				t.Errorf("joined = %v, want %v", joined, want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Acceptance
// ---------------------------------------------------------------------------

// The banned user is remote and need not exist: a ban is an event in the room,
// and the homeserver sends it only to the servers in the room. An invite would
// need the target's server to answer, and the CI homeserver has one account.
const testAccMembersBanned = "@tf-acc-banned:example.invalid"

// testAccRoomMembersConfig has no check block. A data source in a check block
// shows in every plan as "will be read during apply", so the plan after an
// apply is never empty and the harness fails the step.
func testAccRoomMembersConfig() string {
	return fmt.Sprintf(`
terraform {
  required_providers {
    matrix = { source = "raspbeguy/matrix" }
  }
}

provider "matrix" {}

resource "matrix_room" "test" {
  name         = "tf-acc-room-members"
  preset       = "private_chat"
  room_version = "11"
}

resource "matrix_space" "test" {
  name         = "tf-acc-room-members-space"
  preset       = "private_chat"
  room_version = "11"
}

resource "matrix_room_member" "banned" {
  room_id    = matrix_room.test.id
  user_id    = %[1]q
  membership = "ban"
}

data "matrix_room_members" "room" {
  room_id    = matrix_room.test.id
  depends_on = [matrix_room_member.banned]
}

data "matrix_room_members" "space" {
  room_id = matrix_space.test.id
}
`, testAccMembersBanned)
}

func TestAccRoomMembers(t *testing.T) {
	testAccSkipUnlessAcc(t)
	caller := testAccUserID(t)
	config := testAccRoomMembersConfig()

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("data.matrix_room_members.room", "members.%", "2"),
					resource.TestCheckResourceAttr("data.matrix_room_members.room", "members."+caller, "join"),
					resource.TestCheckResourceAttr("data.matrix_room_members.room", "members."+testAccMembersBanned, "ban"),
					resource.TestCheckResourceAttr("data.matrix_room_members.room", "joined.#", "1"),
					resource.TestCheckTypeSetElemAttr("data.matrix_room_members.room", "joined.*", caller),
					// A space is a room, and it has its own members.
					resource.TestCheckResourceAttr("data.matrix_room_members.space", "members.%", "1"),
					resource.TestCheckResourceAttr("data.matrix_room_members.space", "members."+caller, "join"),
					resource.TestCheckTypeSetElemAttr("data.matrix_room_members.space", "joined.*", caller),
				),
			},
			{Config: config, PlanOnly: true},
		},
	})
}

// TestAccRoomMembers_LeftRoomIsAnError pins the assumptions the stale-list
// check rests on: Synapse answers an account that left with the members at the
// time it left, that list holds the account's own leave, and Synapse refuses
// that account /joined_members. If Synapse answered /members with 403 instead,
// the error would name the refusal, and this test would fail on the pattern.
func TestAccRoomMembers_LeftRoomIsAnError(t *testing.T) {
	testAccSkipUnlessAcc(t)
	testAccPreCheck(t)
	c := testAccClient(t)
	ctx := context.Background()
	created, err := c.MX.CreateRoom(ctx, &mautrix.ReqCreateRoom{
		Name:   "tf-acc-room-members-left",
		Preset: "private_chat",
	})
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	if _, err := c.MX.LeaveRoom(ctx, created.RoomID); err != nil {
		t.Fatalf("LeaveRoom: %v", err)
	}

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

data "matrix_room_members" "left" {
  room_id = %q
}
`, created.RoomID),
				ExpectError: regexp.MustCompile(`its\s+membership\s+is\s+"leave"`),
			},
		},
	})
}

// TestAccRoomMembers_ForgottenWorldReadableRoom pins the other side: an account
// that left and forgot a world_readable room gets the current members from
// Synapse, with its own leave still in them, and Synapse answers it
// /joined_members. So the list is accepted.
//
// Another local account stays in the room. When no account of a homeserver is
// left in a room, Synapse no longer keeps its current state, and refuses to
// show it. The test account is a Synapse admin, so it creates that account
// through the admin API.
func TestAccRoomMembers_ForgottenWorldReadableRoom(t *testing.T) {
	testAccSkipUnlessAcc(t)
	testAccPreCheck(t)
	c := testAccClient(t)
	ctx := context.Background()
	admin := &synapseadmin.Client{Client: c.MX}
	keeper := id.UserID("@" + acctest.RandomWithPrefix("tf-acc-keeper") + ":" + homeserverFromMXID(testAccUserID(t)))
	if err := admin.CreateOrModifyAccount(ctx, keeper, synapseadmin.ReqCreateOrModifyAccount{}); err != nil {
		t.Fatalf("creating %s through the Synapse admin API: %v", keeper, err)
	}
	created, err := c.MX.CreateRoom(ctx, &mautrix.ReqCreateRoom{
		Name:   "tf-acc-room-members-forgotten",
		Preset: "public_chat",
	})
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	if _, err := c.MX.SendStateEvent(ctx, created.RoomID, event.StateHistoryVisibility, "",
		map[string]any{"history_visibility": "world_readable"}); err != nil {
		t.Fatalf("making the room world_readable: %v", err)
	}
	if err := admin.JoinUserToRoom(ctx, created.RoomID, synapseadmin.ReqJoinUserToRoom{UserID: keeper}); err != nil {
		t.Fatalf("making %s join the room: %v", keeper, err)
	}
	if _, err := c.MX.LeaveRoom(ctx, created.RoomID); err != nil {
		t.Fatalf("LeaveRoom: %v", err)
	}
	if _, err := c.MX.ForgetRoom(ctx, created.RoomID); err != nil {
		t.Fatalf("ForgetRoom: %v", err)
	}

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

data "matrix_room_members" "forgotten" {
  room_id = %q
}
`, created.RoomID),
				// The account's own leave is not a member.
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("data.matrix_room_members.forgotten", "members.%", "1"),
					resource.TestCheckResourceAttr("data.matrix_room_members.forgotten", "members."+string(keeper), "join"),
					resource.TestCheckResourceAttr("data.matrix_room_members.forgotten", "joined.#", "1"),
					resource.TestCheckTypeSetElemAttr("data.matrix_room_members.forgotten", "joined.*", string(keeper)),
				),
			},
		},
	})
}
