package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"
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
			"Each upload gets a new `mxc://` URI, so every resource that refers to `content_uri` follows it in the same apply.\n\n" +
			"A local file is read on every plan, and its SHA-256 is compared with that of the uploaded file. " +
			"A change of content uploads the file again. If a plan cannot read the file at the same path, it warns and keeps the upload. " +
			"If it cannot read a new path, it uploads the file at apply, as for a new resource. " +
			"A plan reads the file before other resources change it, so a file that another resource rewrites " +
			"needs a `replace_triggered_by` on that resource, as the example shows.\n\n" +
			"A URL is compared as text, and a plan does not download it: a new URL uploads the file again, " +
			"and a new file at the same URL goes unnoticed. To follow such a file, add a `replace_triggered_by` " +
			"that watches its `ETag`, as the example shows. After an import, state names no source, " +
			"so a plan downloads the URL and compares it with the imported file, until an apply records the URL.\n\n" +
			"An upload sends what the source holds during apply, so the file can come from another resource in the same configuration.\n\n" +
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
					"The provider reads it on every plan, and a change of content uploads the file again. " +
					"The file can be created by another resource in the same apply. " +
					"If another resource rewrites the file at the same path, a plan reads the file before that resource writes it: " +
					"add a `replace_triggered_by` on that resource, as the example shows. " +
					"A new path with the same content uploads nothing.",
			},
			"source_url": schema.StringAttribute{
				Optional: true,
				Description: "HTTP or HTTPS URL of a file to download and upload. Exactly one of `source` and `source_url` is required. " +
					"A new URL uploads the file again, even with the same content. " +
					"Except after an import, a plan does not download the file, so a new file at the same URL goes unnoticed: " +
					"see the resource description to follow one. " +
					"Credentials written into the URL show in plan output and in state, like every other attribute.",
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

// planMediaChange sets the planned hash and content type of a file already
// uploaded, and returns the attributes whose change needs a new upload. Pure
// function, for unit tests.
//
// hash is that of the content read now. When the read failed it is the prior
// hash, and data is nil.
//
// Content on the homeserver never changes: an upload gets a new URI. So a new
// hash or a new media type replaces the resource, and nothing else does.
//
// An unset content_type keeps the type already uploaded while the content is
// the same. Without that, an imported file, whose type the homeserver reports,
// is uploaded again whenever detection names the type differently.
func planMediaChange(plan *mediaModel, configuredType types.String, prior *mediaModel, hash string, data []byte) []path.Path {
	plan.ContentSHA256 = types.StringValue(hash)

	switch {
	case !configuredType.IsNull():
		plan.ContentType = configuredType
	case hash == prior.ContentSHA256.ValueString() && known(prior.ContentType):
		plan.ContentType = prior.ContentType
	case data != nil:
		plan.ContentType = types.StringValue(sniffContentType(data))
	default:
		plan.ContentType = prior.ContentType
	}

	var replace []path.Path
	if hash != prior.ContentSHA256.ValueString() {
		replace = append(replace, path.Root("content_sha256"))
	}
	if !sameMediaType(plan.ContentType, prior.ContentType) {
		replace = append(replace, path.Root("content_type"))
	}
	return replace
}

// sameMediaType compares two MIME types without their parameters.
//
// Synapse adds "; charset=UTF-8" to the type of every text format it serves,
// image/svg+xml included. So the type an import reads back carries a parameter
// that the upload never had, and comparing whole strings uploaded the file
// again on the first plan after the import.
func sameMediaType(a, b types.String) bool {
	if !known(a) || !known(b) {
		return a.Equal(b)
	}
	return baseMediaType(a.ValueString()) == baseMediaType(b.ValueString())
}

func baseMediaType(s string) string {
	if mediaType, _, err := mime.ParseMediaType(s); err == nil {
		return mediaType
	}
	return strings.ToLower(strings.TrimSpace(s))
}

func known(v types.String) bool { return !v.IsNull() && !v.IsUnknown() }

// mediaCheck is how a plan for a file already uploaded finds out whether the
// source changed.
type mediaCheck int

const (
	// checkContent reads the source and compares its hash with the upload.
	checkContent mediaCheck = iota
	// checkSameURL keeps the upload: the URL did not change, and a URL is
	// compared as text.
	checkSameURL
	// checkNewURL replaces the upload with what the new URL serves at apply.
	checkNewURL
)

// mediaSourceCheck picks the mediaCheck for a plan whose sources are known.
// Pure function, for unit tests.
//
// A URL is compared as text, like the URL of a VM image in most providers.
// Downloading it on every plan made each plan slow for a large file, and
// dependent on a server that is not part of the configuration.
//
// After an import, state names no source. A plan then reads even a URL, until
// an apply records it, so that a configuration that matches the imported file
// uploads nothing.
func mediaSourceCheck(plan, prior *mediaModel) mediaCheck {
	switch {
	case !known(plan.SourceURL):
		return checkContent
	case plan.SourceURL.Equal(prior.SourceURL):
		return checkSameURL
	case known(prior.SourceURL) || known(prior.Source):
		return checkNewURL
	}
	return checkContent
}

// ModifyPlan finds out whether the source of a file already uploaded changed,
// so that a plan shows a change as a replacement. A local file is read on every
// plan. A URL is compared as text, see mediaSourceCheck.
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

	if req.State.Raw.IsNull() {
		// A create, or the create half of a replacement. The source is read at
		// apply instead, for two reasons. Terraform plans again during apply
		// and rejects a known value that changed since, with an error that
		// blames the provider, so content read now and edited before the
		// upload failed the apply. And the file can come from another resource
		// in the same apply, so it need not exist yet.
		plan.ContentSHA256 = types.StringUnknown()
		if config.ContentType.IsNull() {
			plan.ContentType = types.StringUnknown()
		}
		resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
		return
	}
	var prior mediaModel
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return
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
		resp.RequiresReplace = append(resp.RequiresReplace, path.Root("content_sha256"))
		resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
		return
	}

	switch mediaSourceCheck(&plan, &prior) {
	case checkSameURL:
		resp.RequiresReplace = append(resp.RequiresReplace,
			planMediaChange(&plan, config.ContentType, &prior, prior.ContentSHA256.ValueString(), nil)...)
		resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
		return
	case checkNewURL:
		plan.ContentSHA256 = types.StringUnknown()
		if config.ContentType.IsNull() {
			plan.ContentType = types.StringUnknown()
		}
		resp.RequiresReplace = append(resp.RequiresReplace, path.Root("source_url"))
		resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
		return
	}

	data, err := readMediaSource(ctx, r.httpClient(), plan.Source, plan.SourceURL)
	switch {
	case err == nil:
		resp.RequiresReplace = append(resp.RequiresReplace,
			planMediaChange(&plan, config.ContentType, &prior, sha256Hex(data), data)...)
	case known(plan.Source) && !plan.Source.Equal(prior.Source):
		// A new path that cannot be read yet, most likely because another
		// resource writes the file during this apply. Upload at apply, as for
		// a create. Keeping the old hash planned an update, and Terraform
		// rejected the apply when its second plan found the file with new
		// content and turned the update into a replacement. A planned
		// replacement is consistent: Terraform plans its create half again
		// with no prior state, so the hash stays unknown.
		plan.ContentSHA256 = types.StringUnknown()
		if config.ContentType.IsNull() {
			plan.ContentType = types.StringUnknown()
		}
		resp.RequiresReplace = append(resp.RequiresReplace, path.Root("source"))
	case known(plan.Source) && known(prior.ContentSHA256):
		// The same path, and the file is uploaded and still usable. A file that is missing on
		// this machine, or not written yet, must not fail every plan of the
		// configuration, so keep the upload, say why nothing was compared,
		// and let the next plan that can read it try.
		resp.Diagnostics.AddWarning("Could not read the media source",
			err.Error()+"\n\nThe file already uploaded as "+prior.ContentURI.ValueString()+
				" stays in use, and this plan cannot tell whether the source changed. "+
				"The next plan that can read the source compares it again.")
		resp.RequiresReplace = append(resp.RequiresReplace,
			planMediaChange(&plan, config.ContentType, &prior, prior.ContentSHA256.ValueString(), nil)...)
	case known(plan.SourceURL):
		// Only the first plan after an import downloads a URL. Keeping the
		// upload here would record the URL unchecked, and no later plan
		// downloads it, so the plan stops instead.
		resp.Diagnostics.AddError("Failed to read the media source", err.Error()+
			"\n\nAfter an import, a plan downloads source_url to compare it with "+
			prior.ContentURI.ValueString()+", until an apply records the URL. Plan again when the URL answers.")
		return
	default:
		resp.Diagnostics.AddError("Failed to read the media source", err.Error())
		return
	}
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
	// ModifyPlan leaves the hash unknown for a create, so this records what
	// is uploaded now, whatever the source held during the plan.
	plan.ContentSHA256 = types.StringValue(sha256Hex(data))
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
	data, contentType, err := downloadUploaded(ctx, r.client.MX, uri)
	if err != nil {
		if mediaGoneErr(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Failed to download "+uri.String(), err.Error())
		return
	}
	state.ContentSHA256 = types.StringValue(sha256Hex(data))
	if contentType == "" {
		contentType = sniffContentType(data)
	}
	state.ContentType = types.StringValue(contentType)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// downloadUploaded fetches a file from the homeserver's media repository, and
// returns it with the Content-Type that the homeserver sent.
//
// It asks the authenticated endpoint first, which Matrix 1.11 added. A
// homeserver older than that, such as Synapse before 1.111, does not know the
// endpoint and answers 404 M_UNRECOGNIZED. The file is then still served by
// the legacy endpoint, so ask that one.
func downloadUploaded(ctx context.Context, cli *mautrix.Client, uri id.ContentURI) ([]byte, string, error) {
	res, err := cli.Download(ctx, uri)
	if mediaEndpointMissing(err) {
		_, res, err = cli.MakeFullRequestWithResp(ctx, mautrix.FullRequest{
			Method:           http.MethodGet,
			URL:              cli.BuildURL(mautrix.MediaURLPath{"v3", "download", uri.Homeserver, uri.FileID}),
			DontReadResponse: true,
		})
	}
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = res.Body.Close() }()
	data, err := readCapped(res.Body, uri.String(), maxMediaBytes)
	if err != nil {
		return nil, "", err
	}
	return data, res.Header.Get("Content-Type"), nil
}

// mediaEndpointMissing reports an error that says the homeserver does not
// serve the endpoint, rather than that the file is missing. A missing file is
// 404 M_NOT_FOUND. Matrix answers an unknown endpoint with 404 or 405 and
// M_UNRECOGNIZED, and a proxy in front of an old homeserver can answer 404 with
// no Matrix error at all.
func mediaEndpointMissing(err error) bool {
	var httpErr mautrix.HTTPError
	if !errors.As(err, &httpErr) || httpErr.Response == nil || mediaGoneErr(err) {
		return false
	}
	code := httpErr.Response.StatusCode
	return code == http.StatusNotFound || code == http.StatusMethodNotAllowed
}

// mediaGoneErr reports a file that the homeserver does not have. Only
// M_NOT_FOUND says so. notFoundErr also takes a bare 404, which here can mean an
// endpoint that the homeserver does not serve, and Read would then drop a file
// that still exists.
func mediaGoneErr(err error) bool {
	var httpErr mautrix.HTTPError
	return errors.As(err, &httpErr) && httpErr.RespError != nil && httpErr.RespError.ErrCode == "M_NOT_FOUND"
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
