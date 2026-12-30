package proleko

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
)

// fakeBlob stands in for Azure: the files it was given, with their types.
type fakeBlob struct {
	files map[string][]byte
	types map[string]string
	fail  bool
}

func (f *fakeBlob) upload(_ context.Context, name, contentType string, r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if f.fail {
		return errors.New("AuthorizationPermissionMismatch")
	}
	f.files[name], f.types[name] = b, contentType
	return nil
}

func newBlobTestHandler(t *testing.T) (*Handler, *fakeBlob) {
	t.Helper()
	fake := &fakeBlob{files: map[string][]byte{}, types: map[string]string{}}
	h := newHandler(nil)
	h.blob = fake
	h.now = func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) }
	return h, fake
}

func TestBlobStoresPDFAndCover(t *testing.T) {
	h, fake := newBlobTestHandler(t)
	big := "%PDF-1.7\n" + strings.Repeat("x", 9<<20)
	code, out := post(t, h, year, num, cover, part{"pdf", "lehti.pdf", big})
	if code != 200 {
		t.Fatalf("status %d: %v", code, out)
	}
	if !regexp.MustCompile(`^2026/proleko-2026-4-[0-9a-f]{8}\.pdf$`).MatchString(out["pdf"]) {
		t.Fatalf("pdf = %q", out["pdf"])
	}
	jpg := strings.TrimSuffix(out["pdf"], ".pdf") + ".jpg"
	if out["cover"] != jpg {
		t.Errorf("cover = %q", out["cover"])
	}
	if string(fake.files[out["pdf"]]) != big || fake.types[out["pdf"]] != "application/pdf" {
		t.Errorf("PDF stored as %d bytes, %q", len(fake.files[out["pdf"]]), fake.types[out["pdf"]])
	}
	if !bytes.Equal(fake.files[jpg], fakeJPEG) || fake.types[jpg] != "image/jpeg" {
		t.Errorf("cover not stored")
	}

	_, again := post(t, h, year, num, pdf)
	if again["pdf"] == out["pdf"] || again["cover"] != "" {
		t.Errorf("second upload = %v", again)
	}
}

func TestBlobRefusals(t *testing.T) {
	for name, tc := range map[string][]part{
		"no year":   {num, pdf},
		"not a PDF": {year, num, {"pdf", "a.pdf", "hello"}},
		"empty PDF": {year, num, {"pdf", "a.pdf", ""}},
		"no PDF":    {year, num, cover},
		"bad cover": {year, num, {"cover", "k.jpg", "png"}, pdf},
		"odd field": {year, num, {"x", "", "1"}, pdf},
	} {
		t.Run(name, func(t *testing.T) {
			h, fake := newBlobTestHandler(t)
			code, out := post(t, h, tc...)
			if code != http.StatusBadRequest || out["error"] == "" {
				t.Errorf("status %d, %v", code, out)
			}
			if len(fake.files) != 0 {
				t.Errorf("files stored: %v", fake.files)
			}
		})
	}
}

func TestCheckedPDFRefusesTooBig(t *testing.T) {
	c, err := newCheckedPDF(io.LimitReader(io.MultiReader(strings.NewReader("%PDF-"), zeros{}), MaxPDFBytes+10))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, c); err == nil || c.err == nil {
		t.Errorf("a PDF over the limit was read through: %v", err)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestBlobStorageErrorIsReported(t *testing.T) {
	h, fake := newBlobTestHandler(t)
	fake.fail = true
	code, out := post(t, h, year, num, pdf)
	if code != http.StatusInternalServerError || !strings.Contains(out["error"], "epäonnistui") {
		t.Errorf("status %d, %v", code, out)
	}
}

func TestNewBlobChecksURL(t *testing.T) {
	for _, u := range []string{"http://x/media/", "https://x/media", "https://x/"} {
		if _, err := NewBlob(u, "", nil); err == nil {
			t.Errorf("accepted %q", u)
		}
	}
	if _, err := NewBlob("https://prodekostorage.blob.core.windows.net/media/proleko/archives/", "", nil); err != nil {
		t.Errorf("the production folder: %v", err)
	}
}

// uploadAuthorization uploads one file and returns the Authorization header
// that reached storage.
func uploadAuthorization(t *testing.T, key string) string {
	t.Helper()
	var got string
	opts := &container.ClientOptions{}
	opts.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Get("Authorization")
		return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	})
	b, err := newAzureBlob("https://prodekostorage.blob.core.windows.net/media/proleko/archives/", key, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.upload(t.Context(), "2026/a.pdf", "application/pdf", strings.NewReader("%PDF-")); err != nil {
		t.Fatal(err)
	}
	return got
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) Do(r *http.Request) (*http.Response, error) { return f(r) }

// identityEndpoint is a managed identity handing out token, found by the SDK
// through the variables App Service sets.
func identityEndpoint(t *testing.T, token string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"access_token":"`+token+`","expires_on":"4102444800","resource":"https://storage.azure.com","token_type":"Bearer"}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("IDENTITY_ENDPOINT", srv.URL)
	t.Setenv("IDENTITY_HEADER", "x")
}

func TestUploadSignsWithTheSharedKey(t *testing.T) {
	identityEndpoint(t, "identity-token")
	if got := uploadAuthorization(t, "c2hhcmVkLWtleQ=="); !strings.HasPrefix(got, "SharedKey prodekostorage:") {
		t.Errorf("Authorization = %q, want a signature with prodekostorage's key", got)
	}
}

func TestUploadWithoutAKeyUsesTheManagedIdentity(t *testing.T) {
	identityEndpoint(t, "identity-token")
	if got := uploadAuthorization(t, ""); got != "Bearer identity-token" {
		t.Errorf("Authorization = %q, want the managed identity's token", got)
	}
}
