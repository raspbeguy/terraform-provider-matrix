package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"maunium.net/go/mautrix"
)

var _ datasource.DataSource = &homeserverDataSource{}
var _ datasource.DataSourceWithConfigure = &homeserverDataSource{}

type homeserverDataSource struct{ client *Client }

type homeserverDataSourceModel struct {
	Versions           types.List   `tfsdk:"versions"`
	UnstableFeatures   types.Map    `tfsdk:"unstable_features"`
	DefaultRoomVersion types.String `tfsdk:"default_room_version"`
	RoomVersions       types.Map    `tfsdk:"room_versions"`
	CapabilitiesJSON   types.String `tfsdk:"capabilities_json"`
	MaxUploadSize      types.Int64  `tfsdk:"max_upload_size"`
}

func NewHomeserverDataSource() datasource.DataSource {
	return &homeserverDataSource{}
}

func (d *homeserverDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_homeserver"
}

func (d *homeserverDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Reads what the homeserver of the provider offers: the versions of the Matrix specification, the room versions, the capabilities of the account, and the largest upload.\n\n" +
			"Use it in a `precondition`, for example to stop a plan before `matrix_room` asks for a room version that the homeserver does not offer.\n\n" +
			"The data source reads `GET /_matrix/client/versions`, `GET /_matrix/client/v3/capabilities` and `GET /_matrix/client/v1/media/config`. A homeserver older than Matrix 1.11 has no `GET /_matrix/client/v1/media/config`, so the data source then reads the legacy `GET /_matrix/media/v3/config`. A failure is an error, not a null value that a precondition would read as \"no limit\" or \"no version\". A homeserver that serves neither media endpoint is an error too.",
		Attributes: map[string]schema.Attribute{
			"versions": schema.ListAttribute{
				ElementType: types.StringType,
				Computed:    true,
				Description: "Versions of the Matrix specification that the homeserver supports, such as `v1.11`, in the order that it gives them.",
			},
			"unstable_features": schema.MapAttribute{
				ElementType: types.BoolType,
				Computed:    true,
				Description: "Unstable features that the homeserver advertises, such as a feature of a Matrix spec proposal, with whether each one is on.",
			},
			"default_room_version": schema.StringAttribute{
				Computed:    true,
				Description: "Room version that the homeserver uses for a new room when the request names none. Null when the homeserver does not advertise `m.room_versions`.",
			},
			"room_versions": schema.MapAttribute{
				ElementType: types.StringType,
				Computed:    true,
				Description: "Room versions that the homeserver offers, each with its stability: `stable` or `unstable`. Empty when the homeserver does not advertise `m.room_versions`.",
			},
			"capabilities_json": schema.StringAttribute{
				Computed:    true,
				Description: "Every capability that the homeserver advertises for the account, as JSON with sorted keys. Use `jsondecode` to read one that has no attribute here, such as `m.change_password`. The specification gives the default of each capability that is not in it.",
			},
			"max_upload_size": schema.Int64Attribute{
				Computed:    true,
				Description: "Largest upload that the homeserver accepts, in bytes. Null when the homeserver sets no limit.",
			},
		},
	}
}

func (d *homeserverDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	c, err := clientFromDataSource(req)
	if err != nil {
		resp.Diagnostics.AddError("Provider configuration error", err.Error())
		return
	}
	d.client = c
}

// homeserverVersions is the body of GET /_matrix/client/versions.
type homeserverVersions struct {
	Versions         []string        `json:"versions"`
	UnstableFeatures map[string]bool `json:"unstable_features"`
}

// homeserverCapabilities is the body of GET /_matrix/client/v3/capabilities.
// The capabilities stay as bytes, so that all of them reach
// capabilities_json, and one of the wrong type does not fail the read.
type homeserverCapabilities struct {
	Capabilities map[string]json.RawMessage `json:"capabilities"`
}

// roomVersionsCapability is the content of the m.room_versions capability.
type roomVersionsCapability struct {
	Default   *string           `json:"default"`
	Available map[string]string `json:"available"`
}

// homeserverInfo is what readHomeserver finds.
type homeserverInfo struct {
	Versions           []string
	UnstableFeatures   map[string]bool
	DefaultRoomVersion *string
	RoomVersions       map[string]string
	CapabilitiesJSON   string
	MaxUploadSize      *int64
}

// readHomeserver reads the three endpoints.
func readHomeserver(ctx context.Context, c *Client) (*homeserverInfo, error) {
	var versions homeserverVersions
	if _, err := c.MX.MakeRequest(ctx, http.MethodGet, c.MX.BuildClientURL("versions"), nil, &versions); err != nil {
		return nil, fmt.Errorf("GET /_matrix/client/versions: %w", err)
	}
	var caps homeserverCapabilities
	if _, err := c.MX.MakeRequest(ctx, http.MethodGet, c.MX.BuildClientURL("v3", "capabilities"), nil, &caps); err != nil {
		return nil, fmt.Errorf("GET /_matrix/client/v3/capabilities: %w", err)
	}

	info := &homeserverInfo{
		Versions:         versions.Versions,
		UnstableFeatures: versions.UnstableFeatures,
		RoomVersions:     map[string]string{},
		CapabilitiesJSON: "{}",
	}
	if info.Versions == nil {
		info.Versions = []string{}
	}
	if info.UnstableFeatures == nil {
		info.UnstableFeatures = map[string]bool{}
	}

	if raw, ok := caps.Capabilities["m.room_versions"]; ok {
		var rv roomVersionsCapability
		if err := json.Unmarshal(raw, &rv); err != nil {
			return nil, fmt.Errorf("the m.room_versions capability is not valid: %w", err)
		}
		info.DefaultRoomVersion = rv.Default
		for version, stability := range rv.Available {
			info.RoomVersions[version] = stability
		}
	}

	if len(caps.Capabilities) > 0 {
		raw, err := json.Marshal(caps.Capabilities)
		if err != nil {
			return nil, err
		}
		normalized, ok, err := normalizeContent(raw)
		if err != nil {
			return nil, fmt.Errorf("the capabilities are not valid JSON: %w", err)
		}
		if ok {
			info.CapabilitiesJSON = normalized
		}
	}

	var media struct {
		UploadSize *int64 `json:"m.upload.size"`
	}
	_, err := c.MX.MakeRequest(ctx, http.MethodGet, c.MX.BuildClientURL("v1", "media", "config"), nil, &media)
	if mediaEndpointMissing(err) {
		// A homeserver older than authenticated media, which came with
		// Matrix 1.11, serves the legacy endpoint, as matrix_media relies on.
		_, err = c.MX.MakeRequest(ctx, http.MethodGet, c.MX.BuildURL(mautrix.MediaURLPath{"v3", "config"}), nil, &media)
	}
	if err != nil {
		// An error, not null, even when neither endpoint is served: a
		// precondition reads null as "no limit", and a proxy that sends the
		// media paths nowhere answers 404 like a homeserver without them.
		return nil, fmt.Errorf("reading the media configuration, from GET /_matrix/client/v1/media/config "+
			"and then from the legacy GET /_matrix/media/v3/config: %w", err)
	}
	info.MaxUploadSize = media.UploadSize
	return info, nil
}

func (d *homeserverDataSource) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	if d.client == nil {
		return
	}
	info, err := readHomeserver(ctx, d.client)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the homeserver", err.Error())
		return
	}
	m := homeserverDataSourceModel{
		DefaultRoomVersion: types.StringPointerValue(info.DefaultRoomVersion),
		CapabilitiesJSON:   types.StringValue(info.CapabilitiesJSON),
		MaxUploadSize:      types.Int64PointerValue(info.MaxUploadSize),
	}
	var diags diag.Diagnostics
	m.Versions, diags = types.ListValueFrom(ctx, types.StringType, info.Versions)
	resp.Diagnostics.Append(diags...)
	m.UnstableFeatures, diags = types.MapValueFrom(ctx, types.BoolType, info.UnstableFeatures)
	resp.Diagnostics.Append(diags...)
	m.RoomVersions, diags = types.MapValueFrom(ctx, types.StringType, info.RoomVersions)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}
