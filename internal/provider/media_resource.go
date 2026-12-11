package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

var (
	_ resource.Resource                   = &mediaResource{}
	_ resource.ResourceWithConfigure      = &mediaResource{}
	_ resource.ResourceWithImportState    = &mediaResource{}
	_ resource.ResourceWithModifyPlan     = &mediaResource{}
	_ resource.ResourceWithValidateConfig = &mediaResource{}
)

// maxMediaBytes caps what the provider reads into memory from a source. A
// homeserver enforces its own limit on uploads, which is usually lower: Synapse
// defaults to 50 MiB.
const maxMediaBytes = 100 << 20

// defaultMediaTimeout applies to a download when the provider is not configured
// yet. It matches the provider's own default request_timeout.
const defaultMediaTimeout = 30 * time.Second

type mediaResource struct{ client *Client }

type mediaModel struct {
	ID            types.String `tfsdk:"id"`
	Source        types.String `tfsdk:"source"`
	SourceURL     types.String `tfsdk:"source_url"`
	ContentType   types.String `tfsdk:"content_type"`
	ContentSHA256 types.String `tfsdk:"content_sha256"`
	ContentURI    types.String `tfsdk:"content_uri"`
}

func NewMediaResource() resource.Resource { return &mediaResource{} }

func (r *mediaResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_media"
}

func (r *mediaResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	keep := []planmodifier.String{stringplanmodifier.UseStateForUnknown()}
	resp.Schema = schema.Schema{
		Description: "Uploads a file to the homeserver's media repository and exposes its `mxc://` URI, " +
			"for use as the `avatar_url` of a room, a space or a profile.\n\n" +
			"The file comes from a local path (`source`) or from an HTTP or HTTPS URL (`source_url`). " +
			"The provider reads it on every plan and compares its SHA-256 with the uploaded one. " +
			"A change of content uploads the file again, and the new upload gets a new `mxc://` URI, " +
			"so every resource that refers to `content_uri` follows it in the same apply. " +
			"If the content changes between plan and apply, the apply fails: run plan again.\n\n" +
			"Destroy semantics: removing the resource drops it from state and leaves the file on the homeserver. " +
			"The Matrix client API has no way to delete uploaded media, so only a homeserver administrator can remove it.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "The `mxc://` URI of the uploaded file, the same value as `content_uri`.",
				PlanModifiers: keep,
			},
			"source": schema.StringAttribute{
				Optional: true,
				Description: "Path to a local file to upload. Exactly one of `source` and `source_url` is required. " +
					"A new path with the same content uploads nothing.",
			},
			"source_url": schema.StringAttribute{
				Optional: true,
				Description: "HTTP or HTTPS URL of a file to download and upload. Exactly one of `source` and `source_url` is required. " +
					"The provider downloads it on every plan, so a change on the remote server uploads the file again. " +
					"A new URL with the same content uploads nothing.",
			},
			"content_type": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "MIME type sent with the upload, such as `image/png`. If unset, it is detected from the content, " +
					"which covers PNG, JPEG, GIF, WebP, BMP and ICO. Set it for other formats, such as SVG or AVIF. " +
					"A change uploads the file again.",
			},
			"content_sha256": schema.StringAttribute{
				Computed:    true,
				Description: "SHA-256 of the uploaded content, hex encoded.",
			},
			"content_uri": schema.StringAttribute{
				Computed:      true,
				Description:   "The `mxc://` URI of the uploaded file. Use it as `avatar_url`.",
				PlanModifiers: keep,
			},
		},
	}
}

func (r *mediaResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	c, err := clientFromResource(req)
	if err != nil {
		resp.Diagnostics.AddError("Provider configuration error", err.Error())
		return
	}
	r.client = c
}

func (r *mediaResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m mediaModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(validateMediaSource(m.Source, m.SourceURL)...)
}

// validateMediaSource checks that exactly one source is set, and that a URL is
// one the provider can download. Pure function, for unit tests.
func validateMediaSource(source, sourceURL types.String) diag.Diagnostics {
	var diags diag.Diagnostics
	// A value computed from another resource is not known yet, and judging the
	// pair without it would refuse a valid configuration.
	if source.IsUnknown() || sourceURL.IsUnknown() {
		return diags
	}
	switch {
	case source.IsNull() && sourceURL.IsNull():
		diags.AddAttributeError(path.Root("source"), "Missing media source",
			"Set source to the path of a local file, or source_url to an HTTP or HTTPS URL.")
	case !source.IsNull() && !sourceURL.IsNull():
		diags.AddAttributeError(path.Root("source_url"), "Conflicting media sources",
			"Set source or source_url, not both.")
	case !source.IsNull() && source.ValueString() == "":
		diags.AddAttributeError(path.Root("source"), "Empty media source",
			"source must be the path of a local file.")
	case !sourceURL.IsNull():
		u, err := url.Parse(sourceURL.ValueString())
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			diags.AddAttributeError(path.Root("source_url"), "Invalid media URL",
				"source_url must be an absolute http:// or https:// URL.")
		}
	}
	return diags
}

// httpClient returns the client for source_url downloads. It is separate from
// the Matrix client on purpose: nothing sent to a third-party server can then
// carry the access token.
func (r *mediaResource) httpClient() *http.Client {
	timeout := defaultMediaTimeout
	if r.client != nil && r.client.MX != nil && r.client.MX.Client != nil && r.client.MX.Client.Timeout > 0 {
		timeout = r.client.MX.Client.Timeout
	}
	return &http.Client{Timeout: timeout}
}

// readMediaSource returns the content of whichever source the model sets.
func readMediaSource(ctx context.Context, hc *http.Client, source, sourceURL types.String) ([]byte, error) {
	switch {
	case !source.IsNull() && !source.IsUnknown():
		return readMediaFile(source.ValueString(), maxMediaBytes)
	case !sourceURL.IsNull() && !sourceURL.IsUnknown():
		return downloadMedia(ctx, hc, sourceURL.ValueString(), maxMediaBytes)
	}
	return nil, errors.New("set source or source_url")
}

func readMediaFile(name string, limit int64) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return readCapped(f, name, limit)
}

func downloadMedia(ctx context.Context, hc *http.Client, rawURL string, limit int64) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	// Redacted keeps a password in the URL out of every message.
	shown := u.Redacted()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, fmt.Errorf("GET %s returned %s", shown, res.Status)
	}
	return readCapped(res.Body, shown, limit)
}

// readCapped reads r whole, and refuses anything larger than limit rather than
// hold it in memory.
func readCapped(r io.Reader, name string, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", name, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes, the most this provider uploads", name, limit)
	}
	return data, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// sniffContentType detects a MIME type from the content alone, so the result
// is the same on every machine. Extension tables differ between systems, and a
// type that changed from one run to the next would upload the file again.
func sniffContentType(data []byte) string {
	return http.DetectContentType(data)
}

// planMediaContent sets the planned hash and content type from the content
// read now, and returns the attributes whose change needs a new upload. Pure
// function, for unit tests.
//
// Content on the homeserver never changes: an upload gets a new URI. So a new
// hash or a new content type replaces the resource, and nothing else does.
//
// An unset content_type keeps the type already uploaded while the content is
// the same. Without that, an imported file, whose type the homeserver reports,
// is uploaded again whenever detection names the type differently.
func planMediaContent(plan *mediaModel, configuredType types.String, prior *mediaModel, data []byte) []path.Path {
	hash := sha256Hex(data)
	plan.ContentSHA256 = types.StringValue(hash)

	switch {
	case !configuredType.IsNull():
		plan.ContentType = configuredType
	case prior != nil && prior.ContentSHA256.ValueString() == hash && known(prior.ContentType):
		plan.ContentType = prior.ContentType
	default:
		plan.ContentType = types.StringValue(sniffContentType(data))
	}

	if prior == nil {
		return nil
	}
	var replace []path.Path
	if !plan.ContentSHA256.Equal(prior.ContentSHA256) {
		replace = append(replace, path.Root("content_sha256"))
	}
	if !plan.ContentType.Equal(prior.ContentType) {
		replace = append(replace, path.Root("content_type"))
	}
	return replace
}

func known(v types.String) bool { return !v.IsNull() && !v.IsUnknown() }

// ModifyPlan reads the source, so that a plan shows a change of content as a
// replacement. It runs on every plan, which is what detects a file edited in
// place or a URL that serves something new.
func (r *mediaResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return // destroy plan
	}
	var plan, config mediaModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var prior *mediaModel
	if !req.State.Raw.IsNull() {
		prior = &mediaModel{}
		resp.Diagnostics.Append(req.State.Get(ctx, prior)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	if plan.Source.IsUnknown() || plan.SourceURL.IsUnknown() {
		// The source comes from another resource, so its content is not
		// knowable yet. Assume a change: the alternative is an update that has
		// to upload, and an upload changes content_uri, which this plan would
		// already have promised to keep.
		plan.ContentSHA256 = types.StringUnknown()
		if config.ContentType.IsNull() {
			plan.ContentType = types.StringUnknown()
		}
		if prior != nil {
			resp.RequiresReplace = append(resp.RequiresReplace, path.Root("content_sha256"))
		}
		resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
		return
	}

	data, err := readMediaSource(ctx, r.httpClient(), plan.Source, plan.SourceURL)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the media source", err.Error())
		return
	}
	resp.RequiresReplace = append(resp.RequiresReplace, planMediaContent(&plan, config.ContentType, prior, data)...)
	resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
}

// uploadMedia stores data on the homeserver and returns its mxc:// URI.
//
// An upload is not idempotent. Each one stores a new copy under a new URI, and
// a user token has no way to delete one. So a timeout or a gateway error, which
// leaves it unknown whether the homeserver kept the file, is not repeated: only
// a rate limit is, as for /createRoom. See issue #51.
func uploadMedia(ctx context.Context, c *Client, data []byte, contentType string) (id.ContentURI, error) {
	resp, err := retryOnRateLimit(ctx, matrixHTTPRetries, func(ctx context.Context) (*mautrix.RespMediaUpload, error) {
		return c.MX.UploadMedia(ctx, mautrix.ReqUploadMedia{ContentBytes: data, ContentType: contentType})
	})
	if err != nil {
		return id.ContentURI{}, err
	}
	if resp.ContentURI.IsEmpty() {
		return id.ContentURI{}, errors.New("the homeserver accepted the upload but returned no content_uri")
	}
	return resp.ContentURI, nil
}

func (r *mediaResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan mediaModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	data, err := readMediaSource(ctx, r.httpClient(), plan.Source, plan.SourceURL)
	if err != nil {
		resp.Diagnostics.AddError("Failed to read the media source", err.Error())
		return
	}
	// The plan promised a hash. Uploading other content would break that
	// promise, and Terraform rejects an applied value that differs from it.
	hash := sha256Hex(data)
	if known(plan.ContentSHA256) && plan.ContentSHA256.ValueString() != hash {
		resp.Diagnostics.AddError("The media source changed after the plan",
			"The content read now has SHA-256 "+hash+", and the plan was made for "+
				plan.ContentSHA256.ValueString()+". Run plan again, so that it describes the content to upload.")
		return
	}
	plan.ContentSHA256 = types.StringValue(hash)
	if !known(plan.ContentType) {
		plan.ContentType = types.StringValue(sniffContentType(data))
	}

	uri, err := uploadMedia(ctx, r.client, data, plan.ContentType.ValueString())
	if err != nil {
		detail := err.Error()
		if ambiguousErr(err) {
			detail += "\n\nThe homeserver may have stored the file anyway. Applying again uploads it again, " +
				"which at worst leaves an unused copy on the homeserver."
		}
		resp.Diagnostics.AddError("Failed to upload media", detail)
		return
	}
	plan.ContentURI = types.StringValue(uri.String())
	plan.ID = plan.ContentURI
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Read leaves state alone, except after an import. Uploaded content never
// changes, and a user token cannot delete it, so there is nothing to compare.
//
// An import knows only the URI. Read then downloads the file once, so that its
// hash and type are in state and the first plan can compare them with the
// configured source instead of uploading again.
func (r *mediaResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state mediaModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if known(state.ContentSHA256) && known(state.ContentType) {
		return
	}

	uri, err := id.ParseContentURI(state.ContentURI.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Invalid content_uri in state", err.Error())
		return
	}
	dl, err := r.client.MX.Download(ctx, uri)
	if err != nil {
		if notFoundErr(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Failed to download "+uri.String(), err.Error())
		return
	}
	defer func() { _ = dl.Body.Close() }()
	data, err := readCapped(dl.Body, uri.String(), maxMediaBytes)
	if err != nil {
		resp.Diagnostics.AddError("Failed to download "+uri.String(), err.Error())
		return
	}
	state.ContentSHA256 = types.StringValue(sha256Hex(data))
	contentType := dl.Header.Get("Content-Type")
	if contentType == "" {
		contentType = sniffContentType(data)
	}
	state.ContentType = types.StringValue(contentType)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update only records where the same content now comes from. Every attribute
// that reaches the homeserver forces a replacement, so nothing is sent.
func (r *mediaResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan mediaModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete only forgets the media. The Matrix client API has no way to delete
// uploaded content, so the file stays until a homeserver administrator removes
// it.
func (r *mediaResource) Delete(_ context.Context, _ resource.DeleteRequest, _ *resource.DeleteResponse) {
}

func (r *mediaResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	uri, err := id.ParseContentURI(req.ID)
	if err != nil || uri.IsEmpty() {
		detail := "Expected an mxc:// URI, such as mxc://example.com/abcDEF."
		if err != nil {
			detail += " " + err.Error()
		}
		resp.Diagnostics.AddError("Invalid import ID", detail)
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), uri.String())...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("content_uri"), uri.String())...)
}
