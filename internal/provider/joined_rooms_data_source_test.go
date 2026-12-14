package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"maunium.net/go/mautrix"
)

func TestJoinedRoomsDataSource(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		wantErr string
		want    []string
	}{
		{
			name:   "the joined rooms",
			status: http.StatusOK,
			body:   `{"joined_rooms":["!b:example.com","!a:example.com"]}`,
			want:   []string{"!a:example.com", "!b:example.com"},
		},
		{
			name:   "no room gives an empty set, not null",
			status: http.StatusOK,
			body:   `{"joined_rooms":[]}`,
			want:   []string{},
		},
		{
			// The specification requires joined_rooms: an answer without it is
			// broken, not an account in no room.
			name:    "a missing list is an error",
			status:  http.StatusOK,
			body:    `{}`,
			wantErr: "without a joined_rooms list",
		},
		{
			name:    "a null list is an error",
			status:  http.StatusOK,
			body:    `{"joined_rooms":null}`,
			wantErr: "without a joined_rooms list",
		},
		{
			name:    "a null answer is an error",
			status:  http.StatusOK,
			body:    `null`,
			wantErr: "without a joined_rooms list",
		},
		{
			name:    "a failure is an error, not an empty list",
			status:  http.StatusBadGateway,
			wantErr: "Failed to list the joined rooms",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method != http.MethodGet || r.URL.Path != "/_matrix/client/v3/joined_rooms" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if tc.status != http.StatusOK {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN","error":"server said no"}`))
					return
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			mcli, err := mautrix.NewClient(srv.URL, "@bot:example.com", "token")
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			mcli.DefaultHTTPRetries = 0
			ds := &joinedRoomsDataSource{client: &Client{MX: mcli}}

			ctx := context.Background()
			var schemaResp datasource.SchemaResponse
			ds.Schema(ctx, datasource.SchemaRequest{}, &schemaResp)
			resp := datasource.ReadResponse{State: tfsdk.State{Schema: schemaResp.Schema}}
			ds.Read(ctx, datasource.ReadRequest{Config: tfsdk.Config{Schema: schemaResp.Schema}}, &resp)

			if tc.wantErr != "" {
				if !resp.Diagnostics.HasError() || !strings.Contains(fmt.Sprint(resp.Diagnostics), tc.wantErr) {
					t.Fatalf("diagnostics = %v, want an error with %q", resp.Diagnostics, tc.wantErr)
				}
				if !resp.State.Raw.IsNull() {
					t.Errorf("state was set after a failed read")
				}
				return
			}
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected error: %v", resp.Diagnostics)
			}
			var got joinedRoomsDataSourceModel
			if d := resp.State.Get(ctx, &got); d.HasError() {
				t.Fatalf("reading state: %v", d)
			}
			if got.RoomIDs.IsNull() {
				t.Fatalf("room_ids is null")
			}
			var ids []string
			if d := got.RoomIDs.ElementsAs(ctx, &ids, false); d.HasError() {
				t.Fatalf("room_ids: %v", d)
			}
			sort.Strings(ids)
			if fmt.Sprint(ids) != fmt.Sprint(tc.want) {
				t.Errorf("room_ids = %v, want %v", ids, tc.want)
			}
		})
	}
}

// TestAccJoinedRooms lists a room that the account joined, and not a room that
// it left.
func TestAccJoinedRooms(t *testing.T) {
	testAccSkipUnlessAcc(t)
	testAccPreCheck(t)
	ctx := context.Background()
	c := testAccClient(t)
	left, err := c.MX.CreateRoom(ctx, &mautrix.ReqCreateRoom{Name: "tf-acc-joined-rooms-left", Preset: "private_chat"})
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	if _, err := c.MX.LeaveRoom(ctx, left.RoomID); err != nil {
		t.Fatalf("LeaveRoom: %v", err)
	}

	config := testAccTerraformHeader + `
resource "matrix_room" "joined" {
  name   = "tf-acc-joined-rooms"
  preset = "private_chat"
}

data "matrix_joined_rooms" "all" {
  depends_on = [matrix_room.joined]
}
`
	const ds = "data.matrix_joined_rooms.all"
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					func(s *terraform.State) error {
						joined := s.RootModule().Resources["matrix_room.joined"].Primary.ID
						return resource.TestCheckTypeSetElemAttr(ds, "room_ids.*", joined)(s)
					},
					func(s *terraform.State) error {
						attrs := s.RootModule().Resources[ds].Primary.Attributes
						for key, value := range attrs {
							if strings.HasPrefix(key, "room_ids.") && value == string(left.RoomID) {
								return fmt.Errorf("room_ids holds %s, which the account left", left.RoomID)
							}
						}
						return nil
					},
				),
			},
			{Config: config, PlanOnly: true},
		},
	})
}
