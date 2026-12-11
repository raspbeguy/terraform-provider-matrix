package provider

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	tftest "github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

// testPNG returns a small, valid PNG whose bytes depend on shade, so a test can
// change the content of a file without changing its type.
func testPNG(t *testing.T, shade uint8) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 2, 2))
	for i := range img.Pix {
		img.Pix[i] = shade
	}
	img.SetGray(0, 0, color.Gray{Y: 255 - shade})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestValidateMediaSource(t *testing.T) {
	null, unknown := types.StringNull(), types.StringUnknown()
	val := types.StringValue
	cases := []struct {
		name              string
		source, sourceURL types.String
		wantErr           string // summary; "" means valid
	}{
		{"local file", val("logo.png"), null, ""},
		{"https URL", null, val("https://example.com/logo.png"), ""},
		{"http URL", null, val("http://example.com/logo.png"), ""},
		{"neither", null, null, "Missing media source"},
		{"both", val("logo.png"), val("https://example.com/logo.png"), "Conflicting media sources"},
		{"empty path", val(""), null, "Empty media source"},
		{"file URL", null, val("file:///etc/passwd"), "Invalid media URL"},
		{"relative URL", null, val("example.com/logo.png"), "Invalid media URL"},
		{"no host", null, val("https:///logo.png"), "Invalid media URL"},
		// Values from another resource are judged once they are known.
		{"unknown source", unknown, null, ""},
		{"unknown URL", null, unknown, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			diags := validateMediaSource(c.source, c.sourceURL)
			switch {
			case c.wantErr == "" && diags.HasError():
				t.Fatalf("unexpected error: %v", diags)
			case c.wantErr != "" && (!diags.HasError() || diags[0].Summary() != c.wantErr):
				t.Fatalf("diags = %v, want %q", diags, c.wantErr)
			}
		})
	}
}

func TestReadMediaFile(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "logo.png")
	want := testPNG(t, 10)
	if err := os.WriteFile(name, want, 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := readMediaFile(name, maxMediaBytes)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("readMediaFile = (%d bytes, %v), want the %d bytes written", len(got), err, len(want))
	}
	if _, err := readMediaFile(filepath.Join(dir, "missing.png"), maxMediaBytes); err == nil {
		t.Error("a missing file must be an error")
	}
	// A file one byte over the limit is refused, not truncated.
	if _, err := readMediaFile(name, int64(len(want)-1)); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("an oversized file must be refused; got %v", err)
	}
	if _, err := readMediaFile(name, int64(len(want))); err != nil {
		t.Errorf("a file exactly at the limit must be accepted; got %v", err)
	}
}

func TestDownloadMedia(t *testing.T) {
	want := testPNG(t, 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The download client is not the Matrix client. Nothing sent to a
		// third-party server may carry the access token. Basic credentials
		// written into the URL are the practitioner's own, and do go out.
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer") {
			t.Errorf("download sent Authorization %q", auth)
		}
		switch r.URL.Path {
		case "/logo.png":
			_, _ = w.Write(want)
		case "/redirect":
			http.Redirect(w, r, "/logo.png", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// The client the resource really uses, next to a Matrix client that holds
	// a token, so the test proves the two stay apart.
	mcli, err := mautrix.NewClient("https://matrix.example.com", "@bot:example.com", "secret-token")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	mcli.DefaultHTTPRetries = 0
	mcli.Client.Timeout = 7 * time.Second
	hc := (&mediaResource{client: &Client{MX: mcli}}).httpClient()
	if hc == mcli.Client || hc.Timeout != 7*time.Second {
		t.Fatalf("httpClient must be a separate client with the provider's request_timeout; got timeout %v", hc.Timeout)
	}
	if (&mediaResource{}).httpClient().Timeout != defaultMediaTimeout {
		t.Error("an unconfigured resource must fall back to the default timeout")
	}
	ctx := context.Background()

	got, err := downloadMedia(ctx, hc, srv.URL+"/logo.png", maxMediaBytes)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("downloadMedia = (%d bytes, %v), want the %d bytes served", len(got), err, len(want))
	}
	if got, err := downloadMedia(ctx, hc, srv.URL+"/redirect", maxMediaBytes); err != nil || !bytes.Equal(got, want) {
		t.Errorf("a redirect must be followed; got (%d bytes, %v)", len(got), err)
	}
	if _, err := downloadMedia(ctx, hc, srv.URL+"/missing", maxMediaBytes); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("a 404 must be an error that names the status; got %v", err)
	}
	if _, err := downloadMedia(ctx, hc, srv.URL+"/logo.png", int64(len(want)-1)); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("an oversized download must be refused; got %v", err)
	}

	// A password in the URL must not reach an error message.
	withPassword := strings.Replace(srv.URL, "http://", "http://user:s3cret@", 1) + "/missing"
	if _, err := downloadMedia(ctx, hc, withPassword, maxMediaBytes); err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("the error must not show the password; got %v", err)
	}
}

func TestSniffContentType(t *testing.T) {
	if got := sniffContentType(testPNG(t, 30)); got != "image/png" {
		t.Errorf("sniffContentType(PNG) = %q, want image/png", got)
	}
}

func TestPlanMediaChange(t *testing.T) {
	data := testPNG(t, 40)
	hash := sha256Hex(data)
	other := sha256Hex(testPNG(t, 41))
	null, val := types.StringNull(), types.StringValue

	prior := func(sha, ct string) *mediaModel {
		return &mediaModel{ContentSHA256: val(sha), ContentType: val(ct)}
	}
	cases := []struct {
		name        string
		configured  types.String
		prior       *mediaModel
		hash        string
		data        []byte // nil when the read failed
		wantType    string
		wantReplace []string
	}{
		{"same content plans nothing", null, prior(hash, "image/png"), hash, data, "image/png", nil},
		// After an import the homeserver named the type. Detection must not
		// overrule it while the content is the same.
		{"same content keeps the uploaded type", null, prior(hash, "image/vnd.custom"), hash, data, "image/vnd.custom", nil},
		{"new content replaces", null, prior(other, "image/png"), hash, data, "image/png", []string{"content_sha256"}},
		{"new type replaces", val("image/webp"), prior(hash, "image/png"), hash, data, "image/webp", []string{"content_type"}},
		{"new content redetects the type", null, prior(other, "image/vnd.custom"), hash, data, "image/png",
			[]string{"content_sha256", "content_type"}},
		// Synapse serves an imported SVG as "image/svg+xml; charset=UTF-8".
		// The declared type is the same media type, so the plan records it
		// in place and uploads nothing.
		{"a charset alone does not replace", val("image/svg+xml"), prior(hash, "image/svg+xml; charset=UTF-8"), hash, data,
			"image/svg+xml", nil},
		{"case alone does not replace", val("Image/PNG"), prior(hash, "image/png"), hash, data, "Image/PNG", nil},
		// A failed read keeps the upload: the prior hash stands in, and there
		// is no content to detect a type from.
		{"failed read keeps the upload", null, prior(hash, "image/png"), hash, nil, "image/png", nil},
		{"failed read still honours a new type", val("image/webp"), prior(hash, "image/png"), hash, nil, "image/webp",
			[]string{"content_type"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			plan := &mediaModel{}
			replace := planMediaChange(plan, c.configured, c.prior, c.hash, c.data)
			if plan.ContentSHA256.ValueString() != c.hash {
				t.Errorf("content_sha256 = %q, want %q", plan.ContentSHA256.ValueString(), c.hash)
			}
			if plan.ContentType.ValueString() != c.wantType {
				t.Errorf("content_type = %q, want %q", plan.ContentType.ValueString(), c.wantType)
			}
			var want []path.Path
			for _, p := range c.wantReplace {
				want = append(want, path.Root(p))
			}
			if len(replace) != len(want) {
				t.Fatalf("replace = %v, want %v", replace, want)
			}
			for i := range want {
				if !replace[i].Equal(want[i]) {
					t.Errorf("replace = %v, want %v", replace, want)
				}
			}
		})
	}
}

func TestSameMediaType(t *testing.T) {
	val, unknown, null := types.StringValue, types.StringUnknown(), types.StringNull()
	cases := []struct {
		a, b types.String
		want bool
	}{
		{val("image/png"), val("image/png"), true},
		{val("image/svg+xml"), val("image/svg+xml; charset=UTF-8"), true},
		{val("text/plain; charset=utf-8"), val("TEXT/PLAIN"), true},
		{val("image/png"), val("image/jpeg"), false},
		{val("not a type"), val("not a type"), true},
		// A type that is not known yet cannot be shown to match.
		{unknown, val("image/png"), false},
		{null, val("image/png"), false},
	}
	for _, c := range cases {
		if got := sameMediaType(c.a, c.b); got != c.want {
			t.Errorf("sameMediaType(%v, %v) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// uploadServer answers media uploads from a script and records what arrived.
type uploadServer struct {
	t        *testing.T
	statuses []int // status per upload, in order; 200 beyond the list
	seen     int
	body     []byte
	ctype    string
}

func (s *uploadServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/_matrix/media/v3/upload" {
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	status := http.StatusOK
	if s.seen < len(s.statuses) {
		status = s.statuses[s.seen]
	}
	s.seen++
	s.body, _ = io.ReadAll(r.Body)
	s.ctype = r.Header.Get("Content-Type")

	w.Header().Set("Content-Type", "application/json")
	switch status {
	case http.StatusOK:
		_, _ = w.Write([]byte(`{"content_uri":"mxc://example.com/uploaded"}`))
	case http.StatusTooManyRequests:
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"errcode":"M_LIMIT_EXCEEDED","error":"Too Many Requests","retry_after_ms":0}`))
	default:
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN","error":"gateway said no"}`))
	}
}

func runUpload(t *testing.T, handler *uploadServer, data []byte) (string, error) {
	t.Helper()
	srv := httptest.NewServer(handler)
	defer srv.Close()
	mcli, err := mautrix.NewClient(srv.URL, "@bot:example.com", "token")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	// The provider's own setting, so the test proves that uploadMedia turns
	// mautrix's retries off rather than relying on a client without them.
	mcli.DefaultHTTPRetries = matrixHTTPRetries
	uri, err := uploadMedia(context.Background(), &Client{MX: mcli}, data, "image/png")
	return uri.String(), err
}

func TestUploadMedia(t *testing.T) {
	data := testPNG(t, 50)
	handler := &uploadServer{t: t}
	uri, err := runUpload(t, handler, data)
	if err != nil {
		t.Fatalf("uploadMedia: %v", err)
	}
	if uri != "mxc://example.com/uploaded" {
		t.Errorf("uri = %q, want the content_uri the homeserver returned", uri)
	}
	if !bytes.Equal(handler.body, data) || handler.ctype != "image/png" {
		t.Errorf("the homeserver got %d bytes of %q, want %d bytes of image/png", len(handler.body), handler.ctype, len(data))
	}
}

// TestUploadMediaNotRetriedOnGatewayError applies the rule of issue #51 to
// uploads. Each upload stores a new copy that a user token cannot delete, so an
// ambiguous failure must not be repeated.
func TestUploadMediaNotRetriedOnGatewayError(t *testing.T) {
	handler := &uploadServer{t: t, statuses: []int{http.StatusGatewayTimeout}}
	_, err := runUpload(t, handler, testPNG(t, 60))
	if err == nil {
		t.Fatal("want an error when the upload fails")
	}
	if handler.seen != 1 {
		t.Errorf("the homeserver saw %d uploads, want 1: a repeat can store a second copy", handler.seen)
	}
	if !ambiguousErr(err) {
		t.Errorf("a 504 must read as an unknown outcome; got %v", err)
	}
}

func TestUploadMediaRetriedOnRateLimit(t *testing.T) {
	handler := &uploadServer{t: t, statuses: []int{http.StatusTooManyRequests}}
	uri, err := runUpload(t, handler, testPNG(t, 70))
	if err != nil {
		t.Fatalf("a rate limit must be retried, not surfaced: %v", err)
	}
	if handler.seen != 2 || uri != "mxc://example.com/uploaded" {
		t.Errorf("got %d uploads and uri %q, want 2 and the second attempt's uri", handler.seen, uri)
	}
}

func TestUploadMediaRefusesAnEmptyURI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	mcli, err := mautrix.NewClient(srv.URL, "@bot:example.com", "token")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	mcli.DefaultHTTPRetries = 0
	if _, err := uploadMedia(context.Background(), &Client{MX: mcli}, []byte("x"), "text/plain"); err == nil {
		t.Error("a success without content_uri must be an error, or state records an empty URI")
	}
}

// testAccMediaConfig declares the media under test and a room that uses it as
// its avatar, so every step also proves the URI is usable where it is meant to
// be.
func testAccMediaConfig(source string) string {
	return fmt.Sprintf(`
terraform {
  required_providers {
    matrix = { source = "raspbeguy/matrix" }
  }
}

provider "matrix" {}

resource "matrix_media" "test" {
  %s
}

resource "matrix_room" "test" {
  name       = "tf-acc-media"
  avatar_url = matrix_media.test.content_uri
}
`, source)
}

// testAccCheckMediaURI compares the uploaded URI with an earlier one. A
// replacement must change it, and an update must not.
func testAccCheckMediaURI(resourceName string, earlier *string, wantSame bool) tftest.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("resource %s not found in state", resourceName)
		}
		got := rs.Primary.Attributes["content_uri"]
		switch {
		case wantSame && got != *earlier:
			return fmt.Errorf("the file was uploaded again: %s became %s", *earlier, got)
		case !wantSame && got == *earlier:
			return fmt.Errorf("the content changed and %s was kept, so nothing was uploaded", got)
		}
		return nil
	}
}

// testAccCheckMediaContent downloads the media back from the homeserver. State
// alone only proves what the provider believes it uploaded.
func testAccCheckMediaContent(t *testing.T, resourceName string, want []byte) tftest.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("resource %s not found in state", resourceName)
		}
		uri, err := id.ParseContentURI(rs.Primary.Attributes["content_uri"])
		if err != nil {
			return err
		}
		got, err := testAccClient(t).MX.DownloadBytes(context.Background(), uri)
		if err != nil {
			return fmt.Errorf("download %s: %w", uri, err)
		}
		if !bytes.Equal(got, want) {
			return fmt.Errorf("%s holds %d bytes that differ from the %d bytes uploaded", uri, len(got), len(want))
		}
		return nil
	}
}

// testAccBeforeApply runs fn between a step's plan and its apply. It is a plan
// check only because that is the one hook the harness offers there.
type testAccBeforeApply func()

func (f testAccBeforeApply) CheckPlan(context.Context, plancheck.CheckPlanRequest, *plancheck.CheckPlanResponse) {
	f()
}

func testAccWriteFile(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestAccMedia_Lifecycle covers what a plan must decide on its own: nothing
// when the content is the same, a new upload when it changed, an in-place
// update when only the source moved, and a warning rather than an error when
// the source cannot be read. Then an import by URI must adopt the file without
// uploading it again.
//
// Each run leaves two files and one room on the homeserver. A user token can
// delete neither.
func TestAccMedia_Lifecycle(t *testing.T) {
	testAccSkipUnlessAcc(t)
	const name = "matrix_media.test"
	first, second, third := testPNG(t, 100), testPNG(t, 150), testPNG(t, 200)

	file := filepath.Join(t.TempDir(), "avatar.png")
	testAccWriteFile(t, file, first)
	// The provider runs in this process, so it can reach a local server.
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(third)
	}))
	defer srv.Close()

	fromFile := testAccMediaConfig(fmt.Sprintf("source = %q", file))
	fromURL := testAccMediaConfig(fmt.Sprintf("source_url = %q", srv.URL+"/avatar.png"))
	var uri string

	tftest.Test(t, tftest.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []tftest.TestStep{
			{
				Config: fromFile,
				Check: tftest.ComposeAggregateTestCheckFunc(
					testAccCaptureMediaURI(name, &uri),
					tftest.TestMatchResourceAttr(name, "content_uri", regexp.MustCompile(`^mxc://[^/]+/.+`)),
					tftest.TestCheckResourceAttrPair(name, "id", name, "content_uri"),
					tftest.TestCheckResourceAttr(name, "content_type", "image/png"),
					tftest.TestCheckResourceAttr(name, "content_sha256", sha256Hex(first)),
					tftest.TestCheckResourceAttrPair("matrix_room.test", "avatar_url", name, "content_uri"),
					testAccCheckMediaContent(t, name, first),
				),
			},
			{
				Config:   fromFile,
				PlanOnly: true,
			},
			{
				// Same path, new content, and newer content still written
				// between the plan and the apply. Terraform plans again during
				// apply and rejects a known value that changed, so the upload
				// must send what the file holds then, with no error.
				PreConfig: func() { testAccWriteFile(t, file, second) },
				Config:    fromFile,
				ConfigPlanChecks: tftest.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(name, plancheck.ResourceActionReplace),
						testAccBeforeApply(func() { testAccWriteFile(t, file, third) }),
					},
				},
				Check: tftest.ComposeAggregateTestCheckFunc(
					testAccCheckMediaURI(name, &uri, false),
					testAccCaptureMediaURI(name, &uri),
					tftest.TestCheckResourceAttr(name, "content_sha256", sha256Hex(third)),
					tftest.TestCheckResourceAttrPair("matrix_room.test", "avatar_url", name, "content_uri"),
					testAccCheckMediaContent(t, name, third),
				),
			},
			{
				Config:   fromFile,
				PlanOnly: true,
			},
			{
				// New source, same content.
				Config: fromURL,
				ConfigPlanChecks: tftest.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(name, plancheck.ResourceActionUpdate),
					},
				},
				Check: testAccCheckMediaURI(name, &uri, true),
			},
			{
				Config:   fromURL,
				PlanOnly: true,
			},
			{
				// The server is down. The upload in state is still good, so
				// the plan warns and stays empty instead of failing.
				PreConfig: func() { down.Store(true) },
				Config:    fromURL,
				PlanOnly:  true,
			},
			{
				PreConfig:               func() { down.Store(false) },
				ResourceName:            name,
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"source", "source_url"},
			},
		},
	})
}

// TestAccMedia_SourceCreatedDuringApply covers a file that another resource
// writes in the same apply. A plan that read the file failed on it, so a
// configuration that generates its avatar could never apply.
func TestAccMedia_SourceCreatedDuringApply(t *testing.T) {
	testAccSkipUnlessAcc(t)
	const name = "matrix_media.test"
	content := testPNG(t, 60)
	file := filepath.Join(t.TempDir(), "generated.png")
	config := fmt.Sprintf(`
terraform {
  required_providers {
    matrix = { source = "raspbeguy/matrix" }
  }
}

provider "matrix" {}

resource "matrix_media" "test" {
  source = %q
}
`, file)

	tftest.Test(t, tftest.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []tftest.TestStep{
			{
				Config: config,
				ConfigPlanChecks: tftest.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(name, plancheck.ResourceActionCreate),
						// The file appears only now, as it would from a
						// local_file applied first.
						testAccBeforeApply(func() { testAccWriteFile(t, file, content) }),
					},
				},
				Check: tftest.ComposeAggregateTestCheckFunc(
					tftest.TestCheckResourceAttr(name, "content_sha256", sha256Hex(content)),
					testAccCheckMediaContent(t, name, content),
				),
			},
			{
				Config:   config,
				PlanOnly: true,
			},
		},
	})
}

// TestAccMedia_ImportKeepsATextType imports an SVG with a declared
// content_type, as the docs advise. Synapse serves a text format with
// "; charset=UTF-8" added, and comparing the whole string uploaded the file
// again on the first plan after the import.
func TestAccMedia_ImportKeepsATextType(t *testing.T) {
	testAccSkipUnlessAcc(t)
	testAccPreCheck(t)
	const name = "matrix_media.test"
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="2" height="2"><rect width="2" height="2" fill="#0a0"/></svg>`)
	file := filepath.Join(t.TempDir(), "logo.svg")
	testAccWriteFile(t, file, svg)

	up, err := testAccClient(t).MX.UploadMedia(context.Background(),
		mautrix.ReqUploadMedia{ContentBytes: svg, ContentType: "image/svg+xml"})
	if err != nil {
		t.Fatalf("upload the file to import: %v", err)
	}
	uri := up.ContentURI.String()
	config := fmt.Sprintf(`
terraform {
  required_providers {
    matrix = { source = "raspbeguy/matrix" }
  }
}

provider "matrix" {}

resource "matrix_media" "test" {
  source       = %q
  content_type = "image/svg+xml"
}
`, file)

	tftest.Test(t, tftest.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []tftest.TestStep{
			{
				Config:             config,
				ResourceName:       name,
				ImportState:        true,
				ImportStateId:      uri,
				ImportStatePersist: true,
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					if len(states) != 1 {
						return fmt.Errorf("imported %d resources, want 1", len(states))
					}
					attrs := states[0].Attributes
					if attrs["content_sha256"] != sha256Hex(svg) {
						return fmt.Errorf("content_sha256 = %q, want the hash of the uploaded file", attrs["content_sha256"])
					}
					if baseMediaType(attrs["content_type"]) != "image/svg+xml" {
						return fmt.Errorf("content_type = %q, want image/svg+xml", attrs["content_type"])
					}
					return nil
				},
			},
			{
				// At most an in-place update of content_type. A replacement
				// would upload a second copy under a new URI.
				Config: config,
				Check:  testAccCheckMediaURI(name, &uri, true),
			},
			{
				Config:   config,
				PlanOnly: true,
			},
		},
	})
}

func testAccCaptureMediaURI(resourceName string, out *string) tftest.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[resourceName]
		if !ok {
			return fmt.Errorf("resource %s not found in state", resourceName)
		}
		*out = rs.Primary.Attributes["content_uri"]
		return nil
	}
}
