package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"maunium.net/go/mautrix"
)

// homeserverEndpoint is the answer of the fake homeserver for one path: the
// body when status is 200, a Matrix error with errcode otherwise.
type homeserverEndpoint struct {
	status  int
	body    string
	errcode string
}

const (
	pathVersions     = "/_matrix/client/versions"
	pathCapabilities = "/_matrix/client/v3/capabilities"
	pathMediaConfig  = "/_matrix/client/v1/media/config"
	pathLegacyConfig = "/_matrix/media/v3/config"
)

func readHomeserverData(t *testing.T, endpoints map[string]homeserverEndpoint) (homeserverDataSourceModel, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		ep, ok := endpoints[r.URL.Path]
		if !ok || r.Method != http.MethodGet {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			ep = homeserverEndpoint{status: http.StatusNotFound, errcode: "M_UNRECOGNIZED"}
		}
		if ep.status != http.StatusOK {
			w.WriteHeader(ep.status)
			_, _ = w.Write([]byte(`{"errcode":"` + ep.errcode + `","error":"server said no"}`))
			return
		}
		_, _ = w.Write([]byte(ep.body))
	}))
	defer srv.Close()
	mcli, err := mautrix.NewClient(srv.URL, "@bot:example.com", "token")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	mcli.DefaultHTTPRetries = 0
	ds := &homeserverDataSource{client: &Client{MX: mcli}}

	ctx := context.Background()
	var schemaResp datasource.SchemaResponse
	ds.Schema(ctx, datasource.SchemaRequest{}, &schemaResp)
	resp := datasource.ReadResponse{State: tfsdk.State{Schema: schemaResp.Schema}}
	ds.Read(ctx, datasource.ReadRequest{Config: tfsdk.Config{Schema: schemaResp.Schema}}, &resp)
	if resp.Diagnostics.HasError() {
		if !resp.State.Raw.IsNull() {
			t.Errorf("state was set after a failed read")
		}
		return homeserverDataSourceModel{}, fmt.Sprint(resp.Diagnostics)
	}
	var got homeserverDataSourceModel
	if d := resp.State.Get(ctx, &got); d.HasError() {
		t.Fatalf("reading state: %v", d)
	}
	return got, ""
}

func hsOK(body string) homeserverEndpoint {
	return homeserverEndpoint{status: http.StatusOK, body: body}
}

func TestHomeserverDataSource(t *testing.T) {
	fullVersions := hsOK(`{"versions":["v1.11","v1.12"],"unstable_features":{"org.matrix.msc3916":true,"org.example.off":false}}`)
	fullCaps := hsOK(`{"capabilities":{
		"m.room_versions":{"default":"10","available":{"10":"stable","org.matrix.hydra.11":"unstable"}},
		"m.change_password":{"enabled":false},
		"com.example.cap":{"limit":12345678901234567890,"name":"<x>"}}}`)
	unrecognized := homeserverEndpoint{status: http.StatusNotFound, errcode: "M_UNRECOGNIZED"}

	cases := []struct {
		name      string
		endpoints map[string]homeserverEndpoint
		wantErr   string
		want      map[string]string // attribute -> value as the framework prints it
	}{
		{
			name: "every value",
			endpoints: map[string]homeserverEndpoint{
				pathVersions: fullVersions, pathCapabilities: fullCaps,
				pathMediaConfig: hsOK(`{"m.upload.size":52428800}`),
			},
			want: map[string]string{
				"versions":             `["v1.11","v1.12"]`,
				"unstable_features":    `{"org.example.off":false,"org.matrix.msc3916":true}`,
				"default_room_version": `"10"`,
				"room_versions":        `{"10":"stable","org.matrix.hydra.11":"unstable"}`,
				// Sorted keys, numbers as written, < not escaped.
				"capabilities_json": `"{\"com.example.cap\":{\"limit\":12345678901234567890,\"name\":\"<x>\"},\"m.change_password\":{\"enabled\":false},\"m.room_versions\":{\"available\":{\"10\":\"stable\",\"org.matrix.hydra.11\":\"unstable\"},\"default\":\"10\"}}"`,
				"max_upload_size":   `52428800`,
			},
		},
		{
			name: "a homeserver that advertises nothing gives empty values and nulls",
			endpoints: map[string]homeserverEndpoint{
				pathVersions: hsOK(`{}`), pathCapabilities: hsOK(`{"capabilities":{}}`), pathMediaConfig: hsOK(`{}`),
			},
			want: map[string]string{
				"versions":             `[]`,
				"unstable_features":    `{}`,
				"default_room_version": `<null>`,
				"room_versions":        `{}`,
				"capabilities_json":    `"{}"`,
				"max_upload_size":      `<null>`,
			},
		},
		{
			// Before Matrix 1.11, the media configuration is only at the
			// legacy endpoint.
			name: "an old homeserver gives the limit through the legacy endpoint",
			endpoints: map[string]homeserverEndpoint{
				pathVersions: fullVersions, pathCapabilities: fullCaps,
				pathMediaConfig: unrecognized, pathLegacyConfig: hsOK(`{"m.upload.size":1024}`),
			},
			want: map[string]string{"max_upload_size": `1024`},
		},
		{
			// Null means "no limit" only. A proxy that sends the media paths
			// nowhere answers like a homeserver without them.
			name: "no media configuration is an error",
			endpoints: map[string]homeserverEndpoint{
				pathVersions: fullVersions, pathCapabilities: fullCaps,
				pathMediaConfig: unrecognized, pathLegacyConfig: {status: http.StatusNotFound},
			},
			wantErr: "reading the media configuration",
		},
		{
			name: "a configuration without a limit gives null",
			endpoints: map[string]homeserverEndpoint{
				pathVersions: fullVersions, pathCapabilities: fullCaps,
				pathMediaConfig: hsOK(`{}`),
			},
			want: map[string]string{"max_upload_size": `<null>`},
		},
		{
			// A precondition would read null as "no limit".
			name: "a failure of the media configuration is an error",
			endpoints: map[string]homeserverEndpoint{
				pathVersions: fullVersions, pathCapabilities: fullCaps,
				pathMediaConfig: {status: http.StatusBadGateway, errcode: "M_UNKNOWN"},
			},
			wantErr: "reading the media configuration",
		},
		{
			name:      "a failure of /versions is an error",
			endpoints: map[string]homeserverEndpoint{pathVersions: {status: http.StatusBadGateway, errcode: "M_UNKNOWN"}},
			wantErr:   "GET /_matrix/client/versions",
		},
		{
			name: "a failure of /capabilities is an error",
			endpoints: map[string]homeserverEndpoint{
				pathVersions: fullVersions, pathCapabilities: {status: http.StatusUnauthorized, errcode: "M_UNKNOWN_TOKEN"},
			},
			wantErr: "GET /_matrix/client/v3/capabilities",
		},
		{
			name: "an m.room_versions of the wrong shape is an error",
			endpoints: map[string]homeserverEndpoint{
				pathVersions: fullVersions, pathCapabilities: hsOK(`{"capabilities":{"m.room_versions":{"available":["10"]}}}`),
			},
			wantErr: "the m.room_versions capability is not valid",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, errText := readHomeserverData(t, tc.endpoints)
			if tc.wantErr != "" {
				if !strings.Contains(errText, tc.wantErr) {
					t.Fatalf("diagnostics = %q, want an error with %q", errText, tc.wantErr)
				}
				return
			}
			if errText != "" {
				t.Fatalf("unexpected error: %s", errText)
			}
			values := map[string]string{
				"versions":             got.Versions.String(),
				"unstable_features":    got.UnstableFeatures.String(),
				"default_room_version": got.DefaultRoomVersion.String(),
				"room_versions":        got.RoomVersions.String(),
				"capabilities_json":    got.CapabilitiesJSON.String(),
				"max_upload_size":      got.MaxUploadSize.String(),
			}
			for name, want := range tc.want {
				if values[name] != want {
					t.Errorf("%s = %s\nwant %s", name, values[name], want)
				}
			}
		})
	}
}

func TestAccHomeserverData(t *testing.T) {
	testAccSkipUnlessAcc(t)
	testAccPreCheck(t)
	const ds = "data.matrix_homeserver.this"
	config := testAccTerraformHeader + `
data "matrix_homeserver" "this" {}
`
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet(ds, "versions.0"),
					resource.TestCheckResourceAttrSet(ds, "default_room_version"),
					resource.TestCheckResourceAttrSet(ds, "max_upload_size"),
					resource.TestCheckResourceAttrWith(ds, "capabilities_json", func(v string) error {
						if !strings.Contains(v, `"m.room_versions"`) {
							return fmt.Errorf("capabilities_json has no m.room_versions: %s", v)
						}
						return nil
					}),
					// The default room version is one of the room versions.
					func(s *terraform.State) error {
						attrs := s.RootModule().Resources[ds].Primary.Attributes
						def := attrs["default_room_version"]
						if attrs["room_versions."+def] == "" {
							return fmt.Errorf("room_versions does not list the default room version %q", def)
						}
						return nil
					},
				),
			},
		},
	})
}
