package provider

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	dschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	rschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

func TestAccountDataTypeValidator(t *testing.T) {
	cases := []struct {
		value   types.String
		wantErr string // a substring of the error, or "" for none
	}{
		{types.StringValue("m.direct"), ""},
		{types.StringValue("com.example.bot.config"), ""},
		{types.StringValue("m.fully_read"), "belongs to the homeserver"},
		{types.StringValue("m.push_rules"), "belongs to the homeserver"},
		// Destroy would erase these secrets for good.
		{types.StringValue("m.secret_storage.default_key"), "holds encryption secrets"},
		{types.StringValue("m.secret_storage.key.abc123"), "holds encryption secrets"},
		{types.StringValue("m.cross_signing.master"), "holds encryption secrets"},
		{types.StringValue("m.cross_signing.self_signing"), "holds encryption secrets"},
		{types.StringValue("m.cross_signing.user_signing"), "holds encryption secrets"},
		{types.StringValue("m.megolm_backup.v1"), "holds encryption secrets"},
		{types.StringValue("m.ignored_user_list"), ""},
		{types.StringValue(""), "must not be empty"},
		{types.StringNull(), ""},
		{types.StringUnknown(), ""},
	}
	for _, tc := range cases {
		var resp validator.StringResponse
		accountDataTypeValidator{}.ValidateString(context.Background(),
			validator.StringRequest{Path: path.Root("event_type"), ConfigValue: tc.value}, &resp)
		checkValidatorResult(t, tc.value.String(), resp, tc.wantErr)
	}
}

func TestRoomIDValidator(t *testing.T) {
	cases := []struct {
		value   types.String
		wantErr string
	}{
		{types.StringValue("!abc:example.com"), ""},
		{types.StringValue("!abc"), ""},
		{types.StringNull(), ""},
		{types.StringUnknown(), ""},
		// "" would reach the global account data.
		{types.StringValue(""), "Not a room ID"},
		{types.StringValue("!"), "Not a room ID"},
		{types.StringValue("abc:example.com"), "Not a room ID"},
		{types.StringValue("#ops:example.com"), "Not a room ID"},
	}
	for _, tc := range cases {
		var resp validator.StringResponse
		roomIDValidator{}.ValidateString(context.Background(),
			validator.StringRequest{Path: path.Root("room_id"), ConfigValue: tc.value}, &resp)
		checkValidatorResult(t, tc.value.String(), resp, tc.wantErr)
	}
}

func TestAccountDataContentValidator(t *testing.T) {
	cases := []struct {
		value   types.String
		wantErr string
	}{
		{types.StringValue(`{"a":1}`), ""},
		{types.StringValue(`{"ignored_users":{"@spam:example.org":{}}}`), ""},
		{types.StringValue(`{}`), "Empty account data"},
		{types.StringValue(` { } `), "Empty account data"},
		{types.StringValue(`null`), "must be a JSON object"},
		{types.StringValue(`[]`), "must be a JSON object"},
		{types.StringValue(`"text"`), "must be a JSON object"},
		{types.StringValue(`{"a":`), "not valid JSON"},
		{types.StringNull(), ""},
		{types.StringUnknown(), ""},
	}
	for _, tc := range cases {
		var resp validator.StringResponse
		accountDataContentValidator{}.ValidateString(context.Background(),
			validator.StringRequest{Path: path.Root("content_json"), ConfigValue: tc.value}, &resp)
		checkValidatorResult(t, tc.value.String(), resp, tc.wantErr)
	}
}

func checkValidatorResult(t *testing.T, value string, resp validator.StringResponse, wantErr string) {
	t.Helper()
	got := fmt.Sprint(resp.Diagnostics)
	switch {
	case wantErr == "" && resp.Diagnostics.HasError():
		t.Errorf("%s: unexpected error %s", value, got)
	case wantErr != "" && !resp.Diagnostics.HasError():
		t.Errorf("%s: want an error with %q, got none", value, wantErr)
	case wantErr != "" && !strings.Contains(got, wantErr):
		t.Errorf("%s: error %s does not contain %q", value, got, wantErr)
	}
}

func TestAccountDataSchemaHasValidators(t *testing.T) {
	carries := func(validators []validator.String, want any) bool {
		for _, v := range validators {
			if fmt.Sprintf("%T", v) == fmt.Sprintf("%T", want) {
				return true
			}
		}
		return false
	}

	var resp fwresource.SchemaResponse
	NewAccountDataResource().Schema(context.Background(), fwresource.SchemaRequest{}, &resp)
	for name, want := range map[string]any{
		"room_id":      roomIDValidator{},
		"event_type":   accountDataTypeValidator{},
		"content_json": accountDataContentValidator{},
	} {
		attr, ok := resp.Schema.Attributes[name]
		if !ok {
			t.Fatalf("no attribute %s", name)
		}
		if !carries(attr.(rschema.StringAttribute).Validators, want) {
			t.Errorf("resource: %s does not carry %T", name, want)
		}
	}

	var dsResp datasource.SchemaResponse
	NewAccountDataDataSource().Schema(context.Background(), datasource.SchemaRequest{}, &dsResp)
	attr, ok := dsResp.Schema.Attributes["room_id"]
	if !ok {
		t.Fatalf("data source: no attribute room_id")
	}
	if !carries(attr.(dschema.StringAttribute).Validators, roomIDValidator{}) {
		t.Errorf("data source: room_id does not carry roomIDValidator")
	}
}

func TestAccountDataID(t *testing.T) {
	cases := []struct {
		importID   string
		wantRoom   id.RoomID
		wantType   string
		roundTrips bool
	}{
		{"m.direct", "", "m.direct", true},
		{"!room:example.com|com.example.x", "!room:example.com", "com.example.x", true},
		// Only a room ID starts with "!".
		{"com.example|odd", "", "com.example|odd", true},
		{"!room:example.com|", "!room:example.com", "", false},
	}
	for _, tc := range cases {
		roomID, evtType := parseAccountDataID(tc.importID)
		if roomID != tc.wantRoom || evtType != tc.wantType {
			t.Errorf("parseAccountDataID(%q) = (%q, %q), want (%q, %q)", tc.importID, roomID, evtType, tc.wantRoom, tc.wantType)
		}
		if tc.roundTrips && accountDataID(roomID, evtType) != tc.importID {
			t.Errorf("accountDataID(%q, %q) = %q, want %q", roomID, evtType, accountDataID(roomID, evtType), tc.importID)
		}
	}
}

// accountDataServer answers the account data endpoints of @bot:example.com
// with status and body, and records each request.
type accountDataServer struct {
	t        *testing.T
	status   int
	body     string
	requests []string // "METHOD path body"
}

func (s *accountDataServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	body, _ := io.ReadAll(r.Body)
	s.requests = append(s.requests, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+string(body)))
	if !strings.HasPrefix(r.URL.Path, "/_matrix/client/v3/user/@bot:example.com/") {
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if s.status != http.StatusOK {
		errcode := "M_UNKNOWN"
		switch s.status {
		case http.StatusNotFound:
			errcode = "M_NOT_FOUND"
		case http.StatusForbidden:
			errcode = "M_FORBIDDEN"
		}
		w.WriteHeader(s.status)
		_, _ = w.Write([]byte(`{"errcode":"` + errcode + `","error":"server said no"}`))
		return
	}
	if r.Method == http.MethodPut {
		_, _ = w.Write([]byte(`{}`))
		return
	}
	_, _ = w.Write([]byte(s.body))
}

func accountDataClient(t *testing.T, srv *accountDataServer) *Client {
	t.Helper()
	srv.t = t
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	mcli, err := mautrix.NewClient(ts.URL, "@bot:example.com", "token")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	mcli.DefaultHTTPRetries = 0
	return &Client{MX: mcli}
}

func TestReadAccountData(t *testing.T) {
	const globalPath = "GET /_matrix/client/v3/user/@bot:example.com/account_data/com.example.x"
	const roomPath = "GET /_matrix/client/v3/user/@bot:example.com/rooms/!room:example.com/account_data/com.example.x"
	cases := []struct {
		name        string
		roomID      id.RoomID
		status      int
		body        string
		wantRequest string
		wantErr     string
		wantFound   bool
		wantContent string
	}{
		{
			// Keys sorted, numbers kept as written, <, > and & not escaped.
			name:        "global account data",
			status:      http.StatusOK,
			body:        `{"z": 1, "a": "<x> & y", "big": 12345678901234567890, "f": 1.50}`,
			wantRequest: globalPath,
			wantFound:   true,
			wantContent: `{"a":"<x> & y","big":12345678901234567890,"f":1.50,"z":1}`,
		},
		{
			name:        "room account data",
			roomID:      "!room:example.com",
			status:      http.StatusOK,
			body:        `{"digest":"daily"}`,
			wantRequest: roomPath,
			wantFound:   true,
			wantContent: `{"digest":"daily"}`,
		},
		{
			name:        "no entry is not an error",
			status:      http.StatusNotFound,
			wantRequest: globalPath,
		},
		{
			// How matrix_account_data removes an entry.
			name:        "an empty object is no entry",
			status:      http.StatusOK,
			body:        `{}`,
			wantRequest: globalPath,
		},
		{
			name:        "a refusal is an error",
			status:      http.StatusForbidden,
			wantRequest: globalPath,
			wantErr:     "server said no",
		},
		{
			name:        "any other failure is an error",
			roomID:      "!room:example.com",
			status:      http.StatusInternalServerError,
			wantRequest: roomPath,
			wantErr:     "server said no",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &accountDataServer{status: tc.status, body: tc.body}
			content, found, err := readAccountData(context.Background(), accountDataClient(t, srv), tc.roomID, "com.example.x")
			if strings.Join(srv.requests, "\n") != tc.wantRequest {
				t.Errorf("requests = %q, want %q", srv.requests, tc.wantRequest)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want one with %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if found != tc.wantFound || content != tc.wantContent {
				t.Errorf("got (%q, %v), want (%q, %v)", content, found, tc.wantContent, tc.wantFound)
			}
		})
	}
}

func TestWriteAccountData(t *testing.T) {
	cases := []struct {
		name        string
		roomID      id.RoomID
		content     string
		wantRequest string
	}{
		{
			// A number keeps its exact value. encoding/json writes < and > as
			// \u003c and \u003e, which is the same JSON string.
			name:        "global account data",
			content:     `{"big":12345678901234567890,"a":"<x>"}`,
			wantRequest: `PUT /_matrix/client/v3/user/@bot:example.com/account_data/com.example.x {"big":12345678901234567890,"a":"\u003cx\u003e"}`,
		},
		{
			name:        "room account data",
			roomID:      "!room:example.com",
			content:     `{}`,
			wantRequest: `PUT /_matrix/client/v3/user/@bot:example.com/rooms/!room:example.com/account_data/com.example.x {}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &accountDataServer{status: http.StatusOK}
			if err := writeAccountData(context.Background(), accountDataClient(t, srv), tc.roomID, "com.example.x", []byte(tc.content)); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if strings.Join(srv.requests, "\n") != tc.wantRequest {
				t.Errorf("requests = %q\nwant       %q", srv.requests, tc.wantRequest)
			}
		})
	}

	t.Run("a refusal is an error", func(t *testing.T) {
		srv := &accountDataServer{status: http.StatusForbidden}
		err := writeAccountData(context.Background(), accountDataClient(t, srv), "", "com.example.x", []byte(`{"a":1}`))
		if err == nil || !forbiddenErr(err) {
			t.Errorf("error = %v, want a refusal", err)
		}
	})
}

func TestCheckNoOtherEntry(t *testing.T) {
	const content = `{"a":1,"b":[1,2]}`
	cases := []struct {
		name    string
		status  int
		body    string
		roomID  id.RoomID
		wantErr string // a substring of the error, or "" for none
	}{
		{name: "no entry", status: http.StatusNotFound},
		{name: "an empty entry", status: http.StatusOK, body: `{}`},
		// A create whose answer was lost can run again.
		{name: "the same content, in another key order", status: http.StatusOK, body: `{"b":[1,2],"a":1.0}`},
		{
			name: "other content", status: http.StatusOK, body: `{"a":2}`,
			wantErr: `already holds the global account data com.example.x, with other content`,
		},
		{
			name: "other content of a room", status: http.StatusOK, body: `{"a":2}`, roomID: "!r:example.com",
			wantErr: `import it with the ID "!r:example.com|com.example.x"`,
		},
		{name: "a failure", status: http.StatusBadGateway, wantErr: "could not check whether the account already holds"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &accountDataServer{status: tc.status, body: tc.body}
			err := checkNoOtherEntry(context.Background(), accountDataClient(t, srv), tc.roomID, "com.example.x", content)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("error = %v, want one with %q", err, tc.wantErr)
			}
			for _, r := range srv.requests {
				if !strings.HasPrefix(r, "GET ") {
					t.Errorf("the check sent %s", r)
				}
			}
		})
	}
}

// accountDataResourceFor returns the resource, with a client of srv, and its
// schema.
func accountDataResourceFor(t *testing.T, srv *accountDataServer) (*accountDataResource, rschema.Schema) {
	t.Helper()
	r := &accountDataResource{client: accountDataClient(t, srv)}
	var resp fwresource.SchemaResponse
	r.Schema(context.Background(), fwresource.SchemaRequest{}, &resp)
	return r, resp.Schema
}

func accountDataModelFor(evtType, content string) accountDataModel {
	return accountDataModel{
		ID:          types.StringValue(evtType),
		RoomID:      types.StringNull(),
		EventType:   types.StringValue(evtType),
		ContentJSON: types.StringValue(content),
	}
}

func createAccountData(t *testing.T, r *accountDataResource, schema rschema.Schema, m accountDataModel) fwresource.CreateResponse {
	t.Helper()
	ctx := context.Background()
	m.ID = types.StringUnknown()
	plan := tfsdk.Plan{Schema: schema}
	if d := plan.Set(ctx, &m); d.HasError() {
		t.Fatalf("setting the plan: %v", d)
	}
	resp := fwresource.CreateResponse{State: tfsdk.State{Schema: schema}}
	r.Create(ctx, fwresource.CreateRequest{Plan: plan}, &resp)
	return resp
}

func deleteAccountData(t *testing.T, r *accountDataResource, schema rschema.Schema, m accountDataModel) fwresource.DeleteResponse {
	t.Helper()
	ctx := context.Background()
	state := tfsdk.State{Schema: schema}
	if d := state.Set(ctx, &m); d.HasError() {
		t.Fatalf("setting the state: %v", d)
	}
	resp := fwresource.DeleteResponse{State: state}
	r.Delete(ctx, fwresource.DeleteRequest{State: state}, &resp)
	return resp
}

func TestAccountDataResourceCreate(t *testing.T) {
	const put = "PUT /_matrix/client/v3/user/@bot:example.com/account_data/com.example.x"
	cases := []struct {
		name     string
		existing string // the body of GET
		wantErr  string
		wantPUT  bool
	}{
		{name: "no entry", existing: `{}`, wantPUT: true},
		{name: "the same content is adopted", existing: `{"b":2,"a":1}`, wantPUT: true},
		{name: "other content is refused", existing: `{"a":1,"b":3}`, wantErr: "Refusing to replace existing account data"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &accountDataServer{status: http.StatusOK, body: tc.existing}
			r, schema := accountDataResourceFor(t, srv)
			resp := createAccountData(t, r, schema, accountDataModelFor("com.example.x", `{"a":1,"b":2}`))
			if tc.wantErr != "" {
				if !strings.Contains(fmt.Sprint(resp.Diagnostics), tc.wantErr) {
					t.Fatalf("diagnostics = %v, want %q", resp.Diagnostics, tc.wantErr)
				}
			} else if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected error: %v", resp.Diagnostics)
			}
			sent := false
			for _, req := range srv.requests {
				if strings.HasPrefix(req, put) {
					sent = true
				}
			}
			if sent != tc.wantPUT {
				t.Errorf("PUT sent = %v, want %v; requests: %q", sent, tc.wantPUT, srv.requests)
			}
		})
	}
}

func TestAccountDataResourceDelete(t *testing.T) {
	const clear = `PUT /_matrix/client/v3/user/@bot:example.com/account_data/com.example.x {}`

	t.Run("writes an empty object", func(t *testing.T) {
		srv := &accountDataServer{status: http.StatusOK}
		r, schema := accountDataResourceFor(t, srv)
		if resp := deleteAccountData(t, r, schema, accountDataModelFor("com.example.x", `{"a":1}`)); resp.Diagnostics.HasError() {
			t.Fatalf("unexpected error: %v", resp.Diagnostics)
		}
		if len(srv.requests) != 1 || srv.requests[0] != clear {
			t.Errorf("requests = %q, want [%q]", srv.requests, clear)
		}
	})

	t.Run("refuses to clear encryption secrets", func(t *testing.T) {
		srv := &accountDataServer{status: http.StatusOK}
		r, schema := accountDataResourceFor(t, srv)
		resp := deleteAccountData(t, r, schema, accountDataModelFor("m.cross_signing.master", `{"a":1}`))
		if !strings.Contains(fmt.Sprint(resp.Diagnostics), "Refusing to clear m.cross_signing.master") {
			t.Errorf("diagnostics = %v, want a refusal", resp.Diagnostics)
		}
		if len(srv.requests) != 0 {
			t.Errorf("requests = %q, want none", srv.requests)
		}
	})

	// A rename without a moved block: the create of the new address ran
	// first, and the destroy of the old address must not erase its content.
	t.Run("keeps an entry that another address of the apply wrote", func(t *testing.T) {
		srv := &accountDataServer{status: http.StatusOK, body: `{"a":1}`}
		r, schema := accountDataResourceFor(t, srv)
		m := accountDataModelFor("com.example.x", `{"a":1}`)
		if resp := createAccountData(t, r, schema, m); resp.Diagnostics.HasError() {
			t.Fatalf("create: %v", resp.Diagnostics)
		}
		srv.requests = nil
		if resp := deleteAccountData(t, r, schema, m); resp.Diagnostics.HasError() {
			t.Fatalf("delete: %v", resp.Diagnostics)
		}
		if len(srv.requests) != 0 {
			t.Errorf("requests = %q, want none", srv.requests)
		}

		// A new configuration of the provider makes a new client, which
		// clears the entry.
		r2, _ := accountDataResourceFor(t, srv)
		if resp := deleteAccountData(t, r2, schema, m); resp.Diagnostics.HasError() {
			t.Fatalf("delete with a new client: %v", resp.Diagnostics)
		}
		if len(srv.requests) != 1 || srv.requests[0] != clear {
			t.Errorf("requests = %q, want [%q]", srv.requests, clear)
		}
	})
}

func TestAccountDataDataSource(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		wantErr     string
		wantContent types.String
	}{
		{"an entry", http.StatusOK, `{"@alice:example.com":["!dm:example.com"]}`, "", types.StringValue(`{"@alice:example.com":["!dm:example.com"]}`)},
		{"no entry gives null", http.StatusNotFound, "", "", types.StringNull()},
		{"an empty object gives null", http.StatusOK, `{}`, "", types.StringNull()},
		{"a failure is an error", http.StatusBadGateway, "", "Failed to read the account data m.direct", types.StringNull()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &accountDataServer{status: tc.status, body: tc.body}
			ds := &accountDataDataSource{client: accountDataClient(t, srv)}
			ctx := context.Background()
			var schemaResp datasource.SchemaResponse
			ds.Schema(ctx, datasource.SchemaRequest{}, &schemaResp)
			cfg := tfsdk.State{Schema: schemaResp.Schema}
			if diags := cfg.Set(ctx, &accountDataDataSourceModel{
				RoomID:      types.StringNull(),
				EventType:   types.StringValue("m.direct"),
				ContentJSON: types.StringNull(),
			}); diags.HasError() {
				t.Fatalf("building config: %v", diags)
			}
			resp := datasource.ReadResponse{State: tfsdk.State{Schema: schemaResp.Schema}}
			ds.Read(ctx, datasource.ReadRequest{Config: tfsdk.Config(cfg)}, &resp)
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
			var got accountDataDataSourceModel
			if d := resp.State.Get(ctx, &got); d.HasError() {
				t.Fatalf("reading state: %v", d)
			}
			if !got.ContentJSON.Equal(tc.wantContent) {
				t.Errorf("content_json = %s, want %s", got.ContentJSON, tc.wantContent)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Acceptance
// ---------------------------------------------------------------------------

func testAccAccountDataConfig(evtType, value string) string {
	return testAccTerraformHeader + fmt.Sprintf(`
resource "matrix_room" "test" {
  name   = "tf-acc-account-data"
  preset = "private_chat"
}

resource "matrix_account_data" "global" {
  event_type = %[1]q
  content_json = jsonencode({
    value  = %[2]q
    list   = [1, 2.5]
    nested = { on = true }
  })
}

resource "matrix_account_data" "room" {
  room_id      = matrix_room.test.id
  event_type   = %[1]q
  content_json = jsonencode({ scope = "room", value = %[2]q })
}

# Read during apply, after the resources: depends_on defers the read.
data "matrix_account_data" "global" {
  event_type = %[1]q
  depends_on = [matrix_account_data.global]
}

data "matrix_account_data" "room" {
  room_id    = matrix_room.test.id
  event_type = %[1]q
  depends_on = [matrix_account_data.room]
}

data "matrix_account_data" "missing" {
  event_type = "%[1]s.missing"
}
`, evtType, value)
}

func TestAccAccountData(t *testing.T) {
	testAccSkipUnlessAcc(t)
	testAccPreCheck(t)
	// A type of its own for each run, so runs on one homeserver do not share
	// an entry.
	evtType := "com.example.tf_acc." + acctest.RandString(10)
	checkValue := func(value string) resource.TestCheckFunc {
		global := fmt.Sprintf(`{"list":[1,2.5],"nested":{"on":true},"value":%q}`, value)
		room := fmt.Sprintf(`{"scope":"room","value":%q}`, value)
		return resource.ComposeAggregateTestCheckFunc(
			resource.TestCheckResourceAttr("matrix_account_data.global", "id", evtType),
			resource.TestCheckResourceAttr("data.matrix_account_data.global", "content_json", global),
			resource.TestCheckResourceAttr("data.matrix_account_data.room", "content_json", room),
			resource.TestCheckNoResourceAttr("data.matrix_account_data.missing", "content_json"),
			func(s *terraform.State) error {
				roomID := s.RootModule().Resources["matrix_room.test"].Primary.ID
				return resource.TestCheckResourceAttr("matrix_account_data.room", "id", roomID+"|"+evtType)(s)
			},
		)
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			c := testAccClient(t)
			if _, found, err := readAccountData(context.Background(), c, "", evtType); err != nil || found {
				return fmt.Errorf("global account data %s after destroy: found=%v, err=%v", evtType, found, err)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: testAccAccountDataConfig(evtType, "one"), Check: checkValue("one")},
			// The refresh reads the content with sorted keys. That is not a
			// change.
			{Config: testAccAccountDataConfig(evtType, "one"), PlanOnly: true},
			{Config: testAccAccountDataConfig(evtType, "two"), Check: checkValue("two")},
			{
				ResourceName:      "matrix_account_data.global",
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				ResourceName:      "matrix_account_data.room",
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				// A change made outside Terraform shows in the plan.
				PreConfig: func() {
					if err := writeAccountData(context.Background(), testAccClient(t), "", evtType, []byte(`{"value":"outside"}`)); err != nil {
						t.Fatalf("changing the entry outside Terraform: %v", err)
					}
				},
				Config:             testAccAccountDataConfig(evtType, "two"),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

// TestAccAccountData_ExistingEntry covers an entry that the account holds
// before Terraform creates it, and a rename without a moved block.
func TestAccAccountData_ExistingEntry(t *testing.T) {
	testAccSkipUnlessAcc(t)
	testAccPreCheck(t)
	evtType := "com.example.tf_acc." + acctest.RandString(10)
	config := func(name, content string) string {
		return testAccTerraformHeader + fmt.Sprintf(`
resource "matrix_account_data" %q {
  event_type   = %q
  content_json = jsonencode(%s)
}
`, name, evtType, content)
	}
	serverHolds := func(want string) resource.TestCheckFunc {
		return func(*terraform.State) error {
			got, found, err := readAccountData(context.Background(), testAccClient(t), "", evtType)
			if err != nil || !found || got != want {
				return fmt.Errorf("the homeserver holds %s (found=%v, err=%v), want %s", got, found, err, want)
			}
			return nil
		}
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(s *terraform.State) error {
			if _, found, err := readAccountData(context.Background(), testAccClient(t), "", evtType); err != nil || found {
				return fmt.Errorf("account data %s after destroy: found=%v, err=%v", evtType, found, err)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				// A client wrote the entry: creating over it is refused, and
				// the entry keeps its content.
				PreConfig: func() {
					if err := writeAccountData(context.Background(), testAccClient(t), "", evtType, []byte(`{"set_by":"client","n":1}`)); err != nil {
						t.Fatalf("writing the entry outside Terraform: %v", err)
					}
				},
				Config:      config("entry", `{ set_by = "terraform" }`),
				ExpectError: regexp.MustCompile(`already\s+holds\s+the\s+global\s+account\s+data`),
			},
			{
				// The same content, in another key order, is adopted.
				Config: config("entry", `{ n = 1, set_by = "client" }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("matrix_account_data.entry", "id", evtType),
					serverHolds(`{"n":1,"set_by":"client"}`),
				),
			},
			{
				// A rename without a moved block: Terraform destroys the old
				// address and creates the new one in either order, and the
				// entry keeps its content.
				Config: config("renamed", `{ n = 1, set_by = "client" }`),
				Check:  serverHolds(`{"n":1,"set_by":"client"}`),
			},
		},
	})
}

func TestAccAccountData_RefusedConfigurations(t *testing.T) {
	testAccSkipUnlessAcc(t)
	testAccPreCheck(t)
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: testAccTerraformHeader + `
resource "matrix_account_data" "push_rules" {
  event_type   = "m.push_rules"
  content_json = jsonencode({ global = {} })
}
`,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`belongs\s+to\s+the\s+homeserver`),
			},
			{
				Config: testAccTerraformHeader + `
resource "matrix_account_data" "backup" {
  event_type   = "m.megolm_backup.v1"
  content_json = jsonencode({ version = "1" })
}
`,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`holds\s+encryption\s+secrets`),
			},
			{
				Config: testAccTerraformHeader + `
resource "matrix_account_data" "empty_room" {
  room_id      = ""
  event_type   = "com.example.tf_acc.empty_room"
  content_json = jsonencode({ a = 1 })
}
`,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`Not\s+a\s+room\s+ID`),
			},
		},
	})
}
