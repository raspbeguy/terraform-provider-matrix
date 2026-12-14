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
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"maunium.net/go/mautrix"
)

const childrenTestCaller = "@bot:example.com"

// spaceStateServer answers GET /state for one space with the events it holds,
// or with status when it is not 200. It answers GET /joined_members with
// joinedStatus, and a request there when joinedStatus is 0 is an error.
type spaceStateServer struct {
	t            *testing.T
	status       int
	events       []map[string]any
	joinedStatus int
}

func (s *spaceStateServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodGet && r.URL.Path == "/_matrix/client/v3/rooms/!space:example.com/joined_members" {
		if s.joinedStatus == 0 {
			s.t.Errorf("unexpected request to /joined_members")
			s.fail(w, http.StatusInternalServerError)
			return
		}
		if s.joinedStatus != http.StatusOK {
			s.fail(w, s.joinedStatus)
			return
		}
		_, _ = w.Write([]byte(`{"joined":{}}`))
		return
	}
	if r.Method != http.MethodGet || r.URL.Path != "/_matrix/client/v3/rooms/!space:example.com/state" {
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if s.status != http.StatusOK {
		s.fail(w, s.status)
		return
	}
	_ = json.NewEncoder(w).Encode(s.events)
}

// fail answers with a Matrix error for status.
func (s *spaceStateServer) fail(w http.ResponseWriter, status int) {
	errcode := "M_UNKNOWN"
	if status == http.StatusForbidden {
		errcode = "M_FORBIDDEN"
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"errcode":"` + errcode + `","error":"server said no"}`))
}

func stateEvent(evtType, stateKey string, content any) map[string]any {
	return map[string]any{
		"type": evtType, "state_key": stateKey, "content": content,
		"sender": childrenTestCaller, "event_id": "$" + evtType + stateKey, "room_id": "!space:example.com",
	}
}

func spaceCreate() map[string]any {
	return stateEvent("m.room.create", "", map[string]any{"type": "m.space", "room_version": "11"})
}

func callerMember(membership string) map[string]any {
	return stateEvent("m.room.member", childrenTestCaller, map[string]any{"membership": membership})
}

// readSpaceChildrenData drives the data source against a scripted server.
func readSpaceChildrenData(t *testing.T, srvState *spaceStateServer) (tfsdk.State, diagnosticsRecorder) {
	t.Helper()
	srvState.t = t
	srv := httptest.NewServer(srvState)
	defer srv.Close()

	mcli, err := mautrix.NewClient(srv.URL, childrenTestCaller, "token")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	mcli.DefaultHTTPRetries = 0

	ds := &spaceChildrenDataSource{client: &Client{MX: mcli}}
	ctx := context.Background()

	var schemaResp datasource.SchemaResponse
	ds.Schema(ctx, datasource.SchemaRequest{}, &schemaResp)
	if schemaResp.Diagnostics.HasError() {
		t.Fatalf("schema: %v", schemaResp.Diagnostics)
	}

	cfg := tfsdk.State{Schema: schemaResp.Schema}
	if diags := cfg.Set(ctx, &spaceChildrenDataSourceModel{
		SpaceID:  types.StringValue("!space:example.com"),
		RoomIDs:  types.SetNull(types.StringType),
		Children: types.MapNull(spaceChildEntryType),
	}); diags.HasError() {
		t.Fatalf("building config: %v", diags)
	}

	resp := datasource.ReadResponse{State: tfsdk.State{Schema: schemaResp.Schema}}
	ds.Read(ctx, datasource.ReadRequest{Config: tfsdk.Config(cfg)}, &resp)
	return resp.State, diagnosticsRecorder{d: resp.Diagnostics}
}

// childSummary renders one entry in a form that is easy to compare.
type childSummary struct {
	Via       string
	Order     string // "<null>" for null
	Suggested bool
}

func TestSpaceChildrenDataSource(t *testing.T) {
	cases := []struct {
		name         string
		status       int
		events       []map[string]any
		joinedStatus int    // the answer of /joined_members; 0 means it must not be asked
		wantErr      string // a substring of the error, or "" for none
		wantChildren map[string]childSummary
	}{
		{
			name:   "valid links are listed, the others are not",
			status: http.StatusOK,
			events: []map[string]any{
				spaceCreate(),
				callerMember("join"),
				// A member event of another user is not the caller's.
				stateEvent("m.room.member", "@alice:example.com", map[string]any{"membership": "leave"}),
				stateEvent("m.space.child", "!full:example.com", map[string]any{
					"via": []string{"b.example.com", "a.example.com"}, "order": "a", "suggested": true,
				}),
				stateEvent("m.space.child", "!plain:example.com", map[string]any{"via": []string{"example.com"}}),
				// Fields of the wrong type are ignored, not the link.
				stateEvent("m.space.child", "!odd:example.com", map[string]any{
					"via": []string{"example.com"}, "order": 7, "suggested": "yes",
				}),
				stateEvent("m.space.child", "!nullorder:example.com", map[string]any{
					"via": []string{"example.com"}, "order": nil,
				}),
				// The specification: 1 to 50 characters from \x20 to \x7E.
				// Clients ignore any other order, not the link.
				stateEvent("m.space.child", "!longestorder:example.com", map[string]any{
					"via": []string{"example.com"}, "order": " " + strings.Repeat("~", 49),
				}),
				stateEvent("m.space.child", "!longorder:example.com", map[string]any{
					"via": []string{"example.com"}, "order": strings.Repeat("a", 51),
				}),
				stateEvent("m.space.child", "!emptyorder:example.com", map[string]any{
					"via": []string{"example.com"}, "order": "",
				}),
				stateEvent("m.space.child", "!tabbedorder:example.com", map[string]any{
					"via": []string{"example.com"}, "order": "a\tb",
				}),
				stateEvent("m.space.child", "!accentedorder:example.com", map[string]any{
					"via": []string{"example.com"}, "order": "\u00e9",
				}),
				stateEvent("m.space.child", "!delorder:example.com", map[string]any{
					"via": []string{"example.com"}, "order": "a\x7f",
				}),
				// How matrix_space_child removes a link.
				stateEvent("m.space.child", "!removed:example.com", map[string]any{}),
				stateEvent("m.space.child", "!emptyvia:example.com", map[string]any{"via": []string{}, "order": "b"}),
				stateEvent("m.space.child", "!nullvia:example.com", map[string]any{"via": nil}),
				stateEvent("m.space.child", "!stringvia:example.com", map[string]any{"via": "example.com"}),
				stateEvent("m.space.child", "!nullserver:example.com", map[string]any{"via": []any{"example.com", nil}}),
				stateEvent("m.space.child", "!numberserver:example.com", map[string]any{"via": []any{"example.com", 1}}),
				stateEvent("m.space.child", "", map[string]any{"via": []string{"example.com"}}),
				// A parent link is not a child.
				stateEvent("m.space.parent", "!parent:example.com", map[string]any{"via": []string{"example.com"}}),
			},
			wantChildren: map[string]childSummary{
				"!full:example.com":          {Via: "b.example.com,a.example.com", Order: "a", Suggested: true},
				"!plain:example.com":         {Via: "example.com", Order: "<null>"},
				"!odd:example.com":           {Via: "example.com", Order: "<null>"},
				"!nullorder:example.com":     {Via: "example.com", Order: "<null>"},
				"!longestorder:example.com":  {Via: "example.com", Order: " " + strings.Repeat("~", 49)},
				"!longorder:example.com":     {Via: "example.com", Order: "<null>"},
				"!emptyorder:example.com":    {Via: "example.com", Order: "<null>"},
				"!tabbedorder:example.com":   {Via: "example.com", Order: "<null>"},
				"!accentedorder:example.com": {Via: "example.com", Order: "<null>"},
				"!delorder:example.com":      {Via: "example.com", Order: "<null>"},
			},
		},
		{
			name:         "a space with no children gives empty values, not null ones",
			status:       http.StatusOK,
			events:       []map[string]any{spaceCreate(), callerMember("join")},
			wantChildren: map[string]childSummary{},
		},
		{
			// A world_readable space shows its state to an account that was
			// never in it. The state is current, so it is not an error.
			name:   "an account that was never in the space reads current state",
			status: http.StatusOK,
			events: []map[string]any{
				spaceCreate(),
				stateEvent("m.space.child", "!plain:example.com", map[string]any{"via": []string{"example.com"}}),
			},
			wantChildren: map[string]childSummary{"!plain:example.com": {Via: "example.com", Order: "<null>"}},
		},
		{
			// Synapse answers an account that left with the state at its leave
			// event, and refuses it /joined_members. A check would compare
			// children that are gone.
			name:         "an account that left reads stale state",
			status:       http.StatusOK,
			events:       []map[string]any{spaceCreate(), callerMember("leave")},
			joinedStatus: http.StatusForbidden,
			wantErr:      `is not in !space:example.com: its membership is "leave"`,
		},
		{
			name:         "a banned account that the homeserver does not confirm is an error",
			status:       http.StatusOK,
			events:       []map[string]any{spaceCreate(), callerMember("ban")},
			joinedStatus: http.StatusForbidden,
			wantErr:      `its membership is "ban"`,
		},
		{
			// Synapse serves the current state of a world_readable space to an
			// account that left and forgot it, and answers /joined_members.
			name:   "an account that left reads current state when the homeserver confirms it",
			status: http.StatusOK,
			events: []map[string]any{
				spaceCreate(),
				callerMember("leave"),
				stateEvent("m.space.child", "!plain:example.com", map[string]any{"via": []string{"example.com"}}),
			},
			joinedStatus: http.StatusOK,
			wantChildren: map[string]childSummary{"!plain:example.com": {Via: "example.com", Order: "<null>"}},
		},
		{
			name:   "a room is not a space",
			status: http.StatusOK,
			events: []map[string]any{
				stateEvent("m.room.create", "", map[string]any{"room_version": "11"}),
				callerMember("join"),
			},
			wantErr: "is a room, not a space",
		},
		{
			name:   "a room of another type is not a space",
			status: http.StatusOK,
			events: []map[string]any{
				stateEvent("m.room.create", "", map[string]any{"type": "org.example.board"}),
				callerMember("join"),
			},
			wantErr: "is a room, not a space",
		},
		{
			name:    "state without m.room.create is an error",
			status:  http.StatusOK,
			events:  []map[string]any{callerMember("join")},
			wantErr: "has no m.room.create event",
		},
		{
			name:    "a refusal is an error, not an empty list",
			status:  http.StatusForbidden,
			wantErr: "Make " + childrenTestCaller + " join the space",
		},
		{
			name:    "any other failure is an error",
			status:  http.StatusInternalServerError,
			wantErr: "server said no",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, diags := readSpaceChildrenData(t, &spaceStateServer{status: tc.status, events: tc.events, joinedStatus: tc.joinedStatus})

			if tc.wantErr != "" {
				if !diags.d.HasError() {
					t.Fatalf("want an error with %q, got none", tc.wantErr)
				}
				if !strings.Contains(fmt.Sprint(diags.d), tc.wantErr) {
					t.Errorf("error %v does not contain %q", diags.d, tc.wantErr)
				}
				if !st.Raw.IsNull() {
					t.Errorf("state was set after a failed read")
				}
				return
			}
			if diags.d.HasError() {
				t.Fatalf("unexpected error: %v", diags.d)
			}

			ctx := context.Background()
			var roomIDs []string
			if d := st.GetAttribute(ctx, path.Root("room_ids"), &roomIDs); d.HasError() {
				t.Fatalf("reading room_ids: %v", d)
			}
			if roomIDs == nil {
				t.Fatalf("room_ids is null")
			}
			var children map[string]spaceChildEntryModel
			if d := st.GetAttribute(ctx, path.Root("children"), &children); d.HasError() {
				t.Fatalf("reading children: %v", d)
			}
			if children == nil {
				t.Fatalf("children is null")
			}

			got := map[string]childSummary{}
			for roomID, c := range children {
				order := "<null>"
				if !c.Order.IsNull() {
					order = c.Order.ValueString()
				}
				got[roomID] = childSummary{Via: strings.Join(c.Via, ","), Order: order, Suggested: c.Suggested}
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.wantChildren) {
				t.Errorf("children = %v, want %v", got, tc.wantChildren)
			}

			want := make([]string, 0, len(tc.wantChildren))
			for roomID := range tc.wantChildren {
				want = append(want, roomID)
			}
			sort.Strings(want)
			sort.Strings(roomIDs)
			if fmt.Sprint(roomIDs) != fmt.Sprint(want) {
				t.Errorf("room_ids = %v, want %v", roomIDs, want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Acceptance
// ---------------------------------------------------------------------------

// testAccSpaceChildrenConfig links two rooms under a space, or only the first
// one when withSecond is false. The data source depends on the links, so that
// it reads the space after they change.
func testAccSpaceChildrenConfig(viaServer string, withSecond bool) string {
	second := ""
	if withSecond {
		second = `
resource "matrix_space_child" "second" {
  parent_space_id = matrix_space.test.id
  child_room_id   = matrix_room.second.id
  via             = [local.via]
}
`
	}
	return fmt.Sprintf(`
terraform {
  required_providers {
    matrix = { source = "raspbeguy/matrix" }
  }
}

provider "matrix" {}

locals {
  via = %[1]q
}

resource "matrix_space" "test" {
  name         = "tf-acc-space-children"
  preset       = "private_chat"
  room_version = "11"
}

resource "matrix_room" "first" {
  name         = "tf-acc-space-children-first"
  preset       = "private_chat"
  room_version = "11"
}

resource "matrix_room" "second" {
  name         = "tf-acc-space-children-second"
  preset       = "private_chat"
  room_version = "11"
}

resource "matrix_space_child" "first" {
  parent_space_id = matrix_space.test.id
  child_room_id   = matrix_room.first.id
  via             = [local.via]
  order           = "a"
  suggested       = true
}
%[2]s
data "matrix_space_children" "test" {
  space_id   = matrix_space.test.id
  depends_on = [matrix_space_child.first%[3]s]
}
`, viaServer, second, map[bool]string{true: ", matrix_space_child.second", false: ""}[withSecond])
}

func TestAccSpaceChildren(t *testing.T) {
	testAccSkipUnlessAcc(t)
	via := homeserverFromMXID(testAccUserID(t))
	const ds = "data.matrix_space_children.test"

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: testAccSpaceChildrenConfig(via, true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(ds, "room_ids.#", "2"),
					resource.TestCheckTypeSetElemAttrPair(ds, "room_ids.*", "matrix_room.first", "id"),
					resource.TestCheckTypeSetElemAttrPair(ds, "room_ids.*", "matrix_room.second", "id"),
					resource.TestCheckResourceAttr(ds, "children.%", "2"),
					testAccCheckSpaceChild(ds, "matrix_room.first", via, "a", "true"),
					testAccCheckSpaceChild(ds, "matrix_room.second", via, "", "false"),
				),
			},
			{Config: testAccSpaceChildrenConfig(via, true), PlanOnly: true},
			// Destroying a link writes empty content. The event stays in the
			// state of the space, and the data source must leave it out. The
			// data source no longer depends on the removed link, so it reads
			// during the plan, before the destroy: the step after it checks.
			{Config: testAccSpaceChildrenConfig(via, false)},
			{
				Config: testAccSpaceChildrenConfig(via, false),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(ds, "room_ids.#", "1"),
					resource.TestCheckTypeSetElemAttrPair(ds, "room_ids.*", "matrix_room.first", "id"),
					resource.TestCheckResourceAttr(ds, "children.%", "1"),
				),
			},
		},
	})
}

// testAccCheckSpaceChild checks the entry of children for the room that
// roomResource names. An empty order means null.
func testAccCheckSpaceChild(ds, roomResource, via, order, suggested string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		room, ok := s.RootModule().Resources[roomResource]
		if !ok {
			return fmt.Errorf("%s not found in state", roomResource)
		}
		key := "children." + room.Primary.ID + "."
		checks := []resource.TestCheckFunc{
			resource.TestCheckResourceAttr(ds, key+"via.#", "1"),
			resource.TestCheckResourceAttr(ds, key+"via.0", via),
			resource.TestCheckResourceAttr(ds, key+"suggested", suggested),
		}
		if order == "" {
			checks = append(checks, resource.TestCheckNoResourceAttr(ds, key+"order"))
		} else {
			checks = append(checks, resource.TestCheckResourceAttr(ds, key+"order", order))
		}
		return resource.ComposeAggregateTestCheckFunc(checks...)(s)
	}
}

func TestAccSpaceChildren_RoomIsAnError(t *testing.T) {
	testAccSkipUnlessAcc(t)
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: `
terraform {
  required_providers {
    matrix = { source = "raspbeguy/matrix" }
  }
}

provider "matrix" {}

resource "matrix_room" "test" {
  name         = "tf-acc-space-children-not-a-space"
  preset       = "private_chat"
  room_version = "11"
}

data "matrix_space_children" "test" {
  space_id = matrix_room.test.id
}
`,
				ExpectError: regexp.MustCompile(`is\s+a\s+room,\s+not\s+a\s+space`),
			},
		},
	})
}

// TestAccSpaceChildren_LeftSpaceIsAnError pins the assumption the stale-state
// check rests on: Synapse answers an account that left with the state at the
// time it left, and that state holds the account's own leave. If Synapse
// answered 403 instead, the error would name the refusal, and this test would
// fail on the pattern.
func TestAccSpaceChildren_LeftSpaceIsAnError(t *testing.T) {
	testAccSkipUnlessAcc(t)
	testAccPreCheck(t)
	c := testAccClient(t)
	ctx := context.Background()
	created, err := c.MX.CreateRoom(ctx, &mautrix.ReqCreateRoom{
		Name:            "tf-acc-space-children-left",
		Preset:          "private_chat",
		CreationContent: map[string]any{"type": "m.space"},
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

data "matrix_space_children" "left" {
  space_id = %q
}
`, created.RoomID),
				ExpectError: regexp.MustCompile(`its\s+membership\s+is\s+"leave"`),
			},
		},
	})
}
