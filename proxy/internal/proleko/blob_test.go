package proleko

import (
	"bytes"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAzure is the instance metadata service and one storage container: it
// keeps staged blocks and committed blobs, and checks every storage call
// carries the token the metadata service handed out.
type fakeAzure struct {
	mu        sync.Mutex
	blocks    map[string][]byte // blob/blockid
	blobs     map[string][]byte
	types     map[string]string
	tokens    int
	puts      int
	failBlobs bool
}

func (f *fakeAzure) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/token" {
		if r.Header.Get("Metadata") != "true" || r.URL.Query().Get("resource") != storageResource {
			http.Error(w, "bad token request", 400)
			return
		}
		f.tokens++
		exp := time.Now().Add(time.Hour).Unix()
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_on":"`+itoa(exp)+`"}`)
		return
	}
	if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-Ms-Version") == "" || r.Method != http.MethodPut {
		http.Error(w, "unauthorized", 403)
		return
	}
	if f.failBlobs {
		http.Error(w, "AuthorizationPermissionMismatch", 403)
		return
	}
	f.puts++
	name := strings.TrimPrefix(r.URL.Path, "/media/proleko/archives/")
	body, _ := io.ReadAll(r.Body)
	q := r.URL.Query()
	switch q.Get("comp") {
	case "block":
		f.blocks[name+"/"+q.Get("blockid")] = body
	case "blocklist":
		var l struct {
			Latest []string `xml:"Latest"`
		}
		if err := xml.Unmarshal(body, &l); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		var all []byte
		for _, id := range l.Latest {
			all = append(all, f.blocks[name+"/"+id]...)
		}
		f.blobs[name] = all
		f.types[name] = r.Header.Get("X-Ms-Blob-Content-Type")
	default:
		if r.Header.Get("X-Ms-Blob-Type") != "BlockBlob" {
			http.Error(w, "missing blob type", 400)
			return
		}
		f.blobs[name] = body
		f.types[name] = r.Header.Get("Content-Type")
	}
	w.WriteHeader(http.StatusCreated)
}

func itoa(n int64) string {
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func newBlobTestHandler(t *testing.T) (*Handler, *fakeAzure) {
	t.Helper()
	fake := &fakeAzure{blocks: map[string][]byte{}, blobs: map[string][]byte{}, types: map[string]string{}}
	srv := httptest.NewTLSServer(fake)
	t.Cleanup(srv.Close)
	h, err := NewBlob(srv.URL+"/media/proleko/archives/", nil)
	if err != nil {
		t.Fatal(err)
	}
	h.blob.client = srv.Client()
	h.blob.token.client = srv.Client()
	h.blob.token.url = srv.URL + "/token"
	h.now = func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) }
	return h, fake
}

func TestBlobStoresPDFAndCover(t *testing.T) {
	h, fake := newBlobTestHandler(t)
	// Bigger than one block, so the PDF is staged in several.
	big := "%PDF-1.7\n" + strings.Repeat("x", blockSize+123)
	code, out := post(t, h, year, num, cover, part{"pdf", "lehti.pdf", big})
	if code != 200 {
		t.Fatalf("status %d: %v", code, out)
	}
	re := regexp.MustCompile(`^2026/proleko-2026-4-[0-9a-f]{8}\.pdf$`)
	if !re.MatchString(out["pdf"]) {
		t.Fatalf("pdf = %q", out["pdf"])
	}
	if out["cover"] != strings.TrimSuffix(out["pdf"], ".pdf")+".jpg" {
		t.Errorf("cover = %q", out["cover"])
	}
	name := out["pdf"]
	if got := fake.blobs[name]; got == nil || string(got) != big {
		t.Fatalf("PDF stored with %d bytes, want %d", len(got), len(big))
	}
	if fake.types[name] != "application/pdf" {
		t.Errorf("PDF content type = %q", fake.types[name])
	}
	jpg := strings.TrimSuffix(name, ".pdf") + ".jpg"
	if !bytes.Equal(fake.blobs[jpg], fakeJPEG) || fake.types[jpg] != "image/jpeg" {
		t.Errorf("cover not stored: %q %q", fake.blobs[jpg], fake.types[jpg])
	}

	// The token is cached across uploads.
	_, again := post(t, h, year, num, pdf)
	if again["pdf"] == out["pdf"] || again["cover"] != "" {
		t.Errorf("second upload = %v", again)
	}
	if fake.tokens != 1 {
		t.Errorf("fetched %d tokens, want 1", fake.tokens)
	}
}

func TestBlobRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		parts []part
		want  int
	}{
		"no year":   {[]part{num, pdf}, 400},
		"not a PDF": {[]part{year, num, {"pdf", "a.pdf", "hello"}}, 400},
		"empty PDF": {[]part{year, num, {"pdf", "a.pdf", ""}}, 400},
		"no PDF":    {[]part{year, num, cover}, 400},
		"bad cover": {[]part{year, num, {"cover", "k.jpg", "png"}, pdf}, 400},
		"two PDFs":  {[]part{year, num, pdf, pdf}, 400},
		"odd field": {[]part{year, num, {"x", "", "1"}, pdf}, 400},
	} {
		t.Run(name, func(t *testing.T) {
			h, fake := newBlobTestHandler(t)
			code, out := post(t, h, tc.parts...)
			if code != tc.want || out["error"] == "" {
				t.Errorf("status %d, %v", code, out)
			}
			if len(fake.blobs) != 0 {
				t.Errorf("blobs committed: %v", fake.blobs)
			}
		})
	}
}

func TestBlobStorageErrorIsReported(t *testing.T) {
	h, fake := newBlobTestHandler(t)
	fake.failBlobs = true
	code, out := post(t, h, year, num, pdf)
	if code != http.StatusInternalServerError || !strings.Contains(out["error"], "epäonnistui") {
		t.Errorf("status %d, %v", code, out)
	}
}

func TestNewBlobChecksURL(t *testing.T) {
	for _, u := range []string{"http://x/media/", "https://x/media"} {
		if _, err := NewBlob(u, nil); err == nil {
			t.Errorf("accepted %q", u)
		}
	}
}
