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

func TestMediaSourceCheck(t *testing.T) {
	val, null := types.StringValue, types.StringNull()
	model := func(source, sourceURL types.String) *mediaModel {
		return &mediaModel{Source: source, SourceURL: sourceURL}
	}
	const a, b = "https://example.com/a.png", "https://example.com/b.png"
	cases := []struct {
		name        string
		plan, prior *mediaModel
		want        mediaCheck
	}{
		{"a file is read", model(val("a.png"), null), model(val("a.png"), null), checkContent},
		{"a file in place of a URL is read", model(val("a.png"), null), model(null, val(a)), checkContent},
		{"the same URL is not downloaded", model(null, val(a)), model(null, val(a)), checkSameURL},
		{"a new URL uploads again", model(null, val(b)), model(null, val(a)), checkNewURL},
		{"a URL in place of a file uploads again", model(null, val(a)), model(val("a.png"), null), checkNewURL},
		// An import names no source, so the URL is downloaded to compare it.
		{"a URL after an import is read", model(null, val(a)), model(null, null), checkContent},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := mediaSourceCheck(c.plan, c.prior); got != c.want {
				t.Errorf("mediaSourceCheck = %d, want %d", got, c.want)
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

// TestDownloadUploaded covers a homeserver older than authenticated media. It
// answers the new endpoint with 404 M_UNRECOGNIZED, and Read took that for a
// missing file: an import then reported that a file it could see did not exist.
func TestDownloadUploaded(t *testing.T) {
	const (
		v1     = "/_matrix/client/v1/media/download/example.com/abc"
		legacy = "/_matrix/media/v3/download/example.com/abc"
	)
	file := testPNG(t, 90)
	unrecognized := `{"errcode":"M_UNRECOGNIZED","error":"Unrecognized request"}`
	notFound := `{"errcode":"M_NOT_FOUND","error":"Not found"}`
	type answer struct {
		status int
		body   string
	}
	ok := answer{http.StatusOK, string(file)}
	cases := []struct {
		name         string
		answers      map[string]answer // absent: the test fails on a request
		wantData     bool
		wantGone     bool
		wantRequests []string
	}{
		{"authenticated media", map[string]answer{v1: ok}, true, false, []string{v1}},
		{"an old homeserver", map[string]answer{v1: {404, unrecognized}, legacy: ok}, true, false, []string{v1, legacy}},
		{"an unknown method", map[string]answer{v1: {405, unrecognized}, legacy: ok}, true, false, []string{v1, legacy}},
		{"a proxy with no Matrix error", map[string]answer{v1: {404, "not found"}, legacy: ok}, true, false, []string{v1, legacy}},
		{"a missing file", map[string]answer{v1: {404, notFound}}, false, true, []string{v1}},
		{"a missing file on an old homeserver", map[string]answer{v1: {404, unrecognized}, legacy: {404, notFound}}, false, true,
			[]string{v1, legacy}},
		{"both endpoints unknown", map[string]answer{v1: {404, unrecognized}, legacy: {404, unrecognized}}, false, false,
			[]string{v1, legacy}},
		{"a server error", map[string]answer{v1: {500, `{"errcode":"M_UNKNOWN","error":"boom"}`}}, false, false, []string{v1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var got []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = append(got, r.URL.Path)
				a, known := c.answers[r.URL.Path]
				if !known {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusTeapot)
					return
				}
				if a.status == http.StatusOK {
					w.Header().Set("Content-Type", "image/png")
				} else {
					w.Header().Set("Content-Type", "application/json")
				}
				w.WriteHeader(a.status)
				_, _ = w.Write([]byte(a.body))
			}))
			defer srv.Close()
			mcli, err := mautrix.NewClient(srv.URL, "@bot:example.com", "token")
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			mcli.DefaultHTTPRetries = 0

			data, ctype, err := downloadUploaded(context.Background(), mcli, id.ContentURI{Homeserver: "example.com", FileID: "abc"})
			if c.wantData {
				if err != nil || !bytes.Equal(data, file) || ctype != "image/png" {
					t.Errorf("got %d bytes of %q, err %v; want the file", len(data), ctype, err)
				}
			} else if err == nil {
				t.Error("want an error")
			}
			if gone := mediaGoneErr(err); gone != c.wantGone {
				t.Errorf("mediaGoneErr = %v, want %v (err %v)", gone, c.wantGone, err)
			}
			if strings.Join(got, " ") != strings.Join(c.wantRequests, " ") {
				t.Errorf("requests = %v, want %v", got, c.wantRequests)
			}
		})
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

// testAccSource serves the file that a source_url names. It counts requests,
// so that a step can show that a plan downloaded nothing. The provider runs in
// the test process, so it can reach a local server.
type testAccSource struct {
	*httptest.Server
	content atomic.Value // []byte
	hits    atomic.Int64
	down    atomic.Bool
}

func newTestAccSource(t *testing.T, content []byte) *testAccSource {
	s := &testAccSource{}
	s.content.Store(content)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.hits.Add(1)
		if s.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(s.content.Load().([]byte))
	}))
	t.Cleanup(s.Close)
	return s
}

// serve changes the file, and starts the request count again.
func (s *testAccSource) serve(content []byte) {
	s.content.Store(content)
	s.hits.Store(0)
}

func testAccWriteFile(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestAccMedia_Lifecycle covers what a plan must decide on its own. For a file:
// nothing when the content is the same, and a new upload when it changed. For a
// URL: a new upload when the URL changed, and no download at all otherwise.
// Then an import by URI must adopt the file without uploading it again.
//
// Each run leaves four files and one room on the homeserver. A user token can
// delete neither.
func TestAccMedia_Lifecycle(t *testing.T) {
	testAccSkipUnlessAcc(t)
	const name = "matrix_media.test"
	first, second, third, fourth := testPNG(t, 100), testPNG(t, 150), testPNG(t, 200), testPNG(t, 250)

	file := filepath.Join(t.TempDir(), "avatar.png")
	testAccWriteFile(t, file, first)
	src := newTestAccSource(t, fourth)

	fromFile := testAccMediaConfig(fmt.Sprintf("source = %q", file))
	fromURL := testAccMediaConfig(fmt.Sprintf("source_url = %q", src.URL+"/avatar.png"))
	fromNewURL := testAccMediaConfig(fmt.Sprintf("source_url = %q", src.URL+"/avatar-2.png"))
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
				// A URL in place of a file uploads what the URL serves.
				Config: fromURL,
				ConfigPlanChecks: tftest.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(name, plancheck.ResourceActionReplace),
					},
				},
				Check: tftest.ComposeAggregateTestCheckFunc(
					testAccCheckMediaURI(name, &uri, false),
					testAccCaptureMediaURI(name, &uri),
					tftest.TestCheckResourceAttr(name, "content_sha256", sha256Hex(fourth)),
					testAccCheckMediaContent(t, name, fourth),
				),
			},
			{
				// A new file at the same URL goes unnoticed: a plan compares
				// the URL alone, and downloads nothing.
				PreConfig: func() { src.serve(first) },
				Config:    fromURL,
				PlanOnly:  true,
			},
			{
				// A new URL uploads again.
				PreConfig: func() {
					if n := src.hits.Load(); n != 0 {
						t.Errorf("a plan with the same URL sent %d requests to it, want none", n)
					}
				},
				Config: fromNewURL,
				ConfigPlanChecks: tftest.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(name, plancheck.ResourceActionReplace),
					},
				},
				Check: tftest.ComposeAggregateTestCheckFunc(
					testAccCheckMediaURI(name, &uri, false),
					tftest.TestCheckResourceAttr(name, "content_sha256", sha256Hex(first)),
					tftest.TestCheckResourceAttrPair("matrix_room.test", "avatar_url", name, "content_uri"),
					testAccCheckMediaContent(t, name, first),
				),
			},
			{
				Config:   fromNewURL,
				PlanOnly: true,
			},
			{
				ResourceName:            name,
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"source", "source_url"},
			},
		},
	})
}

// TestAccMedia_ImportFromURL imports a file that the configuration takes from a
// URL. State then names no source, so a plan downloads the URL to compare it.
// That plan must fail while the URL is down: keeping the upload would record
// the URL unchecked. Once the apply records the URL, a plan downloads nothing.
func TestAccMedia_ImportFromURL(t *testing.T) {
	testAccSkipUnlessAcc(t)
	testAccPreCheck(t)
	const name = "matrix_media.test"
	content := testPNG(t, 70)
	src := newTestAccSource(t, content)

	up, err := testAccClient(t).MX.UploadMedia(context.Background(),
		mautrix.ReqUploadMedia{ContentBytes: content, ContentType: "image/png"})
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
  source_url = %q
}
`, src.URL+"/avatar.png")

	tftest.Test(t, tftest.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []tftest.TestStep{
			{
				Config:             config,
				ResourceName:       name,
				ImportState:        true,
				ImportStateId:      uri,
				ImportStatePersist: true,
			},
			{
				PreConfig:   func() { src.down.Store(true) },
				Config:      config,
				ExpectError: regexp.MustCompile(`Failed to read the media source`),
			},
			{
				PreConfig: func() { src.down.Store(false) },
				Config:    config,
				ConfigPlanChecks: tftest.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(name, plancheck.ResourceActionUpdate),
					},
				},
				Check: tftest.ComposeAggregateTestCheckFunc(
					testAccCheckMediaURI(name, &uri, true),
					tftest.TestCheckResourceAttr(name, "source_url", src.URL+"/avatar.png"),
				),
			},
			{
				PreConfig: func() { src.serve(testPNG(t, 71)) },
				Config:    config,
				PlanOnly:  true,
			},
		},
	})
	if n := src.hits.Load(); n != 0 {
		t.Errorf("plans after the apply sent %d requests to the URL, want none", n)
	}
}

// TestAccMedia_SourceCreatedDuringApply covers a file that another resource
// writes in the same apply. A plan that read the file failed on it, so a
// configuration that generates its avatar could never apply. Then the same at a
// new path: a plan that kept the old hash for a path it could not read planned
// an update, and Terraform rejected the apply when its second plan found the
// file with new content.
func TestAccMedia_SourceCreatedDuringApply(t *testing.T) {
	testAccSkipUnlessAcc(t)
	const name = "matrix_media.test"
	content, next := testPNG(t, 60), testPNG(t, 61)
	dir := t.TempDir()
	file, nextFile := filepath.Join(dir, "generated.png"), filepath.Join(dir, "generated-2.png")
	config := func(file string) string {
		return fmt.Sprintf(`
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
	}
	var uri string

	tftest.Test(t, tftest.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []tftest.TestStep{
			{
				Config: config(file),
				ConfigPlanChecks: tftest.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(name, plancheck.ResourceActionCreate),
						// The file appears only now, as it would from a
						// local_file applied first.
						testAccBeforeApply(func() { testAccWriteFile(t, file, content) }),
					},
				},
				Check: tftest.ComposeAggregateTestCheckFunc(
					testAccCaptureMediaURI(name, &uri),
					tftest.TestCheckResourceAttr(name, "content_sha256", sha256Hex(content)),
					testAccCheckMediaContent(t, name, content),
				),
			},
			{
				Config:   config(file),
				PlanOnly: true,
			},
			{
				Config: config(nextFile),
				ConfigPlanChecks: tftest.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(name, plancheck.ResourceActionReplace),
						testAccBeforeApply(func() { testAccWriteFile(t, nextFile, next) }),
					},
				},
				Check: tftest.ComposeAggregateTestCheckFunc(
					testAccCheckMediaURI(name, &uri, false),
					tftest.TestCheckResourceAttr(name, "content_sha256", sha256Hex(next)),
					testAccCheckMediaContent(t, name, next),
				),
			},
			{
				Config:   config(nextFile),
				PlanOnly: true,
			},
		},
	})
}

// TestAccMedia_RewrittenSourceWithTrigger covers the pattern that the docs give
// for a file that another resource rewrites at the same path. A plan reads the
// file before that resource writes it, so on its own it plans nothing and the
// apply leaves the old file in use. A replace_triggered_by on that resource
// uploads what the file holds at apply. terraform_data stands in for the
// resource, such as local_file, and the hook writes the file in its place.
func TestAccMedia_RewrittenSourceWithTrigger(t *testing.T) {
	testAccSkipUnlessAcc(t)
	const name = "matrix_media.test"
	before, after := testPNG(t, 64), testPNG(t, 65)
	file := filepath.Join(t.TempDir(), "badge.png")
	testAccWriteFile(t, file, before)
	config := func(version string) string {
		return fmt.Sprintf(`
terraform {
  required_providers {
    matrix = { source = "raspbeguy/matrix" }
  }
}

provider "matrix" {}

resource "terraform_data" "generator" {
  input = %q
}

resource "matrix_media" "test" {
  source = %q

  lifecycle {
    replace_triggered_by = [terraform_data.generator]
  }
}
`, version, file)
	}
	var uri string

	tftest.Test(t, tftest.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []tftest.TestStep{
			{
				Config: config("v1"),
				Check:  testAccCaptureMediaURI(name, &uri),
			},
			{
				Config: config("v2"),
				ConfigPlanChecks: tftest.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(name, plancheck.ResourceActionReplace),
						testAccBeforeApply(func() { testAccWriteFile(t, file, after) }),
					},
				},
				Check: tftest.ComposeAggregateTestCheckFunc(
					testAccCheckMediaURI(name, &uri, false),
					tftest.TestCheckResourceAttr(name, "content_sha256", sha256Hex(after)),
					testAccCheckMediaContent(t, name, after),
				),
			},
			{
				Config:   config("v2"),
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
